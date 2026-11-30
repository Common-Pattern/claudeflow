package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitIn runs git in dir with a fixed identity, failing the test on error.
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

// originRepo makes a bare origin whose main branch ignores node_modules, and a
// working clone to push further commits from.
func originRepo(t *testing.T) (origin, work string) {
	t.Helper()
	dir := t.TempDir()
	origin = filepath.Join(dir, "origin.git")
	work = filepath.Join(dir, "work")
	gitIn(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	gitIn(t, dir, "clone", "--quiet", origin, work)
	if err := os.WriteFile(filepath.Join(work, ".gitignore"), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", ".")
	gitIn(t, work, "commit", "--quiet", "-m", "first")
	gitIn(t, work, "push", "--quiet", "origin", "HEAD:main")
	return origin, work
}

func commitAndPush(t *testing.T, work, branch, file string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", file)
	gitIn(t, work, "commit", "--quiet", "-m", file)
	gitIn(t, work, "push", "--quiet", "origin", "HEAD:"+branch)
	return gitIn(t, work, "rev-parse", "HEAD")
}

func checkoutSpec(origin, workdir, branch string) Spec {
	return Spec{Remote: origin, Workdir: workdir, Branch: branch, StartPoint: "main",
		AuthorName: "Run", AuthorEmail: "run@example.com"}
}

func TestCheckoutClonesWhenNothingIsBaked(t *testing.T) {
	origin, work := originRepo(t)
	tip := commitAndPush(t, work, "main", "second")
	workdir := filepath.Join(t.TempDir(), "checkout")

	var notes []string
	note := func(f string, _ ...any) { notes = append(notes, f) }
	if err := checkout(context.Background(), checkoutSpec(origin, workdir, "claude/issue-1"), note); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, workdir, "rev-parse", "HEAD"); got != tip {
		t.Errorf("HEAD = %s, want main's tip %s", got, tip)
	}
	if got := gitIn(t, workdir, "branch", "--show-current"); got != "claude/issue-1" {
		t.Errorf("branch = %q", got)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "cloning") {
		t.Errorf("notes do not say it cloned: %q", notes)
	}
}

// A baked checkout is brought up to date rather than replaced: what was
// pushed since the bake arrives, and installed dependencies, which git
// ignores, are still there.
func TestCheckoutFetchesIntoABakedCheckout(t *testing.T) {
	origin, work := originRepo(t)
	workdir := filepath.Join(t.TempDir(), "checkout")
	// The bake: a clone of main, its dependencies installed, and a remote URL
	// a run will not use.
	gitIn(t, filepath.Dir(workdir), "clone", "--quiet", origin, workdir)
	gitIn(t, workdir, "remote", "set-url", "origin", "https://example.invalid/stale.git")
	installed := filepath.Join(workdir, "node_modules", "dep", "index.js")
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// After the bake: main moves on, and the run's branch is pushed.
	commitAndPush(t, work, "main", "after-bake")
	branchTip := commitAndPush(t, work, "claude/issue-2", "on-branch")

	var notes []string
	note := func(f string, _ ...any) { notes = append(notes, f) }
	if err := checkout(context.Background(), checkoutSpec(origin, workdir, "claude/issue-2"), note); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, workdir, "rev-parse", "HEAD"); got != branchTip {
		t.Errorf("HEAD = %s, want the pushed branch %s", got, branchTip)
	}
	if _, err := os.Stat(installed); err != nil {
		t.Errorf("installed dependency gone after checkout: %v", err)
	}
	if got := gitIn(t, workdir, "remote", "get-url", "origin"); got != origin {
		t.Errorf("origin = %q, want the spec's remote %q", got, origin)
	}
	if got := gitIn(t, workdir, "config", "user.email"); got != "run@example.com" {
		t.Errorf("user.email = %q", got)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "baked checkout") || strings.Contains(joined, "cloning") {
		t.Errorf("notes should say the baked checkout was fetched into, not cloned: %q", notes)
	}
}

// A new branch on a baked checkout is cut from main as it is now, not as it
// was when the image was baked.
func TestCheckoutCutsFromTheCurrentStartPoint(t *testing.T) {
	origin, work := originRepo(t)
	workdir := filepath.Join(t.TempDir(), "checkout")
	gitIn(t, filepath.Dir(workdir), "clone", "--quiet", origin, workdir)
	tip := commitAndPush(t, work, "main", "after-bake")

	if err := checkout(context.Background(), checkoutSpec(origin, workdir, "claude/issue-3"), func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, workdir, "rev-parse", "HEAD"); got != tip {
		t.Errorf("HEAD = %s, want main's current tip %s", got, tip)
	}
}
