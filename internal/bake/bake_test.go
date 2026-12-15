package bake

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// hostCheckout makes an origin with a main branch carrying a lockfile, and a
// clone of it standing in for the host's checkout. It returns the checkout
// and a function that pushes a change to a file on main and fetches it into
// the checkout, as the supervisor's fetches do.
func hostCheckout(t *testing.T) (root string, push func(file string) string) {
	t.Helper()
	dir := t.TempDir()
	origin := filepath.Join(dir, "origin.git")
	work := filepath.Join(dir, "work")
	root = filepath.Join(dir, "root")
	gitIn(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	gitIn(t, dir, "clone", "--quiet", origin, work)
	push = func(file string) string {
		if err := os.WriteFile(filepath.Join(work, file), []byte(time.Now().String()), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, work, "add", file)
		gitIn(t, work, "commit", "--quiet", "-m", file)
		gitIn(t, work, "push", "--quiet", "origin", "HEAD:main")
		if _, err := os.Stat(root); err == nil {
			gitIn(t, root, "fetch", "--quiet", "origin")
		}
		return gitIn(t, work, "rev-parse", "HEAD")
	}
	push("pnpm-lock.yaml")
	gitIn(t, dir, "clone", "--quiet", origin, root)
	return root, push
}

func TestSourceIsTheBranchWithTheRunsRemoteAndNothingOfTheHost(t *testing.T) {
	root, push := hostCheckout(t)
	commit := push("README.md")
	b := Baker{Root: root, Branch: "main", Remote: "https://github.com/acme/app.git"}
	src := filepath.Join(t.TempDir(), "src")
	if err := b.source(context.Background(), src, commit); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, src, "rev-parse", "HEAD"); got != commit {
		t.Errorf("HEAD = %s, want %s", got, commit)
	}
	if got := gitIn(t, src, "branch", "--show-current"); got != "main" {
		t.Errorf("branch = %q, want main", got)
	}
	if got := gitIn(t, src, "remote", "get-url", "origin"); got != b.Remote {
		t.Errorf("origin = %q, want the run's remote %q", got, b.Remote)
	}
	if got := gitIn(t, src, "rev-parse", "origin/main"); got != commit {
		t.Errorf("origin/main = %s, want %s: a run fetches against it", got, commit)
	}
	// The image will not have the host's filesystem: no object may be
	// borrowed from it by path.
	if _, err := os.Stat(filepath.Join(src, ".git", "objects", "info", "alternates")); err == nil {
		t.Error("the source borrows objects from the host")
	}
	cfg, err := os.ReadFile(filepath.Join(src, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfg), root) || strings.Contains(string(cfg), "credential") {
		t.Errorf("the source's git config names the host checkout or a credential:\n%s", cfg)
	}
}

func TestContainerfileBakesAsRootAndRunsTheHookUnquoted(t *testing.T) {
	b := Baker{Repo: "acme/app", Workdir: "/home/podman/work/app", Install: `pnpm install --frozen-lockfile && echo "done"`}
	f := b.Containerfile("sha256:base", "abc123")
	for _, want := range []string{
		"FROM sha256:base\nUSER root\n",
		"COPY src/ /home/podman/work/app/\n",
		`"sh","-c","cd \"$CLAUDEFLOW_WORKTREE\" \u0026\u0026 pnpm install --frozen-lockfile \u0026\u0026 echo \"done\""`,
		`claudeflow.bake.commit="abc123"`,
		"CLAUDEFLOW_BAKE=1",
	} {
		if !strings.Contains(f, want) {
			t.Errorf("Containerfile lacks %q:\n%s", want, f)
		}
	}
	b.Install = ""
	if f := b.Containerfile("sha256:base", "abc"); strings.Contains(f, "RUN") {
		t.Errorf("with no hook there is nothing to run:\n%s", f)
	}
}

// The warm hook runs after the install hook, and its failure must not fail
// the build: a bake without a warm cache still saves a run its install.
func TestContainerfileWarmsAfterInstallAndToleratesFailure(t *testing.T) {
	b := Baker{Repo: "acme/app", Workdir: "/w", Install: "pnpm install", Warm: "pnpm turbo build # warm"}
	f := b.Containerfile("sha256:base", "abc")
	install, warm := strings.Index(f, "pnpm install"), strings.Index(f, "pnpm turbo build")
	if install < 0 || warm < install {
		t.Fatalf("warm does not follow install:\n%s", f)
	}
	for _, want := range []string{`\npnpm turbo build # warm\n) || echo`, "CLAUDEFLOW_BAKE=1"} {
		if !strings.Contains(f[warm-200:], want) {
			t.Errorf("warm step lacks %q:\n%s", want, f)
		}
	}
	b.Warm = ""
	if strings.Count(b.Containerfile("sha256:base", "abc"), "RUN") != 1 {
		t.Error("with no warm hook there is only the install step")
	}
}

// The script the warm step runs: a failing hook, or one ending in a comment,
// still leaves the step succeeding.
func TestWarmStepScriptSucceedsWhateverTheHookDoes(t *testing.T) {
	for _, hook := range []string{"true", "false", "exit 3", "true # a comment", "false # a comment"} {
		b := Baker{Workdir: t.TempDir(), Warm: hook}
		f := b.Containerfile("base", "abc")
		line := f[strings.LastIndex(f, "RUN ")+4:]
		line = line[:strings.Index(line, "\n")]
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatalf("warm step is not an exec-form RUN: %v\n%s", err, line)
		}
		cmd := exec.Command(args[0], args[1:]...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Errorf("warm %q failed the step: %v\n%s", hook, err, stderr.String())
		} else if failed, want := strings.Contains(stderr.String(), "warm hook failed"), hook[0] != 't'; failed != want {
			t.Errorf("warm %q: reported a failure on stderr = %v, want %v\n%s", hook, failed, want, stderr.String())
		}
	}
}

// The integration test builds real images on the host's podman, from the
// sandbox image:
//
//	CLAUDEFLOW_SANDBOX_IMAGE=localhost/claudeflow-sandbox go test ./internal/bake -run Integration -v
func TestIntegrationBakeIsUsedUntilAWatchedFileChanges(t *testing.T) {
	base := os.Getenv("CLAUDEFLOW_SANDBOX_IMAGE")
	if base == "" {
		t.Skip("CLAUDEFLOW_SANDBOX_IMAGE not set")
	}
	ctx := context.Background()
	root, push := hostCheckout(t)
	name := "localhost/claudeflow-bake-test-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	b := Baker{
		Base: base, Name: name, Repo: "acme/app", Remote: "https://example.invalid/app.git",
		Root: root, Branch: "main", Workdir: "/home/podman/work/app",
		Install: "mkdir -p node_modules && echo installed > node_modules/marker",
		Every:   time.Hour, Watch: []string{":(glob)**/pnpm-lock.yaml"},
		Dir: t.TempDir(), Log: t.Logf,
	}
	t.Cleanup(func() {
		r, _ := b.Last()
		for _, id := range append(r.Superseded, r.Image) {
			if id != "" {
				_ = exec.Command("podman", "rmi", "--force", id).Run()
			}
		}
	})

	if due, why := b.Due(ctx, time.Now()); !due {
		t.Fatal("a bake should be due before the first one")
	} else {
		t.Logf("due: %s", why)
	}
	if image, rec := b.Image(ctx); image != base || rec.Image != "" {
		t.Fatalf("before any bake, Image = %s, want the base", image)
	}
	first, err := b.Bake(ctx)
	if err != nil {
		t.Fatal(err)
	}
	image, rec := b.Image(ctx)
	if image != first.Image || rec.Commit != first.Commit {
		t.Fatalf("after a bake, Image = %s, want the bake %s", image, first.Image)
	}
	if due, why := b.Due(ctx, time.Now()); due {
		t.Fatalf("due straight after a bake: %s", why)
	}

	// The checkout and the installed dependency are in the image, owned by
	// root, which a run is, with the run's remote.
	out, err := exec.Command("podman", "run", "--rm", image, "sh", "-c",
		`cd /home/podman/work/app && cat node_modules/marker && stat -c %U . node_modules && git remote get-url origin && git rev-parse HEAD`).CombinedOutput()
	if err != nil {
		t.Fatalf("run the bake: %v\n%s", err, out)
	}
	for _, want := range []string{"installed", "root\nroot", "https://example.invalid/app.git", first.Commit} {
		if !strings.Contains(string(out), want) {
			t.Errorf("baked image lacks %q:\n%s", want, out)
		}
	}

	// A change to an unwatched file is left to the schedule; a change to a
	// watched one makes a bake due now.
	push("README.md")
	if due, why := b.Due(ctx, time.Now()); due {
		t.Errorf("an unwatched change made a bake due: %s", why)
	}
	push("pnpm-lock.yaml")
	due, why := b.Due(ctx, time.Now())
	if !due || !strings.Contains(why, "pnpm-lock.yaml") {
		t.Errorf("a lockfile change: due=%v (%s), want due because of pnpm-lock.yaml", due, why)
	}
	if due, _ := b.Due(ctx, time.Now().Add(2*time.Hour)); !due {
		t.Error("a bake older than Every should be due")
	}

	// A bake made with another install hook is neither used nor kept.
	changed := b
	changed.Install = "mkdir -p node_modules && echo other > node_modules/marker"
	if image, _ := changed.Image(ctx); image != base {
		t.Errorf("with a changed install hook, Image = %s, want the base", image)
	}
	if due, why := changed.Due(ctx, time.Now()); !due || !strings.Contains(why, "install hook") {
		t.Errorf("a changed install hook: due=%v (%s), want due", due, why)
	}

	// A second bake replaces the first, which no container uses, so it goes.
	second, err := b.Bake(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.Image == first.Image {
		t.Fatal("the second bake produced the same image")
	}
	if err := exec.Command("podman", "image", "exists", first.Image).Run(); err == nil {
		t.Errorf("the superseded bake %s was not removed", first.Image)
	}
	if len(second.Superseded) != 0 {
		t.Errorf("superseded kept: %v", second.Superseded)
	}

	// A bake this record does not know, made through another state
	// directory, goes at the next tidy; the current one stays.
	other := b
	other.Dir = t.TempDir()
	other.Name = name + "-other"
	orphan, err := other.Bake(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("podman", "rmi", "--force", orphan.Image).Run() })
	b.Tidy(ctx)
	if err := exec.Command("podman", "image", "exists", orphan.Image).Run(); err == nil {
		t.Error("tidy left a bake of this repository that no record knows")
	}
	if err := exec.Command("podman", "image", "exists", second.Image).Run(); err != nil {
		t.Error("tidy removed the current bake")
	}
}
