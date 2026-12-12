package actions

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/config"
)

func ids(jobs []Job) []int64 {
	var out []int64
	for _, j := range jobs {
		out = append(out, j.ID)
	}
	return out
}

func TestPlan(t *testing.T) {
	now := time.Now()
	q := []Job{{ID: 1}, {ID: 2}, {ID: 3}}
	cases := []struct {
		name string
		live []liveRunner
		busy map[string]bool
		room int
		want []int64
	}{
		{"one runner per job", nil, nil, 4, []int64{1, 2, 3}},
		{"capped by room", nil, nil, 2, []int64{1, 2}},
		{"an idle runner will take its own job", []liveRunner{{"a", 1, now}}, nil, 4, []int64{2, 3}},
		// The jobs API lags: job 1 is still listed after "a" took it.
		{"a busy runner's job is claimed for a while", []liveRunner{{"a", 1, now.Add(-time.Minute)}}, map[string]bool{"a": true}, 4, []int64{2, 3}},
		// Long after, a job still queued is another run of it: start one.
		{"then it is not", []liveRunner{{"a", 1, now.Add(-10 * time.Minute)}}, map[string]bool{"a": true}, 4, []int64{1, 2, 3}},
		// "a" was started for job 9, which another runner took: it takes one of these.
		{"a spare runner takes one", []liveRunner{{"a", 9, now}}, nil, 4, []int64{1, 2}},
		{"no room", nil, nil, 0, nil},
	}
	for _, c := range cases {
		got := ids(plan(q, c.live, c.busy, now, c.room))
		if len(got) != len(c.want) {
			t.Errorf("%s: plan = %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: plan = %v, want %v", c.name, got, c.want)
				break
			}
		}
	}
}

func TestServable(t *testing.T) {
	ours := []string{"self-hosted", "Linux", "X64"}
	for _, c := range []struct {
		want []string
		ok   bool
	}{
		{[]string{"self-hosted"}, true},
		{[]string{"self-hosted", "linux"}, true},
		{[]string{"ubuntu-latest"}, false},
		{[]string{"self-hosted", "gpu"}, false},
		{nil, false},
	} {
		if got := servable(c.want, ours); got != c.ok {
			t.Errorf("servable(%v) = %v, want %v", c.want, got, c.ok)
		}
	}
}

// Every sprite a repository's claudeflow makes is named for that repository,
// so two repositories with the same name under different owners never touch
// each other's.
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
