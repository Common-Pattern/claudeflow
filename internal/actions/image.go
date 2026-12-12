package actions

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/git"
)

// The runner base's setup, run as root in a fresh sprite. A change to either
// file changes the base's key, so a claudeflow that ships a new one rebuilds
// the base the next time it serves.
var (
	//go:embed sprite/setup.sh
	setupScript []byte
	//go:embed sprite/nft-nofib
	nftNoFib []byte
)

// Image is a sprite checkpoint that runners fork from: the repository's
// runner base, or its bake.
type Image struct {
	Sprite     string `json:"sprite"`
	Checkpoint string `json:"checkpoint"`
	// Key is what the image was made from. An image whose key differs from
	// the one the configuration now gives is remade.
	Key string `json:"key"`
	// Base is the base a bake was forked from, as sprite@checkpoint.
	Base string `json:"base,omitempty"`
	// Commit is the integration branch commit a bake installed.
	Commit string        `json:"commit,omitempty"`
	At     time.Time     `json:"at"`
	Took   time.Duration `json:"took"`
}

// Ref is the image as fly names a fork's source.
func (i Image) Ref() string { return i.Sprite + "@" + i.Checkpoint }

func (p *Pool) imagePath(kind string) string { return filepath.Join(p.Dir, kind+".json") }

func (p *Pool) loadImage(kind string) (Image, bool) {
	raw, err := os.ReadFile(p.imagePath(kind))
	if err != nil {
		return Image{}, false
	}
	var i Image
	if json.Unmarshal(raw, &i) != nil || i.Sprite == "" || i.Checkpoint == "" {
		return Image{}, false
	}
	return i, true
}

func (p *Pool) saveImage(kind string, i Image) error {
	raw, err := json.MarshalIndent(i, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.imagePath(kind) + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p.imagePath(kind))
}

func hash(parts ...string) string {
	h := sha256.New()
	for _, s := range parts {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// baseKey is what the runner base is made from.
func (p *Pool) baseKey() string {
	return hash(string(setupScript), string(nftNoFib), p.Cfg.Sprites.Org,
		fmt.Sprint(p.Cfg.Sprites.CPUs), fmt.Sprint(p.Cfg.Sprites.RAM))
}

// bakeKey is what a bake is made from, beside its base and the watched files.
func (p *Pool) bakeKey() string {
	return hash(p.Cfg.Bake.Script, strings.Join(p.Cfg.Bake.Watch, "\n"))
}

// errBusy means another claudeflow process for this repository is building
// an image right now.
var errBusy = errors.New("another claudeflow for this repository is building a runner image")

// lock holds the image lock, so that `claudeflow actions bake` and serve never
// build at once and neither tidies away what the other is making.
func (p *Pool) lock() (func(), error) {
	if err := os.MkdirAll(p.Dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(p.Dir, "image.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errBusy
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

// Source is the image a runner forks from: the bake, while it was made from
// the current base, or else the base.
func (p *Pool) Source() (Image, error) {
	base, ok := p.loadImage("base")
	if !ok || base.Key != p.baseKey() {
		return Image{}, errors.New("the runner base is not built yet")
	}
	if p.Cfg.Bake.Script != "" {
		if b, ok := p.loadImage("bake"); ok && b.Base == base.Ref() {
			return b, nil
		}
	}
	return base, nil
}

// BaseDue reports whether the runner base needs building, and why.
func (p *Pool) BaseDue() (bool, string) {
	base, ok := p.loadImage("base")
	switch {
	case !ok:
		return true, "no runner base yet"
	case base.Key != p.baseKey():
		return true, "the runner base's setup or size changed"
	}
	return false, ""
}

// BuildBase makes the repository's runner base: a fresh sprite set up by the
// embedded setup script, checkpointed. The previous base is destroyed once
// the new one is recorded; runners already forked from it keep their copy.
func (p *Pool) BuildBase(ctx context.Context) (Image, error) {
	unlock, err := p.lock()
	if err != nil {
		return Image{}, err
	}
	defer unlock()
	previous, _ := p.loadImage("base")
	name := p.prefix() + "-base-" + randHex(2)
	started := time.Now()
	p.logf("actions: building the runner base %s", name)
	keep := false
	defer func() {
		if !keep {
			_ = p.destroy(context.WithoutCancel(ctx), name)
		}
	}()
	if _, err := p.fly(ctx, nil, "create", name, "--init", "systemd", "--skip-console",
		"--max-cpus", fmt.Sprint(p.Cfg.Sprites.CPUs), "--max-ram-gb", fmt.Sprint(p.Cfg.Sprites.RAM)); err != nil {
		return Image{}, err
	}
	_, _ = p.fly(ctx, nil, "keep-awake", name, "--for", "1h")
	dir, err := os.MkdirTemp("", "claudeflow-base-")
	if err != nil {
		return Image{}, err
	}
	defer os.RemoveAll(dir)
	for file, body := range map[string][]byte{"setup.sh": setupScript, "nft-nofib": nftNoFib} {
		local := filepath.Join(dir, file)
		if err := os.WriteFile(local, body, 0o755); err != nil {
			return Image{}, err
		}
		if _, err := p.fly(ctx, nil, "file", "push", "-p", "-s", name, local, "/var/tmp/sprite-base/"+file); err != nil {
			return Image{}, err
		}
	}
	out, err := p.fly(ctx, nil, "exec", "-s", name, "--", "sudo", "bash", "-c", "bash /var/tmp/sprite-base/setup.sh 2>&1")
	p.writeLog("base.log", out)
	if err != nil {
		return Image{}, fmt.Errorf("setting up %s: %w (see %s)", name, err, filepath.Join(p.Dir, "base.log"))
	}
	_, _ = p.fly(ctx, nil, "exec", "-s", name, "--", "sudo", "rm", "-rf", "/var/tmp/sprite-base")
	cp, err := p.checkpoint(ctx, name, "claudeflow runner base for "+p.Repo)
	if err != nil {
		return Image{}, err
	}
	_, _ = p.fly(ctx, nil, "keep-awake", name, "--release")
	img := Image{Sprite: name, Checkpoint: cp, Key: p.baseKey(), At: time.Now().UTC(), Took: time.Since(started)}
	if err := p.saveImage("base", img); err != nil {
		return Image{}, err
	}
	keep = true
	p.logf("actions: built the runner base %s in %s", img.Ref(), img.Took.Truncate(time.Second))
	if previous.Sprite != "" && previous.Sprite != name {
		if err := p.destroy(ctx, previous.Sprite); err == nil {
			p.logf("actions: removed the previous runner base %s", previous.Sprite)
		}
	}
	return img, nil
}

// integrationCommit is the integration branch's head as last fetched.
func (p *Pool) integrationCommit(ctx context.Context) (string, error) {
	return git.New(p.Root).Run(ctx, "rev-parse", "--verify", "refs/remotes/origin/"+p.Branch+"^{commit}")
}

// BakeDue reports whether the bake needs remaking, and why. The integration
// branch is read as last fetched.
func (p *Pool) BakeDue(ctx context.Context, now time.Time) (bool, string) {
	if p.Cfg.Bake.Script == "" {
		return false, ""
	}
	base, ok := p.loadImage("base")
	if !ok {
		return false, "" // the base comes first
	}
	b, ok := p.loadImage("bake")
	switch {
	case !ok:
		return true, "no bake yet"
	case b.Base != base.Ref():
		return true, "the runner base was rebuilt"
	case b.Key != p.bakeKey():
		return true, "actions.bake changed"
	case now.Sub(b.At) >= p.Cfg.Bake.Every:
		return true, fmt.Sprintf("older than %s", p.Cfg.Bake.Every)
	}
	head, err := p.integrationCommit(ctx)
	if err != nil || head == b.Commit {
		return false, ""
	}
	args := append([]string{"diff", "--quiet", b.Commit, head, "--", p.Cfg.Bake.Script}, p.Cfg.Bake.Watch...)
	if _, err := git.New(p.Root).Run(ctx, args...); err != nil {
		var ce *git.CommandError
		if errors.As(err, &ce) && ce.ExitCode == 1 {
			return true, "the bake script or a watched file changed on " + p.Branch
		}
		// The baked commit is gone from this checkout: compare nothing,
		// bake again.
		return true, "the baked commit is not in this checkout"
	}
	return false, ""
}

// Bake forks the runner base, unpacks the integration branch where
// actions/checkout will put it, runs the bake script there, removes the
// checkout and checkpoints the sprite. The sprite never sees a GitHub token:
// the source is archived on this host and pushed in.
func (p *Pool) Bake(ctx context.Context) (Image, error) {
	if p.Cfg.Bake.Script == "" {
		return Image{}, errors.New("actions.bake.script is not set")
	}
	unlock, err := p.lock()
	if err != nil {
		return Image{}, err
	}
	defer unlock()
	base, ok := p.loadImage("base")
	if !ok {
		return Image{}, errors.New("the runner base is not built yet")
	}
	commit, err := p.integrationCommit(ctx)
	if err != nil {
		return Image{}, fmt.Errorf("integration branch %s: %w", p.Branch, err)
	}
	previous, _ := p.loadImage("bake")
	name := fmt.Sprintf("%s-bake-%.8s-%s", p.prefix(), commit, randHex(2))
	started := time.Now()
	p.logf("actions: baking %s at %.12s into %s", p.Branch, commit, name)

	dir, err := os.MkdirTemp("", "claudeflow-bake-")
	if err != nil {
		return Image{}, err
	}
	defer os.RemoveAll(dir)
	tarball := filepath.Join(dir, "src.tar.gz")
	if _, err := git.New(p.Root).Run(ctx, "archive", "--format=tar.gz", "-o", tarball, commit); err != nil {
		return Image{}, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = p.destroy(context.WithoutCancel(ctx), name)
		}
	}()
	if _, err := p.fly(ctx, nil, "fork", base.Sprite, "--checkpoint", base.Checkpoint, "--name", name); err != nil {
		return Image{}, err
	}
	_, _ = p.fly(ctx, nil, "keep-awake", name, "--for", "1h")
	if _, err := p.fly(ctx, nil, "file", "push", "-p", "-s", name, tarball, "/var/tmp/bake/src.tar.gz"); err != nil {
		return Image{}, err
	}
	// Where the runner puts the repository: _work/<name>/<name>, with
	// _work/<name> its RUNNER_WORKSPACE.
	ws := "/opt/actions-runner/_work/" + p.name()
	out, err := p.fly(ctx, nil, "exec", "-s", name, "--", "sudo", "env",
		"RUNNER_WORKSPACE="+ws, "SRC="+ws+"/"+p.name(), "SCRIPT="+p.Cfg.Bake.Script, "bash", "-c", `
exec 2>&1
set -euo pipefail
mkdir -p "$SRC" && tar -xzf /var/tmp/bake/src.tar.gz -C "$SRC"
cd "$SRC" && bash "./$SCRIPT"
# actions/checkout fetches into an empty directory; leave it one.
cd / && rm -rf "$SRC" /var/tmp/bake
podman container prune -f > /dev/null 2>&1 || true
rm -rf /opt/actions-runner/_diag/*
`)
	p.writeLog("bake.log", out)
	if err != nil {
		return Image{}, fmt.Errorf("the bake script failed: %w (see %s)", err, filepath.Join(p.Dir, "bake.log"))
	}
	cp, err := p.checkpoint(ctx, name, fmt.Sprintf("claudeflow bake of %s at %.12s", p.Repo, commit))
	if err != nil {
		return Image{}, err
	}
	_, _ = p.fly(ctx, nil, "keep-awake", name, "--release")
	img := Image{Sprite: name, Checkpoint: cp, Key: p.bakeKey(), Base: base.Ref(), Commit: commit,
		At: time.Now().UTC(), Took: time.Since(started)}
	if err := p.saveImage("bake", img); err != nil {
		return Image{}, err
	}
	keep = true
	p.logf("actions: baked %.12s into %s in %s", commit, img.Ref(), img.Took.Truncate(time.Second))
	if previous.Sprite != "" && previous.Sprite != name {
		if err := p.destroy(ctx, previous.Sprite); err == nil {
			p.logf("actions: removed the previous bake %s", previous.Sprite)
		}
	}
	return img, nil
}

// tidyImages destroys base and bake sprites of this repository that no record
// names: left by a build that was interrupted.
func (p *Pool) tidyImages(ctx context.Context) {
	unlock, err := p.lock()
	if err != nil {
		return
	}
	defer unlock()
	keep := map[string]bool{}
	for _, kind := range []string{"base", "bake"} {
		if i, ok := p.loadImage(kind); ok {
			keep[i.Sprite] = true
		}
	}
	for _, kind := range []string{"-base-", "-bake-"} {
		names, err := p.sprites(ctx, p.prefix()+kind)
		if err != nil {
			return
		}
		for _, n := range names {
			if !keep[n] && p.destroy(ctx, n) == nil {
				p.logf("actions: removed %s, which no record names", n)
			}
		}
	}
}

func (p *Pool) writeLog(name, body string) {
	_ = os.MkdirAll(p.Dir, 0o755)
	_ = os.WriteFile(filepath.Join(p.Dir, name), []byte(body), 0o644)
}
