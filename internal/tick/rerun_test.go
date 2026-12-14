package tick

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/forge"
	"github.com/Common-Pattern/claudeflow/internal/state"
)

// noStack points Compose at nothing, so a path that starts an agent gets as far
// as logging that it is starting one and then fails to bring the stack up.
func noStack(t *testing.T, e *Engine) *logged {
	t.Helper()
	e.Cfg.Compose.Bin = []string{filepath.Join(t.TempDir(), "no-such-compose")}
	l := &logged{}
	e.Log = l.add
	return l
}

type logged struct {
	mu    sync.Mutex
	lines []string
}

func (l *logged) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logged) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.lines, func(s string) bool { return strings.Contains(s, sub) })
}

func soleRunOf(t *testing.T, e Engine) state.Run {
	t.Helper()
	runs, err := e.Store.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v, %v; want one", runs, err)
	}
	return runs[0]
}

// A red check is re-run once at its commit before any agent is sent, and the
// re-run costs no attempt.
func TestRedChecksAreRerunBeforeAnAgent(t *testing.T) {
	e, f := newEngine(t)
	log := noStack(t, &e)
	clock := time.Now()
	e.Now = func() time.Time { return clock }
	f.AddIssue(7, clock, e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.HeadSHA[200] = "abc"
	f.ChecksBy[200] = red()
	awaiting(t, e, 7, 200, 0)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !slices.Equal(f.Reran, []string{"abc"}) {
		t.Fatalf("reran %v, want the failed jobs at abc", f.Reran)
	}
	r := soleRunOf(t, e)
	if r.Attempts != 0 || r.Reruns != 1 || r.RerunSHA != "abc" {
		t.Errorf("attempts %d, reruns %d at %q; want 0, 1 at abc", r.Attempts, r.Reruns, r.RerunSHA)
	}
	if log.has("starting fix attempt") {
		t.Error("reached for an agent on the first red")
	}

	// The same red, before the re-run has had time to show: nothing moves.
	clock = clock.Add(time.Minute)
	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if len(f.Reran) != 1 || log.has("starting fix attempt") {
		t.Errorf("acted on the red from before the re-run: reran %v", f.Reran)
	}

	// Red again once the re-run has had its time: now it is an agent's.
	clock = clock.Add(rerunGrace)
	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if len(f.Reran) != 1 {
		t.Errorf("reran %v, want only the one re-run at abc", f.Reran)
	}
	if !log.has("starting fix attempt") {
		t.Error("a failure that survived its re-run was not sent to an agent")
	}
}

// A new head commit earns its own re-run.
func TestANewHeadGetsItsOwnRerun(t *testing.T) {
	e, f := newEngine(t)
	noStack(t, &e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.HeadSHA[200] = "def"
	f.ChecksBy[200] = red()
	if err := e.Store.SaveRun(state.Run{
		Kind: state.KindBuild, Ref: 7, PR: 200, Phase: state.PhaseAwaitingCI, Attempts: 1,
		RerunSHA: "abc", Reruns: 1, RerunAt: time.Now().Add(-time.Hour), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !slices.Equal(f.Reran, []string{"def"}) {
		t.Errorf("reran %v, want def", f.Reran)
	}
}

// Cancelled checks are a runner going away, never the code: they are re-run up
// to three times before an agent hears of them.
func TestCancelledChecksAreRerunUpToThreeTimes(t *testing.T) {
	e, f := newEngine(t)
	log := noStack(t, &e)
	clock := time.Now()
	e.Now = func() time.Time { return clock }
	f.AddIssue(7, clock, e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.HeadSHA[200] = "abc"
	f.ChecksBy[200] = []forge.Check{{Name: "Unit Tests", Done: true, Cancelled: true}}
	awaiting(t, e, 7, 200, 0)

	for range 4 {
		if err := e.advanceAwaitingCI(t.Context()); err != nil {
			t.Fatalf("advance: %v", err)
		}
		clock = clock.Add(rerunGrace)
	}
	if len(f.Reran) != 3 {
		t.Errorf("reran %d times, want 3", len(f.Reran))
	}
	if !log.has("starting fix attempt") {
		t.Error("never handed over after the third re-run")
	}
}

// A failure with nothing to re-run, such as a check from outside Actions, goes
// straight to an agent.
func TestNothingToRerunGoesToAnAgent(t *testing.T) {
	e, f := newEngine(t)
	log := noStack(t, &e)
	f.NothingToRerun = true
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.HeadSHA[200] = "abc"
	f.ChecksBy[200] = red()
	awaiting(t, e, 7, 200, 0)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !log.has("starting fix attempt") {
		t.Error("waited on a re-run that never started")
	}
}

// GitHub runs no pull_request workflow on a pull request that conflicts with
// its base. One opened conflicting must be sent to be resolved, not left
// waiting for checks that never come.
func TestAConflictingPRWithNoChecksIsResolved(t *testing.T) {
	e, f := newEngine(t)
	log := noStack(t, &e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.Conflicting[200] = true
	awaiting(t, e, 7, 200, 0)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !log.has("starting resolve attempt") {
		t.Errorf("did not reach for a resolve run; log: %v", log.lines)
	}
}

// Fixes and resolves have separate budgets: a pull request that used every fix
// attempt still gets its tries at a conflict.
func TestFixAttemptsDoNotSpendTheResolveBudget(t *testing.T) {
	e, f := newEngine(t)
	log := noStack(t, &e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.Conflicting[200] = true
	awaiting(t, e, 7, 200, e.Cfg.Limits.FixAttempts)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	labels, _ := f.Labels(t.Context(), 7)
	if slices.Contains(labels, e.Cfg.Labels.Blocked) {
		t.Errorf("labels = %v; spent fix attempts blocked a conflict", labels)
	}
	if !log.has("starting resolve attempt") {
		t.Error("did not reach for a resolve run")
	}
}

// When one pull request lands, every other one waiting on its checks is
// brought up to date at once, rather than each finding out at its own landing.
func TestLandingUpdatesTheOthersThatFellBehind(t *testing.T) {
	e, f := newEngine(t)
	log := noStack(t, &e)
	e.Cfg.Branches.Integration = "preview"
	for _, r := range []state.Run{
		{Kind: state.KindBuild, Ref: 8, PR: 201, Phase: state.PhaseAwaitingCI},
		{Kind: state.KindBuild, Ref: 9, PR: 202, Phase: state.PhaseAwaitingCI},
		{Kind: state.KindBuild, Ref: 10, PR: 203, Phase: state.PhaseAwaitingCI},
		{Kind: state.KindBuild, Ref: 11, PR: 204, Phase: state.PhaseRunning},
	} {
		if err := e.Store.SaveRun(r); err != nil {
			t.Fatal(err)
		}
	}
	f.HeadSHA[201], f.Behind["b201"] = "b201", 1
	f.HeadSHA[202] = "b202" // up to date
	f.HeadSHA[203], f.Behind["b203"] = "b203", 1
	f.Conflicting[203] = true
	f.HeadSHA[204], f.Behind["b204"] = "b204", 1 // an agent is on it

	e.updateBehind(t.Context(), 200)

	if !slices.Equal(f.Updated, []int{201}) {
		t.Errorf("updated %v, want only #201", f.Updated)
	}
	if !log.has("#203 conflicts with preview now that #200 landed") {
		t.Errorf("the conflict on #203 was not taken up; log: %v", log.lines)
	}
}
