package actions

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/Common-Pattern/claudeflow/internal/config"
)

// A runner is started for every job assigned to the scale set, within max,
// and a runner whose job is done does not count.
func TestToStart(t *testing.T) {
	live := func(phases ...string) map[string]*runner {
		m := map[string]*runner{}
		for i, ph := range phases {
			m[string(rune('a'+i))] = &runner{phase: ph}
		}
		return m
	}
	cases := []struct {
		name                   string
		live                   map[string]*runner
		inherited, wanted, max int
		want                   int
	}{
		{"nothing assigned", live(), 0, 0, 4, 0},
		{"three jobs, no runners", live(), 0, 3, 4, 3},
		{"capped at max", live(), 0, 9, 4, 4},
		{"runners already starting", live("starting", "waiting"), 0, 3, 4, 1},
		{"a done runner does not count", live("running", "done"), 0, 2, 4, 1},
		{"more runners than jobs", live("running", "running"), 0, 1, 4, -1},
		{"an earlier serve's busy runners count", live(), 2, 3, 4, 1},
	}
	for _, c := range cases {
		if got := toStart(c.live, c.inherited, c.wanted, c.max); got != c.want {
			t.Errorf("%s: toStart = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestSameLabels(t *testing.T) {
	have := []scaleset.Label{{Name: "self-hosted"}, {Name: "Linux"}, {Name: "X64"}}
	if !sameLabels(have, []string{"X64", "linux", "self-hosted"}) {
		t.Error("labels differing only in case and order are not the same")
	}
	if sameLabels(have, []string{"self-hosted", "Linux"}) {
		t.Error("a missing label is not noticed")
	}
}

func TestPrefixIsPerRepository(t *testing.T) {
	a := (&Pool{Repo: "Common-Pattern/membr"}).prefix()
	b := (&Pool{Repo: "sudhirj/membr"}).prefix()
	if a != "cf-common-pattern-membr" || b != "cf-sudhirj-membr" {
		t.Errorf("prefixes = %q, %q", a, b)
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestBakeDue(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, dir, "add", ".")
		gitRun(t, dir, "commit", "-qm", name)
		gitRun(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	}
	write("bake.sh", "echo")
	write("pnpm-lock.yaml", "a")
	head := func() string { return gitRun(t, dir, "rev-parse", "HEAD")[:40] }

	p := &Pool{Repo: "acme/w", Root: dir, Branch: "main", Dir: t.TempDir(),
		Cfg: config.Actions{Sprites: config.Sprites{Org: "o", CPUs: 1, RAM: 1},
			Bake: config.ActionsBake{Script: "bake.sh", Every: time.Hour, Watch: []string{"pnpm-lock.yaml"}}}}
	ctx := context.Background()
	if due, _ := p.BakeDue(ctx, time.Now()); due {
		t.Error("a bake is due before the base is built")
	}
	base := Image{Sprite: "cf-acme-w-base-00", Checkpoint: "v1", Key: p.baseKey()}
	if err := p.saveImage("base", base); err != nil {
		t.Fatal(err)
	}
	if due, why := p.BakeDue(ctx, time.Now()); !due {
		t.Error("no bake yet, and none due")
	} else {
		t.Log(why)
	}
	if src, _ := p.Source(); src.Sprite != base.Sprite {
		t.Errorf("source = %s before any bake, want the base", src.Ref())
	}
	bake := Image{Sprite: "cf-acme-w-bake-00", Checkpoint: "v1", Key: p.bakeKey(), Base: base.Ref(), Commit: head(), At: time.Now()}
	if err := p.saveImage("bake", bake); err != nil {
		t.Fatal(err)
	}
	if due, why := p.BakeDue(ctx, time.Now()); due {
		t.Errorf("a fresh bake is due: %s", why)
	}
	if src, _ := p.Source(); src.Sprite != bake.Sprite {
		t.Errorf("source = %s, want the bake", src.Ref())
	}
	write("README", "unwatched")
	if due, why := p.BakeDue(ctx, time.Now()); due {
		t.Errorf("an unwatched change made a bake due: %s", why)
	}
	write("pnpm-lock.yaml", "b")
	if due, _ := p.BakeDue(ctx, time.Now()); !due {
		t.Error("a watched change did not make a bake due")
	}
	if due, _ := p.BakeDue(ctx, time.Now().Add(2*time.Hour)); !due {
		t.Error("an old bake is not due")
	}
	// A rebuilt base makes the bake stale, and jobs fork the base meanwhile.
	base.Checkpoint = "v2"
	_ = p.saveImage("base", base)
	if src, _ := p.Source(); src.Sprite != base.Sprite {
		t.Errorf("source = %s after the base was rebuilt, want the base", src.Ref())
	}
}

func TestWaited(t *testing.T) {
	q := time.Date(2026, 12, 14, 5, 47, 42, 0, time.UTC)
	if got := waited(q, q.Add(4*time.Second+300*time.Millisecond)); got != ", queued 4s before" {
		t.Errorf("waited = %q", got)
	}
	for _, c := range [][2]time.Time{{{}, q}, {q, {}}, {q, q.Add(-time.Second)}} {
		if got := waited(c[0], c[1]); got != "" {
			t.Errorf("waited(%v, %v) = %q, want nothing", c[0], c[1], got)
		}
	}
}

func TestInheritedBusy(t *testing.T) {
	regs := []registration{
		{Name: "mine", Busy: true, Status: "online"},
		{Name: "old-busy", Busy: true, Status: "online"},
		{Name: "old-idle", Status: "online"},
		{Name: "old-gone", Busy: true, Status: "offline"},
	}
	if got := inheritedBusy(regs, map[string]bool{"mine": true}); got != 1 {
		t.Errorf("inheritedBusy = %d, want 1: only the earlier serve's busy, online runner", got)
	}
}
