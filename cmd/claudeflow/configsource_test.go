package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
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

// configFor is a valid configuration whose user names which copy it is.
func configFor(user string) string {
	return "repo: o/n\nuser: " + user + "\nbranches:\n  base: main\ncompose:\n  file: compose.yaml\n"
}

// checkout makes an origin whose main carries configFor("committed"), and a
// clone of it, returning the clone and a function that commits a new
// configuration to main and fetches it into the clone.
func checkout(t *testing.T) (string, func(content string)) {
	t.Helper()
	dir := t.TempDir()
	origin := filepath.Join(dir, "origin.git")
	seed := filepath.Join(dir, "seed")
	root := filepath.Join(dir, "root")
	runGit(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	runGit(t, dir, "clone", "--quiet", origin, seed)
	commit := func(content string) {
		if err := os.WriteFile(filepath.Join(seed, "claudeflow.yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, seed, "add", ".")
		runGit(t, seed, "commit", "--quiet", "-m", "config")
		runGit(t, seed, "push", "--quiet", "origin", "HEAD:main")
	}
	commit(configFor("committed"))
	runGit(t, dir, "clone", "--quiet", origin, root)
	return root, func(content string) {
		commit(content)
		runGit(t, root, "fetch", "--quiet")
	}
}

func writeWorking(t *testing.T, root, content string) string {
	t.Helper()
	file := filepath.Join(root, "claudeflow.yaml")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// The checkout's file may be on a feature branch, edited, or one this
// version refuses: the committed copy is what is used.
func TestTheCommittedConfigIsUsedWhateverTheCheckoutHolds(t *testing.T) {
	root, _ := checkout(t)
	runGit(t, root, "checkout", "--quiet", "-b", "feature")
	file := writeWorking(t, root, configFor("working")+"sandbox:\n  mounts: [\"/a:/b\"]\n")

	cfg, src, err := loadCommitted(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.User != "committed" {
		t.Errorf("user = %q, want the committed copy's", cfg.User)
	}
	if src.Ref != "origin/main" || src.Rel != "claudeflow.yaml" || src.Note != "" {
		t.Errorf("source = %+v", src)
	}
	if got := src.String(); got != "claudeflow.yaml as committed on origin/main" {
		t.Errorf("String() = %q", got)
	}
	if cfg.Paths.Root != root {
		t.Errorf("paths.root = %q, want the checkout %q", cfg.Paths.Root, root)
	}
}

func TestAnUnusableCommittedConfigFallsBackToTheCheckoutsWithANote(t *testing.T) {
	root, commit := checkout(t)
	commit("repo: o/n\nnot-a-key: 1\n")
	file := writeWorking(t, root, configFor("working"))

	cfg, src, err := loadCommitted(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.User != "working" || src.Ref != "" || !strings.Contains(src.Note, "unusable") {
		t.Errorf("user %q, source %+v; want the checkout's copy and a note", cfg.User, src)
	}
}

func TestAConfigNotYetCommittedIsReadFromTheCheckout(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet", "--initial-branch=main")
	file := writeWorking(t, dir, configFor("working"))

	cfg, src, err := loadCommitted(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.User != "working" || src.Ref != "" || src.Note != "" {
		t.Errorf("user %q, source %+v", cfg.User, src)
	}
}

func TestAGivenFileIsReadAsItIs(t *testing.T) {
	root, _ := checkout(t)
	file := writeWorking(t, root, configFor("working"))
	cfg, src, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.User != "working" || src.Ref != "" {
		t.Errorf("-c read %q from %+v; want the named file", cfg.User, src)
	}
}

func TestChangedSeesALandedConfig(t *testing.T) {
	root, commit := checkout(t)
	file := writeWorking(t, root, configFor("working"))
	_, src, err := loadCommitted(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if raw, _, err := src.changed(ctx); err != nil || raw != nil {
		t.Fatalf("unchanged: raw %q, err %v", raw, err)
	}

	commit(configFor("landed"))
	raw, parseErr, err := src.changed(ctx)
	if err != nil || parseErr != nil || !strings.Contains(string(raw), "landed") {
		t.Errorf("after a valid change: raw %q, parse error %v, err %v", raw, parseErr, err)
	}

	commit("repo: o/n\nnot-a-key: 1\n")
	if raw, parseErr, err := src.changed(ctx); err != nil || raw == nil || parseErr == nil {
		t.Errorf("after an invalid change: raw %q, parse error %v, err %v; want it reported unusable", raw, parseErr, err)
	}
}
