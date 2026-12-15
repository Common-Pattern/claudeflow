package tick

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	sandboximage "github.com/Common-Pattern/claudeflow/sandbox"

	"github.com/Common-Pattern/claudeflow/internal/data"
	"github.com/Common-Pattern/claudeflow/internal/git"
	"github.com/Common-Pattern/claudeflow/internal/sandbox"
	"github.com/Common-Pattern/claudeflow/internal/sprites"
	"github.com/Common-Pattern/claudeflow/internal/state"
)

// SpritesSandbox runs every run's container on a Fly Sprite of its own.
//
// The container is the container sandbox's, unchanged: the same image, the
// same `claudeflow sandbox-run`, the same nested podman for the stack. What
// changes is the machine under it. Each run's sprite is forked from the
// repository's sprite image and destroyed at teardown, so a run has a whole
// machine to itself and nothing it does reaches this host or another run.
//
// The host keeps what it kept before: the run's record, its transcript and
// its inbox. The transcript is pulled from the sprite, and the inbox pushed to
// it, whenever the engine asks whether the run is alive, and once more at
// teardown.
type SpritesSandbox struct {
	e    Engine
	c    sprites.Client
	self string // this claudeflow, sent into every run
	dir  string // the sprite image's record and lock
	// launching names sprites whose run is not recorded yet, so that tidying
	// does not take them for orphans.
	launching *sync.Map
	// syncing holds a lock per run, so that the transcript loop and the
	// engine's own checks never pull the same bytes twice.
	syncing *sync.Map
	// host looks after runs started in a container on this host, before the
	// repository moved to sprites, until they end.
	host Sandbox
}

// Paths on a run's sprite.
const (
	// spriteAgent is the agent CLI, put there by the sprite image. A fixed
	// path, so a run started from an image made with an older build still
	// finds it.
	spriteAgent = "/usr/local/bin/claude-agent"
	// spriteClaudeDir is the agent CLI's config directory, the sprite's own.
	spriteClaudeDir = "/var/lib/claudeflow/claude"
)

// Serve keeps the sprite image current and tidies away this repository's
// sprites that nothing needs, until ctx ends.
func (s SpritesSandbox) Serve(ctx context.Context, every time.Duration) {
	for {
		_ = git.New(s.e.Cfg.Paths.Root).Fetch(ctx)
		if due, why, err := s.ImageDue(ctx); err != nil {
			s.e.logf("sprites: %v", err)
		} else if due {
			s.e.logf("sprites: %s; building the sprite image", why)
			if _, err := s.BuildImage(ctx); err != nil {
				s.e.logf("sprites: %v", err)
			}
		}
		s.Tidy(ctx)
		s.forgetSyncs()
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// forgetSyncs drops the locks of runs that are no longer recorded.
func (s SpritesSandbox) forgetSyncs() {
	runs, err := s.e.Store.Runs()
	if err != nil {
		return
	}
	live := map[string]bool{}
	for _, r := range runs {
		live[r.ID()] = true
	}
	s.syncing.Range(func(k, _ any) bool {
		if !live[k.(string)] {
			s.syncing.Delete(k)
		}
		return true
	})
}

// Image is the current sprite image, if there is one.
func (s SpritesSandbox) Image() (SpriteImage, bool) { return s.loadImage() }

// NewSpritesSandbox builds the sprites sandbox for e's configuration.
func NewSpritesSandbox(e Engine) (SpritesSandbox, error) {
	self, err := os.Executable()
	if err != nil {
		return SpritesSandbox{}, fmt.Errorf("find the claudeflow binary to send to sprites: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	return newSpritesSandbox(e, self), nil
}

func newSpritesSandbox(e Engine, self string) SpritesSandbox {
	c := e.Cfg.Sandbox.Sprites
	return SpritesSandbox{
		e:         e,
		c:         sprites.Client{Bin: sprites.FlyBin(c.Fly), Org: c.Org},
		self:      self,
		dir:       filepath.Join(e.Store.Dir(), "sprites"),
		launching: &sync.Map{},
		syncing:   &sync.Map{},
		host:      hostContainers(e, self),
	}
}

// hostContainers is the container sandbox, for runs started on this host.
func hostContainers(e Engine, self string) Sandbox {
	c := e.Cfg.Sandbox
	return containerSandbox{e: e, p: sandbox.Podman{
		Bin: c.Bin, Image: c.Image, Prefix: "claudeflow-" + slug(e.Cfg.Repo),
		Repo: e.Cfg.Repo, Pass: c.Env, Self: self,
	}}
}

// onHost reports whether r was started in a container on this host rather
// than on a sprite.
func (s SpritesSandbox) onHost(r state.Run) bool {
	return r.Sandbox != "" && !strings.HasPrefix(r.Sandbox, s.runPrefix())
}

func (s SpritesSandbox) prefix() string    { return sprites.Prefix(s.e.Cfg.Repo) }
func (s SpritesSandbox) runPrefix() string { return s.prefix() + "-run-" }

// SpriteImage is the sprite checkpoint every run forks.
type SpriteImage struct {
	Sprite     string        `json:"sprite"`
	Checkpoint string        `json:"checkpoint"`
	Key        string        `json:"key"`
	Commit     string        `json:"commit"`
	At         time.Time     `json:"at"`
	Took       time.Duration `json:"took"`
	// Baked is the image on the sprite with the integration branch at
	// Commit checked out and the install hook run, and the stack's images
	// pulled into slot 1's store. Empty when baking is off.
	Baked string `json:"baked,omitempty"`
	// Data is the generation of prepared data the image carries, at its
	// host path.
	Data string `json:"data,omitempty"`
	// Self identifies the claudeflow binary the image carries.
	Self string `json:"self,omitempty"`
}

// bakedSlot is the slot whose nested image store the sprite image fills with
// the stack's images. Every run on a sprite uses it: each has its own copy.
const bakedSlot = 1

// baking reports whether the sprite image is baked.
func (s SpritesSandbox) baking() bool { return s.e.Cfg.Sandbox.Bake.Every > 0 }

// fileID identifies a file by its content.
func fileID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (s SpritesSandbox) imagePath() string { return filepath.Join(s.dir, "image.json") }

func (s SpritesSandbox) loadImage() (SpriteImage, bool) {
	raw, err := os.ReadFile(s.imagePath())
	if err != nil {
		return SpriteImage{}, false
	}
	var i SpriteImage
	if json.Unmarshal(raw, &i) != nil || i.Sprite == "" || i.Checkpoint == "" {
		return SpriteImage{}, false
	}
	return i, true
}

// agentBinary is the host's agent CLI, when it is a native executable a
// sprite can run: the same build the host runs, as the container sandbox
// mounts it.
func (s SpritesSandbox) agentBinary() string { return hostBinary(s.e.Cfg.Agent.Command) }

// imageKey is everything the sprite image is made from: the base setup, the
// sandbox images' Containerfiles as the integration branch has them, the
// agent CLI build, and the size.
func (s SpritesSandbox) imageKey(ctx context.Context) (string, error) {
	cfg := s.e.Cfg
	parts := []string{string(sprites.SetupScript), string(sprites.NftNoFib), string(sandboximage.Containerfile),
		cfg.Sandbox.Image, cfg.Sandbox.Containerfile, cfg.Sandbox.Sprites.Org,
		strconv.Itoa(cfg.Sandbox.Sprites.CPUs), strconv.Itoa(cfg.Sandbox.Sprites.RAM),
		strconv.FormatBool(s.baking()), cfg.Hooks.Install, cfg.Hooks.Warm}
	if f := cfg.Sandbox.Containerfile; f != "" {
		body, err := git.New(cfg.Paths.Root).Run(ctx, "show", "origin/"+cfg.Branches.Integration+":"+f)
		if err != nil {
			return "", fmt.Errorf("read %s on %s: %w", f, cfg.Branches.Integration, err)
		}
		parts = append(parts, body)
	}
	// The build is named by its resolved path, which carries its version.
	if bin := s.agentBinary(); bin != "" {
		info, err := os.Stat(bin)
		if err != nil {
			return "", err
		}
		parts = append(parts, bin, strconv.FormatInt(info.Size(), 10))
	}
	return hashParts(parts...), nil
}

func hashParts(parts ...string) string {
	h := sha256Sum(strings.Join(parts, "\x00"))
	return h[:16]
}

// ImageDue reports whether the sprite image needs making, and why.
func (s SpritesSandbox) ImageDue(ctx context.Context) (bool, string, error) {
	key, err := s.imageKey(ctx)
	if err != nil {
		return false, "", err
	}
	img, ok := s.loadImage()
	switch {
	case !ok:
		return true, "no sprite image yet", nil
	case img.Key != key:
		return true, "the sandbox image, the agent CLI, the install or warm hook or the sprite size changed", nil
	case !s.baking():
		return false, "", nil
	}
	if age := time.Since(img.At); age >= s.e.Cfg.Sandbox.Bake.Every {
		return true, fmt.Sprintf("baked %s ago", age.Truncate(time.Minute)), nil
	}
	b := NewBaker(s.e.Cfg, s.e.Store, s.e.Log)
	if changed := b.WatchedChanges(ctx, img.Commit); len(changed) > 0 {
		return true, strings.Join(changed, ", ") + " changed since the bake", nil
	}
	if d := s.currentData(); d != img.Data {
		return true, "there is newer prepared data", nil
	}
	return false, "", nil
}

// currentData is the generation of prepared data a run starting now gets.
func (s SpritesSandbox) currentData() string {
	if !s.e.Cfg.Data.Enabled() {
		return ""
	}
	if g, ok := (data.Store{Dir: s.e.Cfg.Data.Dir}).Current(); ok {
		return g.Path
	}
	return ""
}

// lock holds the image lock, so that two claudeflow processes for this
// repository never build at once, nor tidy what the other is making.
func (s SpritesSandbox) lock() (func(), error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "image.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another claudeflow for this repository is building its sprite image")
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

// BuildImage makes the repository's sprite image: a fresh sprite with
// podman, claudeflow's sandbox image, the repository's own sandbox image built
// from the integration branch, and the agent CLI, checkpointed. The previous
// image is destroyed once the new one is recorded; runs already forked from
// it keep their copy.
func (s SpritesSandbox) BuildImage(ctx context.Context) (SpriteImage, error) {
	unlock, err := s.lock()
	if err != nil {
		return SpriteImage{}, err
	}
	defer unlock()
	cfg := s.e.Cfg
	repo := git.New(cfg.Paths.Root)
	if err := repo.Fetch(ctx); err != nil {
		s.e.logf("sprites: %v; building from the branch as last fetched", err)
	}
	key, err := s.imageKey(ctx)
	if err != nil {
		return SpriteImage{}, err
	}
	commit, _ := repo.Run(ctx, "rev-parse", "origin/"+cfg.Branches.Integration)
	previous, _ := s.loadImage()
	name := s.prefix() + "-image-" + randomHex(2)
	started := time.Now()
	s.e.logf("sprites: building the sprite image %s", name)
	keep := false
	defer func() {
		if !keep {
			_ = s.c.Destroy(context.WithoutCancel(ctx), name)
		}
	}()
	logPath := filepath.Join(s.dir, "image.log")
	var log bytes.Buffer
	defer func() { _ = os.WriteFile(logPath, log.Bytes(), 0o644) }()
	step := func(what string, out string, err error) error {
		fmt.Fprintf(&log, "== %s\n%s\n", what, out)
		if err != nil {
			return fmt.Errorf("%s: %w (see %s)", what, err, logPath)
		}
		return nil
	}

	if err := s.c.Create(ctx, name, cfg.Sandbox.Sprites.CPUs, cfg.Sandbox.Sprites.RAM); err != nil {
		return SpriteImage{}, err
	}
	_ = s.c.KeepAwake(ctx, name, "1h")
	out, err := s.c.Setup(ctx, name, true)
	if err := step("base setup", out, err); err != nil {
		return SpriteImage{}, err
	}
	if bin := s.agentBinary(); bin != "" {
		if err := step("agent CLI", "", s.c.Send(ctx, name, bin, spriteAgent, "755")); err != nil {
			return SpriteImage{}, err
		}
	}
	if err := s.c.SendReader(ctx, name, bytes.NewReader(sandboximage.Containerfile), "/var/tmp/image/claudeflow/Containerfile", "644"); err != nil {
		return SpriteImage{}, err
	}
	out, err = s.c.Exec(ctx, nil, name, "sudo", "bash", "-c",
		"podman build -q -t "+sandboximage.Tag+" /var/tmp/image/claudeflow 2>&1")
	if err := step("build "+sandboximage.Tag, out, err); err != nil {
		return SpriteImage{}, err
	}
	if f := cfg.Sandbox.Containerfile; f != "" {
		dir := filepath.Dir(f)
		// Not repo.Run: it trims its output, and a tar ends in zeros.
		archive, err := exec.CommandContext(ctx, "git", "-C", cfg.Paths.Root, "archive", "--format=tar",
			"origin/"+cfg.Branches.Integration, dir).Output()
		if err != nil {
			return SpriteImage{}, fmt.Errorf("archive %s: %w", dir, err)
		}
		out, err = s.c.Exec(ctx, bytes.NewReader(archive), name, "sudo", "bash", "-c",
			`set -e; mkdir -p /var/tmp/image/repo && tar -xf - -C /var/tmp/image/repo
			 podman build -q -t "$1" -f "/var/tmp/image/repo/$2" "/var/tmp/image/repo/$3" 2>&1`, "_", cfg.Sandbox.Image, f, dir)
		if err := step("build "+cfg.Sandbox.Image, out, err); err != nil {
			return SpriteImage{}, err
		}
	}
	img := SpriteImage{Sprite: name, Key: key, Commit: commit}
	if s.baking() {
		if err := s.bakeImage(ctx, name, &img, step); err != nil {
			return SpriteImage{}, err
		}
	}
	_, _ = s.c.Exec(ctx, nil, name, "sudo", "bash", "-c", "rm -rf /var/tmp/image /var/tmp/claudeflow-bake; mkdir -p "+spriteClaudeDir)
	cp, err := s.c.Checkpoint(ctx, name, "claudeflow sprite image for "+cfg.Repo)
	if err != nil {
		return SpriteImage{}, err
	}
	_ = s.c.KeepAwake(ctx, name, "")
	img.Checkpoint, img.At, img.Took = cp, time.Now().UTC(), time.Since(started)
	raw, _ := json.MarshalIndent(img, "", "  ")
	if err := os.WriteFile(s.imagePath(), append(raw, '\n'), 0o644); err != nil {
		return SpriteImage{}, err
	}
	keep = true
	s.e.logf("sprites: built %s@%s in %s", name, cp, img.Took.Truncate(time.Second))
	if previous.Sprite != "" && previous.Sprite != name {
		if err := s.c.Destroy(ctx, previous.Sprite); err == nil {
			s.e.logf("sprites: removed the previous sprite image %s", previous.Sprite)
		}
	}
	return img, nil
}

// bakeImage bakes as much of a run's start into the image on sprite name as
// can be: the claudeflow binary; the current prepared data; sandbox.image with
// the integration branch at img.Commit checked out and the install hook run;
// and the stack's images, pulled into slot 1's store by starting the stack
// once, as a run would, with a command that does nothing.
//
// GitHub's token is used to fetch and is passed over stdin; it is in no file
// and no layer, so the checkpoint holds none.
func (s SpritesSandbox) bakeImage(ctx context.Context, name string, img *SpriteImage, step func(string, string, error) error) error {
	cfg := s.e.Cfg
	// The run container mounts the agent's config directory; it must exist.
	if _, err := s.c.Exec(ctx, nil, name, "sudo", "mkdir", "-p", spriteClaudeDir); err != nil {
		return err
	}
	if err := step("claudeflow", "", s.c.Send(ctx, name, s.self, s.self, "755")); err != nil {
		return err
	}
	img.Self = fileID(s.self)
	if d := s.currentData(); d != "" {
		if err := step("data", "", s.sendData(ctx, name, d)); err != nil {
			return err
		}
		img.Data = d
	}

	b := NewBaker(cfg, s.e.Store, s.e.Log)
	img.Baked = b.Name
	token := githubToken(ctx)
	out, err := s.c.Exec(ctx, strings.NewReader(token+"\n"), name, "sudo", "bash", "-c", `
set -e; IFS= read -r GH_TOKEN || true; export GH_TOKEN
remote=$1 branch=$2 commit=$3 tag=$4 helper=$5 containerfile=$6
d=/var/tmp/image/bake; rm -rf "$d"; mkdir -p "$d"
git init -q --initial-branch="$branch" "$d/src"
git -C "$d/src" -c credential.helper="$helper" fetch -q --no-tags "$remote" "+refs/heads/$branch:refs/remotes/origin/$branch"
git -C "$d/src" checkout -q -B "$branch" "$commit"
git -C "$d/src" remote add origin "$remote"
git -C "$d/src" config "branch.$branch.remote" origin
git -C "$d/src" config "branch.$branch.merge" "refs/heads/$branch"
printf '%s' "$containerfile" > "$d/Containerfile"
podman build -q --pull=never -t "$tag" -f "$d/Containerfile" "$d" 2>&1
rm -rf "$d"`, "_", cfg.Sandbox.RemoteURL(cfg.Repo), cfg.Branches.Integration, img.Commit, b.Name,
		sandbox.CredentialHelper, b.Containerfile(cfg.Sandbox.Image, img.Commit))
	if err := step("bake "+b.Name, out, err); err != nil {
		return err
	}

	// Start the stack once, so that its images are in slot 1's store.
	dir := "/var/tmp/claudeflow-bake"
	spec := sandbox.Spec{
		RunID: "bake", Remote: cfg.Sandbox.RemoteURL(cfg.Repo), Workdir: sandboxWorkdir(cfg.Repo),
		Branch: cfg.Branches.Integration, StartPoint: cfg.Branches.Integration, Stack: true,
		Command: "true", Env: map[string]string{}, Timeout: 30 * time.Minute, Log: dir + "/bake.log",
	}
	s.stack(&spec, bakedSlot, cfg.Branches.Integration, img.Data)
	local, err := os.MkdirTemp(s.dir, "bake-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(local)
	if err := spec.Write(filepath.Join(local, "spec.json")); err != nil {
		return err
	}
	if err := s.c.Send(ctx, name, filepath.Join(local, "spec.json"), dir+"/spec.json", "600"); err != nil {
		return err
	}
	if _, err := s.c.Exec(ctx, nil, name, "sudo", "touch", spec.Log); err != nil {
		return err
	}
	secrets := map[string]string{}
	if token != "" {
		secrets["GH_TOKEN"] = token
	}
	p := s.podman()
	start := sandbox.Start{RunID: "bake", Image: b.Name, Slot: bakedSlot, Spec: dir + "/spec.json", Log: spec.Log, Data: img.Data, Secrets: secrets}
	env := envScript(secrets)
	fmt.Fprintf(env, "export CF_NAME=%s CF_LOG=%s\n", shellQuote(p.Name("bake")), shellQuote(spec.Log))
	args := append([]string{"sudo", "bash", "-c", `set -e; eval "$(cat)"; podman "$@" > /dev/null
code=$(podman wait "$CF_NAME"); podman rm -f "$CF_NAME" > /dev/null
tail -n 40 "$CF_LOG"; exit "$code"`, "_"}, p.RunArgs(start)...)
	out, err = s.c.Exec(ctx, env, name, args...)
	return step("start the stack once", out, err)
}

// sendData puts a generation of prepared data on sprite name, at its host
// path.
func (s SpritesSandbox) sendData(ctx context.Context, name, dir string) error {
	archive, err := tarDir(dir)
	if err != nil {
		return err
	}
	_, err = s.c.Exec(ctx, bytes.NewReader(archive), name, "sudo", "sh", "-c",
		`mkdir -p "$1" && tar -xf - -C "$1"`, "_", dir)
	return err
}

// podman is how a sprite starts a run's container.
func (s SpritesSandbox) podman() sandbox.Podman {
	cfg := s.e.Cfg
	return sandbox.Podman{
		Image: cfg.Sandbox.Image, Prefix: "claudeflow-" + slug(cfg.Repo), Repo: cfg.Repo, Self: s.self,
		Volumes: []string{
			// The nested podman needs the same nft wrapper as the sprite's.
			sprites.NftNoFibPath + ":/usr/local/bin/nft:ro",
			spriteAgent + ":" + spriteAgent + ":ro",
			spriteClaudeDir + ":" + spriteClaudeDir,
		},
	}
}

// stack fills in what a run with a stack needs to bring it up.
func (s SpritesSandbox) stack(spec *sandbox.Spec, slot int, branch, data string) {
	cfg := s.e.Cfg
	spec.Install = cfg.Hooks.Install
	spec.ComposeFile = cfg.Compose.File
	spec.ComposeProfiles = cfg.Compose.Profiles
	spec.Expose = cfg.Compose.Expose
	spec.ReadyTimeout = cfg.Compose.ReadyTimeout
	spec.AgentEnv = cfg.Agent.Env
	spec.ComposeEnv = map[string]string{
		"CLAUDEFLOW_SLOT":     strconv.Itoa(slot),
		"CLAUDEFLOW_WORKTREE": spec.Workdir,
		"CLAUDEFLOW_BRANCH":   branch,
		"CLAUDEFLOW_PROJECT":  "cf",
	}
	if data != "" {
		spec.ComposeEnv["CLAUDEFLOW_DATA"] = data
	}
}

// envScript exports secrets for a shell that evals it from stdin.
func envScript(secrets map[string]string) *bytes.Buffer {
	var env bytes.Buffer
	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&env, "export %s=%s\n", k, shellQuote(secrets[k]))
	}
	return &env
}

// Tidy destroys this repository's sprites that nothing needs: run sprites no
// recorded run names, and image sprites no record names.
func (s SpritesSandbox) Tidy(ctx context.Context) {
	unlock, err := s.lock()
	if err != nil {
		return
	}
	defer unlock()
	keep := map[string]bool{}
	if img, ok := s.loadImage(); ok {
		keep[img.Sprite] = true
	}
	runs, err := s.e.Store.Runs()
	if err != nil {
		return
	}
	for _, r := range runs {
		keep[r.Sandbox] = true
	}
	s.launching.Range(func(k, _ any) bool { keep[k.(string)] = true; return true })
	// A name is matched whole, so that another repository's whose name starts
	// with this one's is never taken for this one's.
	for p, rest := range map[string]*regexp.Regexp{
		s.runPrefix():          regexp.MustCompile(`^[a-z]+-[0-9]+-[0-9a-f]{4}$`),
		s.prefix() + "-image-": regexp.MustCompile(`^[0-9a-f]{4}$`),
	} {
		names, err := s.c.List(ctx, p)
		if err != nil {
			return
		}
		for _, n := range names {
			if keep[n] || !rest.MatchString(strings.TrimPrefix(n, p)) {
				continue
			}
			if s.c.Destroy(ctx, n) == nil {
				s.e.logf("sprites: removed %s, which nothing needs", n)
			}
		}
	}
}

func (s SpritesSandbox) specPath(id string) string {
	return filepath.Join(s.e.Store.Dir(), "sandbox", id+".json")
}

// Launch forks the run's sprite and starts its container there.
func (s SpritesSandbox) Launch(ctx context.Context, l Launch) (state.Run, error) {
	e, r := s.e, l.Run
	cfg := e.Cfg
	img, ok := s.loadImage()
	if !ok {
		e.logf("%s: no sprite image yet; building one first", r.ID())
		var err error
		if img, err = s.BuildImage(ctx); err != nil {
			return r, fmt.Errorf("build the sprite image: %w", err)
		}
	}
	workdir := sandboxWorkdir(cfg.Repo)
	spec := sandbox.Spec{
		RunID: r.ID(), Remote: cfg.Sandbox.RemoteURL(cfg.Repo), Workdir: workdir,
		Branch: r.Branch, StartPoint: cfg.Branches.Integration, Stack: r.Kind.HoldsSlot(),
		Command: l.Command, Args: l.Args, Env: maps.Clone(map[string]string(l.Env)),
		Timeout: l.Timeout, Log: r.Log,
	}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	// The agent CLI is the host's own build, which the sprite image carries.
	if bin := hostBinary(l.Command); bin != "" && bin == s.agentBinary() {
		spec.Command = spriteAgent
		spec.Env["DISABLE_AUTOUPDATER"] = "1"
	}
	spec.Env["CLAUDE_CONFIG_DIR"] = spriteClaudeDir
	spec.AuthorName, spec.AuthorEmail = authorOf(ctx, e.Repo)
	if spec.Stack {
		s.stack(&spec, r.Slot, r.Branch, r.Data)
	}
	if img.Baked != "" {
		spec.Bake = fmt.Sprintf("the sprite image's bake of %s at %.12s, baked %s ago",
			cfg.Branches.Integration, img.Commit, e.now().Sub(img.At).Truncate(time.Minute))
	}
	specPath := s.specPath(r.ID())
	if err := spec.Write(specPath); err != nil {
		return r, fmt.Errorf("write sandbox spec: %w", err)
	}

	// The secrets reach the container as variables passed by name: GitHub's
	// token, and whatever sandbox.env names that is set here. They travel
	// over stdin, never in a command line.
	secrets := map[string]string{}
	if token := githubToken(ctx); token != "" {
		secrets["GH_TOKEN"] = token
	}
	for _, n := range cfg.Sandbox.Env {
		if v, ok := os.LookupEnv(n); ok {
			secrets[n] = v
		}
	}
	inbox := l.Env["CLAUDEFLOW_INBOX"]
	p := s.podman()
	start := sandbox.Start{RunID: r.ID(), Spec: specPath, Log: r.Log, Inbox: inbox, Data: r.Data, Secrets: secrets}
	if img.Baked != "" {
		start.Image, start.Slot = img.Baked, bakedSlot
	}

	name := fmt.Sprintf("%s%s-%s", s.runPrefix(), r.ID(), randomHex(2))
	s.launching.Store(name, true)
	defer s.launching.Delete(name)
	r.Started = e.now()
	fail := func(err error) (state.Run, error) {
		_ = s.c.Destroy(context.WithoutCancel(ctx), name)
		return r, err
	}
	if err := s.c.Fork(ctx, img.Sprite, img.Checkpoint, name); err != nil {
		return r, err
	}
	if err := s.c.NoAutoIdle(ctx, name); err != nil {
		return fail(err)
	}
	// The log so far — the prompt claudeflow wrote — goes too, so that the
	// sprite's copy and this host's share a prefix and the transcript can be
	// pulled by offset. claudeflow and the data go only when the image does
	// not carry them already.
	sends := [][3]string{{specPath, specPath, "600"}, {r.Log, r.Log, "644"}}
	if img.Self == "" || img.Self != fileID(s.self) {
		sends = append(sends, [3]string{s.self, s.self, "755"})
	}
	if _, err := os.Stat(r.Log); errors.Is(err, os.ErrNotExist) {
		_ = touch(r.Log)
	}
	for _, f := range sends {
		if err := s.c.Send(ctx, name, f[0], f[1], f[2]); err != nil {
			return fail(fmt.Errorf("send %s: %w", filepath.Base(f[0]), err))
		}
	}
	if r.Data != "" && r.Data != img.Data {
		if err := s.sendData(ctx, name, r.Data); err != nil {
			return fail(fmt.Errorf("send the data: %w", err))
		}
	}
	if inbox != "" {
		if _, err := s.c.Exec(ctx, nil, name, "sudo", "mkdir", "-p", inbox+"/pending", inbox+"/delivered"); err != nil {
			return fail(err)
		}
	}
	args := append([]string{"sudo", "bash", "-c", `set -e; eval "$(cat)"; exec podman "$@"`, "_"}, p.RunArgs(start)...)
	if _, err := s.c.Exec(ctx, envScript(secrets), name, args...); err != nil {
		return fail(fmt.Errorf("start the sandbox on %s: %w", name, err))
	}
	r.Sandbox = name
	r.PID = 0
	r.Worktree = ""
	e.logf("%s: running on sprite %s, forked from %s@%s", r.ID(), name, img.Sprite, img.Checkpoint)
	return r, nil
}

// container is the name of a run's container on its sprite.
func (s SpritesSandbox) container(r state.Run) string {
	return s.podman().Name(r.ID())
}

// Alive errs towards alive, as the container sandbox does. It also brings
// the run's transcript and inbox up to date.
func (s SpritesSandbox) Alive(r state.Run) bool {
	if r.Sandbox == "" {
		return false
	}
	if s.onHost(r) {
		return s.host.Alive(r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s.sync(ctx, r)
	out, err := s.c.Exec(ctx, nil, r.Sandbox, "sudo", "podman", "inspect", "-f", "{{.State.Status}}", s.container(r))
	if err != nil {
		if strings.Contains(err.Error(), "no such container") || strings.Contains(err.Error(), "no such object") {
			return false
		}
		// A sprite that is gone took its run with it.
		if names, lerr := s.c.List(ctx, r.Sandbox); lerr == nil && !slices.Contains(names, r.Sandbox) {
			return false
		}
		s.e.logf("%s: could not inspect %s, assuming it is still running: %v", r.ID(), r.Sandbox, err)
		return true
	}
	return strings.TrimSpace(out) == "running"
}

// TranscriptEvery is how often live runs' transcripts are pulled from their
// sprites, between the engine's own checks.
const TranscriptEvery = 15 * time.Second

// SyncTranscripts pulls every live sprite run's transcript, and pushes it
// any comments, every interval until ctx ends. Without it a transcript is
// only as fresh as the last tick, and a sprite lost between ticks takes
// everything written since with it.
func (s SpritesSandbox) SyncTranscripts(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		runs, err := s.e.Store.Runs()
		if err != nil {
			continue
		}
		var wg sync.WaitGroup
		for _, r := range runs {
			if !r.InPhase(state.PhaseRunning) || r.Sandbox == "" || s.onHost(r) {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				s.sync(c, r)
			}()
		}
		wg.Wait()
	}
}

// sync pulls what the run has added to its transcript since the last pull,
// and hands the run any comments that arrived for it.
func (s SpritesSandbox) sync(ctx context.Context, r state.Run) {
	if s.syncing != nil {
		mu, _ := s.syncing.LoadOrStore(r.ID(), &sync.Mutex{})
		mu.(*sync.Mutex).Lock()
		defer mu.(*sync.Mutex).Unlock()
	}
	if r.Log != "" {
		var have int64
		if info, err := os.Stat(r.Log); err == nil {
			have = info.Size()
		}
		out, err := s.c.Exec(ctx, nil, r.Sandbox, "sudo", "tail", "-c", "+"+strconv.FormatInt(have+1, 10), r.Log)
		if err == nil && out != "" {
			if f, err := os.OpenFile(r.Log, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
				_, _ = f.WriteString(out)
				_ = f.Close()
			}
		}
	}
	inbox := s.e.Store.InboxDir(r.ID())
	pending, _ := filepath.Glob(filepath.Join(inbox, "pending", "*"))
	if len(pending) == 0 {
		return
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range pending {
		body, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		_ = tw.WriteHeader(&tar.Header{Name: filepath.Base(f), Mode: 0o644, Size: int64(len(body)), ModTime: time.Now()})
		_, _ = tw.Write(body)
	}
	_ = tw.Close()
	// Whatever the run has not seen goes into its pending/; whatever it has
	// handed over is moved to delivered/ here too, so both sides agree.
	out, err := s.c.Exec(ctx, &buf, r.Sandbox, "sudo", "bash", "-c", `
set -e; d=$1; mkdir -p "$d/pending" "$d/delivered"; t=$(mktemp -d); tar -xf - -C "$t"
for f in "$t"/*; do [ -e "$f" ] || continue; b=${f##*/}
  [ -e "$d/pending/$b" ] || [ -e "$d/delivered/$b" ] || cp "$f" "$d/pending/$b"; done
rm -rf "$t"; ls "$d/delivered"`, "_", inbox)
	if err != nil {
		return
	}
	for _, b := range strings.Fields(out) {
		src := filepath.Join(inbox, "pending", b)
		if _, err := os.Stat(src); err == nil {
			_ = os.MkdirAll(filepath.Join(inbox, "delivered"), 0o755)
			_ = os.Rename(src, filepath.Join(inbox, "delivered", b))
		}
	}
}

func (s SpritesSandbox) Stop(r state.Run) error {
	if r.Sandbox == "" {
		return nil
	}
	if s.onHost(r) {
		return s.host.Stop(r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err := s.c.Exec(ctx, nil, r.Sandbox, "sudo", "podman", "stop", "-t", "30", s.container(r))
	if sprites.NotFound(err) {
		return nil
	}
	return err
}

// Teardown takes the last of the transcript and destroys the run's sprite.
func (s SpritesSandbox) Teardown(ctx context.Context, r state.Run) error {
	if r.Sandbox == "" {
		return nil
	}
	if s.onHost(r) {
		return s.host.Teardown(ctx, r)
	}
	s.sync(ctx, r)
	_ = os.Remove(s.specPath(r.ID()))
	if err := s.c.Destroy(ctx, r.Sandbox); err != nil && !sprites.NotFound(err) {
		return err
	}
	return nil
}

// Busy is false but for a run still in a container on this host: every
// sprite run has a machine of its own, so a slot is only a number there.
func (s SpritesSandbox) Busy(ctx context.Context, slot int) (bool, error) {
	if busy, err := s.host.Busy(ctx, slot); err == nil && busy {
		return true, nil
	}
	return false, nil
}

// tarDir archives a directory's contents.
func tarDir(dir string) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = rel
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			_, err = tw.Write(body)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Close first: it writes the last file's padding and the end of the
	// archive, which buf.Bytes() taken before it would lack.
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sha256Sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func touch(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}
