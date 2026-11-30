// Package bake keeps a project's baked image: the sandbox image with the
// integration branch checked out where a run works and the install hook
// already run.
//
// A sandboxed run starts from nothing but its image. Without a bake, every
// run clones the repository and installs every dependency before its agent
// starts. With one, the run fetches what changed since the bake and runs the
// install hook, which finds almost everything already in place. The run does
// the same steps either way, so a stale bake costs time and never
// correctness: baking only changes how much of the work is already done.
//
// The source going into an image is taken from the host's checkout, from its
// remote-tracking copy of the integration branch, and given the run's remote
// with no credentials. No token is needed to build an image and none is in
// one.
package bake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Labels on a baked image.
const (
	LabelRepo   = "claudeflow.bake.repo"
	LabelBase   = "claudeflow.bake.base"
	LabelCommit = "claudeflow.bake.commit"
)

// Baker builds and tracks one project's baked image.
type Baker struct {
	// Podman is the podman binary. Empty means "podman".
	Podman string
	// Base is the sandbox image a bake is built from.
	Base string
	// Name is the baked image's name, which each bake moves to the new image.
	Name string
	// Repo is the repository, as owner/name, for labels.
	Repo string
	// Remote is the URL the baked checkout's origin is set to: the one a run
	// fetches from and pushes to.
	Remote string
	// Root is the host checkout the source is taken from.
	Root string
	// Branch is the integration branch.
	Branch string
	// Workdir is where the checkout goes in the image: where a run works.
	Workdir string
	// Install is the project's install hook. Empty bakes the checkout alone.
	Install string
	// Mounts are the sandbox's bind mounts, "host:container[:ro]", given to
	// the install hook as they are given to a run, so that a tool keeping a
	// store on one finds it at the same path at bake time and at run time.
	Mounts []string
	// Every is the longest a bake is kept.
	Every time.Duration
	// Watch lists the git pathspecs whose change on the integration branch
	// makes a bake due early.
	Watch []string
	// Dir holds the bake's record, its build logs and its build contexts.
	Dir string
	// Log receives progress lines. Optional.
	Log func(format string, args ...any)
}

// Record is what the last bake left.
type Record struct {
	// Image is the baked image's ID. Empty until a bake has succeeded.
	Image string `json:"image,omitempty"`
	// Base is the ID of the sandbox image it was baked from.
	Base string `json:"base,omitempty"`
	// Commit is the integration branch commit it was baked at.
	Commit string        `json:"commit,omitempty"`
	At     time.Time     `json:"at,omitzero"`
	Took   time.Duration `json:"took,omitempty"`
	// Log is the last bake's build log, successful or not.
	Log string `json:"log,omitempty"`
	// FailedAt and Err describe the last attempt when it failed. A failed
	// attempt leaves Image alone: runs keep the previous bake.
	FailedAt time.Time `json:"failedAt,omitzero"`
	Err      string    `json:"err,omitempty"`
	// Superseded are earlier bakes' image IDs not yet removed, because a run
	// was still using them.
	Superseded []string `json:"superseded,omitempty"`
}

func (b Baker) logf(format string, args ...any) {
	if b.Log != nil {
		b.Log(format, args...)
	}
}

func (b Baker) podman() string {
	if b.Podman == "" {
		return "podman"
	}
	return b.Podman
}

func (b Baker) recordPath() string { return filepath.Join(b.Dir, "bake.json") }

// Last reads the last bake's record. No record is the zero Record.
func (b Baker) Last() (Record, error) {
	raw, err := os.ReadFile(b.recordPath())
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, nil
	}
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, fmt.Errorf("parse %s: %w", b.recordPath(), err)
	}
	return r, nil
}

func (b Baker) save(r Record) error {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return err
	}
	tmp := b.recordPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, b.recordPath())
}

// Image is the image a run should start from now: the baked one when there
// is one baked from the current base, and the base otherwise.
//
// A bake from an older base carries the toolchain the operator has since
// replaced. Its dependencies are the cheaper thing to lose, so a run starts
// from the new base and installs them itself until the next bake.
func (b Baker) Image(ctx context.Context) (image string, baked Record) {
	r, err := b.Last()
	if err != nil || r.Image == "" {
		return b.Base, Record{}
	}
	base, err := b.imageID(ctx, b.Base)
	if err != nil || base != r.Base {
		return b.Base, Record{}
	}
	// The image itself, by ID: the name may move to a newer bake while the
	// run is starting, and the record is what was checked.
	if _, err := b.imageID(ctx, r.Image); err != nil {
		return b.Base, Record{}
	}
	return r.Image, r
}

// Due reports whether a bake is due, and why.
func (b Baker) Due(ctx context.Context, now time.Time) (bool, string) {
	r, err := b.Last()
	if err != nil {
		return true, err.Error()
	}
	if r.Image == "" {
		return true, "nothing baked yet"
	}
	if _, err := b.imageID(ctx, r.Image); err != nil {
		return true, "the baked image is gone"
	}
	base, err := b.imageID(ctx, b.Base)
	if err != nil {
		// Nothing can be baked without the base; saying so is doctor's job.
		return false, ""
	}
	if base != r.Base {
		return true, b.Base + " has changed since the bake"
	}
	if age := now.Sub(r.At); age >= b.Every {
		return true, fmt.Sprintf("baked %s ago", age.Truncate(time.Minute))
	}
	if changed := b.watchedChanges(ctx, r.Commit); len(changed) > 0 {
		return true, strings.Join(changed, ", ") + " changed since the bake"
	}
	return false, ""
}

// watchedChanges lists watched files that differ between the baked commit
// and the integration branch as the host last fetched it.
func (b Baker) watchedChanges(ctx context.Context, baked string) []string {
	if baked == "" || len(b.Watch) == 0 {
		return nil
	}
	head, err := b.git(ctx, b.Root, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b.Branch)
	if err != nil || head == baked {
		return nil
	}
	args := append([]string{"diff", "--name-only", baked, head, "--"}, b.Watch...)
	out, err := b.git(ctx, b.Root, args...)
	if err != nil {
		// The baked commit may be gone from the host's checkout after a
		// force push; the schedule still catches up.
		return nil
	}
	return strings.Fields(out)
}

// Bake builds a new baked image from the integration branch as the host last
// fetched it, moves Name to it, and records it. A failed bake is recorded
// too, and leaves the previous one in place.
func (b Baker) Bake(ctx context.Context) (Record, error) {
	prev, err := b.Last()
	if err != nil {
		prev = Record{}
	}
	started := time.Now()
	logPath := filepath.Join(b.Dir, "logs", "bake-"+started.UTC().Format("20060102T150405Z")+".log")
	r, err := b.build(ctx, logPath)
	if err != nil {
		failed := prev
		failed.FailedAt, failed.Err, failed.Log = time.Now(), err.Error(), logPath
		if serr := b.save(failed); serr != nil {
			b.logf("bake: could not record the failure: %v", serr)
		}
		return failed, err
	}
	b.warm(ctx, r.Image)
	r.At, r.Took, r.Log = started, time.Since(started), logPath
	r.Superseded = prev.Superseded
	if prev.Image != "" && prev.Image != r.Image {
		r.Superseded = append(r.Superseded, prev.Image)
	}
	r.Superseded = b.removeUnused(ctx, r.Superseded)
	if err := b.save(r); err != nil {
		return r, err
	}
	b.pruneLogs(logPath)
	return r, nil
}

func (b Baker) build(ctx context.Context, logPath string) (Record, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return Record{}, err
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		return Record{}, err
	}
	defer logFile.Close()

	base, err := b.imageID(ctx, b.Base)
	if err != nil {
		return Record{}, fmt.Errorf("the sandbox image %s is not on this host: %w", b.Base, err)
	}
	commit, err := b.git(ctx, b.Root, "rev-parse", "--verify", "refs/remotes/origin/"+b.Branch)
	if err != nil {
		return Record{}, fmt.Errorf("find origin/%s in %s: %w", b.Branch, b.Root, err)
	}
	work, err := os.MkdirTemp(b.Dir, "context-")
	if err != nil {
		return Record{}, err
	}
	defer os.RemoveAll(work)

	args := []string{"build", "--pull=never", "--tag", b.Name, "--file", filepath.Join(work, "Containerfile")}
	maps, err := b.keepIDMaps(ctx)
	if err != nil {
		return Record{}, err
	}
	args = append(args, maps...)
	for _, m := range b.Mounts {
		m = expandHome(m)
		if err := ensureSource(m); err != nil {
			return Record{}, err
		}
		args = append(args, "--volume", m)
	}

	// Every bake starts from the sandbox image. Building on the previous
	// bake would write only what changed, but podman copies a whole image
	// the first time it is used under a run's user mapping, where the kernel
	// cannot shift IDs on a mount, and a chain of bakes keeps every link's
	// copy: gigabytes per bake. One bake and one copy is the cheaper trade.
	user, err := b.inspect(ctx, base, "{{.Config.User}}")
	if err != nil {
		return Record{}, err
	}
	if err := b.source(ctx, filepath.Join(work, "src"), commit); err != nil {
		return Record{}, fmt.Errorf("prepare the source: %w", err)
	}
	containerfile := b.containerfile(base, strings.TrimSpace(user), commit)
	b.logf("bake: building %s at %s from %s (log %s)", b.Name, short(commit), b.Base, logPath)
	if err := os.WriteFile(filepath.Join(work, "Containerfile"), []byte(containerfile), 0o644); err != nil {
		return Record{}, err
	}
	args = append(args, work)
	cmd := exec.CommandContext(ctx, b.podman(), args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Run(); err != nil {
		return Record{}, fmt.Errorf("podman build failed (%w); see %s", err, logPath)
	}
	id, err := b.imageID(ctx, b.Name)
	if err != nil {
		return Record{}, err
	}
	return Record{Image: id, Base: base, Commit: commit}, nil
}

// warm makes podman prepare the new bake for a run.
//
// A run is started with --userns=keep-id. Where the kernel cannot shift IDs
// on a mount, podman gives an image its first such container by copying the
// whole image with its owners changed, and keeps the copy: for a few
// gigabytes that is a minute and a half. Paying it here, in the background,
// keeps it off the first run after every bake.
func (b Baker) warm(ctx context.Context, image string) {
	if os.Getuid() == 0 {
		return
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, b.podman(), "run", "--rm", "--userns=keep-id", "--entrypoint", "true", image)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		b.logf("bake: could not prepare %s for runs (%v: %s); the first run will", short(image), err, strings.TrimSpace(stderr.String()))
		return
	}
	b.logf("bake: prepared %s for runs in %s", short(image), time.Since(began).Truncate(time.Second))
}

// source makes the checkout that goes into the image: the integration branch
// at commit with its history, from the host's own objects, and the run's
// remote as origin. Nothing is borrowed from the host by path — the image
// will not have the host's filesystem — and no credential is written.
func (b Baker) source(ctx context.Context, dir, commit string) error {
	steps := [][]string{
		{"init", "--quiet", "--initial-branch=" + b.Branch, dir},
		{"-C", dir, "fetch", "--quiet", "--no-tags", b.Root, "+refs/remotes/origin/" + b.Branch + ":refs/remotes/origin/" + b.Branch},
		{"-C", dir, "checkout", "--quiet", "-B", b.Branch, commit},
		{"-C", dir, "remote", "add", "origin", b.Remote},
		{"-C", dir, "config", "branch." + b.Branch + ".remote", "origin"},
		{"-C", dir, "config", "branch." + b.Branch + ".merge", "refs/heads/" + b.Branch},
	}
	for _, args := range steps {
		if _, err := b.git(ctx, "", args...); err != nil {
			return err
		}
	}
	return nil
}

// keepIDMaps are the build's user namespace mappings: the ones a run's
// --userns=keep-id gives it, which podman build does not offer by name.
//
// A run's image user is the operator, so what it writes through a mount is
// the operator's and a mount the operator owns is its own. The install hook
// must see the same at bake time: a tool's lock directory on a mount is
// refused unless the user owns it, and anything written into a shared store
// must be the operator's, not a subordinate ID the host cannot use.
//
// The operator's ID maps to itself, and the IDs around it to the operator's
// subordinate range, as keep-id lays them out. Rootful podman needs none.
func (b Baker) keepIDMaps(ctx context.Context) ([]string, error) {
	if os.Getuid() == 0 {
		return nil, nil
	}
	out, err := b.run(ctx, "info", "--format", "{{json .Host.IDMappings}}")
	if err != nil {
		return nil, err
	}
	var m struct {
		UIDMap []idMap `json:"uidmap"`
		GIDMap []idMap `json:"gidmap"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return nil, fmt.Errorf("read podman's ID mappings: %w", err)
	}
	var args []string
	for _, kind := range []struct {
		flag string
		id   int
		maps []idMap
	}{
		{"--userns-uid-map", os.Getuid(), m.UIDMap},
		{"--userns-gid-map", os.Getgid(), m.GIDMap},
	} {
		sub := subordinate(kind.maps)
		if sub <= kind.id {
			return nil, fmt.Errorf("the subordinate ID range (%d) is too small to map ID %d as a run does", sub, kind.id)
		}
		args = append(args,
			fmt.Sprintf("%s=0:1:%d", kind.flag, kind.id),
			fmt.Sprintf("%s=%d:0:1", kind.flag, kind.id),
			fmt.Sprintf("%s=%d:%d:%d", kind.flag, kind.id+1, kind.id+1, sub-kind.id))
	}
	return args, nil
}

type idMap struct {
	ContainerID int `json:"container_id"`
	Size        int `json:"size"`
}

// subordinate is the size of the rootless namespace's subordinate range: the
// mapping that starts at ID 1.
func subordinate(maps []idMap) int {
	for _, m := range maps {
		if m.ContainerID == 1 {
			return m.Size
		}
	}
	return 0
}

// containerfile is the bake's build: the checkout, owned by the image's user,
// and the install hook run in it as a run would run it.
func (b Baker) containerfile(base, user, commit string) string {
	var f strings.Builder
	fmt.Fprintf(&f, "FROM %s\n", base)
	// The work directory's parents, created as the image's user, so that the
	// run owns everything on its path as it would without a bake.
	fmt.Fprintf(&f, "RUN %s\n", jsonArgs("mkdir", "-p", b.Workdir))
	if user != "" {
		fmt.Fprintf(&f, "COPY --chown=%s src/ %s/\n", user, b.Workdir)
	} else {
		fmt.Fprintf(&f, "COPY src/ %s/\n", b.Workdir)
	}
	if b.Install != "" {
		fmt.Fprintf(&f, "RUN %s\n", jsonArgs("env",
			"CLAUDEFLOW_WORKTREE="+b.Workdir, "CLAUDEFLOW_REPO="+b.Repo, "CLAUDEFLOW_BAKE=1",
			"sh", "-c", `cd "$CLAUDEFLOW_WORKTREE" && `+b.Install))
	}
	fmt.Fprintf(&f, "LABEL %s=%s %s=%s %s=%s\n",
		LabelRepo, quoteLabel(b.Repo), LabelBase, quoteLabel(base), LabelCommit, quoteLabel(commit))
	return f.String()
}

// removeUnused removes superseded bakes no container uses, returning the ones
// it had to keep.
func (b Baker) removeUnused(ctx context.Context, ids []string) []string {
	var kept []string
	for _, id := range ids {
		if _, err := b.imageID(ctx, id); err != nil {
			continue // already gone
		}
		out, err := b.run(ctx, "ps", "--all", "--quiet", "--filter", "ancestor="+id)
		if err != nil || strings.TrimSpace(out) != "" {
			kept = append(kept, id)
			continue
		}
		if _, err := b.run(ctx, "rmi", id); err != nil {
			kept = append(kept, id)
			continue
		}
		b.logf("bake: removed the superseded bake %s", short(id))
	}
	return kept
}

// Tidy removes superseded bakes that runs have since let go of.
func (b Baker) Tidy(ctx context.Context) {
	r, err := b.Last()
	if err != nil || len(r.Superseded) == 0 {
		return
	}
	kept := b.removeUnused(ctx, r.Superseded)
	if len(kept) == len(r.Superseded) {
		return
	}
	r.Superseded = kept
	if err := b.save(r); err != nil {
		b.logf("bake: %v", err)
	}
}

// pruneLogs keeps the ten newest build logs, and the current one.
func (b Baker) pruneLogs(keep string) {
	logs, _ := filepath.Glob(filepath.Join(b.Dir, "logs", "bake-*.log"))
	if len(logs) <= 10 {
		return
	}
	// The names sort by time.
	for _, l := range logs[:len(logs)-10] {
		if l != keep {
			_ = os.Remove(l)
		}
	}
}

func (b Baker) imageID(ctx context.Context, ref string) (string, error) {
	out, err := b.inspect(ctx, ref, "{{.Id}}")
	return strings.TrimSpace(out), err
}

func (b Baker) inspect(ctx context.Context, ref, format string) (string, error) {
	return b.run(ctx, "image", "inspect", "--format", format, ref)
}

func (b Baker) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, b.podman(), args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", b.podman(), strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func (b Baker) git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// jsonArgs is an exec-form instruction's argument list. It needs no shell
// quoting, so a hook is passed exactly as written.
func jsonArgs(args ...string) string {
	raw, _ := json.Marshal(args)
	return string(raw)
}

func quoteLabel(v string) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func short(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ensureSource creates the host side of a "host:container[:opts]" mount when
// nothing is there, as a run does.
func ensureSource(mount string) error {
	host, _, _ := strings.Cut(mount, ":")
	if host == "" || !filepath.IsAbs(host) {
		return nil
	}
	if _, err := os.Lstat(host); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return os.MkdirAll(host, 0o700)
}

func expandHome(mount string) string {
	if !strings.HasPrefix(mount, "~/") {
		return mount
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return mount
	}
	return filepath.Join(home, mount[2:])
}
