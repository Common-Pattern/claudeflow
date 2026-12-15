package tick

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/forge"
	"github.com/Common-Pattern/claudeflow/internal/git"
	"github.com/Common-Pattern/claudeflow/internal/state"
)

// landingWorld is an engine over a real checkout of a bare origin, with a run
// parked on a green pull request whose branch is in its own worktree. The
// integration branch is "preview".
func landingWorld(t *testing.T, attempts int) (Engine, *git.Repo, string) {
	t.Helper()
	e := engineWithRepo(t) // also neutralises the operator's git config
	ctx := t.Context()

	origin := filepath.Join(t.TempDir(), "origin.git")
	must := func(r *git.Repo, args ...string) {
		t.Helper()
		if _, err := r.Run(ctx, args...); err != nil {
			t.Fatalf("git %s: %v", strings.Join(args, " "), err)
		}
	}
	must(git.New(filepath.Dir(origin)), "init", "-q", "--bare", "-b", "preview", origin)
	must(e.Repo, "branch", "-M", "preview")
	must(e.Repo, "remote", "add", "origin", origin)
	must(e.Repo, "push", "-q", "-u", "origin", "preview")

	e.Cfg.Branches.Integration = "preview"
	e.Cfg.Branches.Base = "main"
	e.Cfg.RequiredChecks = nil
	// No container engine in a test: the slot allocator reads every slot as
	// unavailable, which is the "no slot free" path and starts no agent.
	e.Cfg.Compose.Bin = []string{filepath.Join(t.TempDir(), "no-such-compose")}

	branch := "claude/build-7"
	wtPath := filepath.Join(e.Cfg.Paths.Worktrees, "build-7-slot1")
	if err := e.Repo.AddWorktree(ctx, wtPath, branch, "preview"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	wt := git.New(wtPath)
	write := func(r *git.Repo, dir, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "shared.txt"), []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		must(r, "add", "shared.txt")
		must(r, "commit", "-q", "-m", content)
	}
	write(wt, wtPath, "feature side")
	must(wt, "push", "-q", "-u", "origin", branch)

	if err := e.Store.SaveRun(state.Run{
		Kind: state.KindBuild, Ref: 7, PR: 200, Phase: state.PhaseAwaitingCI,
		Attempts: attempts, Resolves: attempts, Branch: branch, Worktree: wtPath, Started: time.Now(),
	}); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	return e, e.Repo, wtPath
}

func forgeOf(e Engine) *forge.Fake { return e.Client.(*forge.Fake) }

// moveIntegration has the integration branch move past pull request #200, as
// GitHub would report it: behind, and conflicting when conflict is true.
func moveIntegration(f *forge.Fake, conflict bool) {
	f.HeadSHA[200] = "feature"
	f.Behind["feature"] = 1
	f.Conflicting[200] = conflict
}

// A green pull request that conflicts with the integration branch is not a
// failure for the operator to pick up. #347 on slotbooks was labelled blocked
// with "integration branch conflicts with this branch"; the run now stays
// parked and an agent is sent to merge and resolve, as for red checks.
func TestConflictOnLandingDoesNotBlockTheIssue(t *testing.T) {
	e, _, _ := landingWorld(t, 0)
	f := forgeOf(e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.ChecksBy[200] = green()
	moveIntegration(f, true)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	labels, _ := f.Labels(t.Context(), 7)
	if slices.Contains(labels, e.Cfg.Labels.Blocked) {
		t.Errorf("labels = %v; a conflict blocked the issue instead of sending an agent", labels)
	}
	if len(f.Merged) != 0 {
		t.Errorf("merged %v despite the conflict", f.Merged)
	}
	runs, _ := e.Store.Runs()
	if len(runs) != 1 || runs[0].PR != 200 {
		t.Fatalf("runs = %v, want the run kept on #200 for a resolve run", runs)
	}
}

// After the attempt cap a conflict is handed to the operator, saying so.
func TestConflictOnLandingGivesUpAfterTheCap(t *testing.T) {
	e, _, _ := landingWorld(t, 3)
	e.Cfg.Limits.FixAttempts = 3
	f := forgeOf(e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.ChecksBy[200] = green()
	moveIntegration(f, true)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	labels, _ := f.Labels(t.Context(), 7)
	if !slices.Contains(labels, e.Cfg.Labels.Blocked) {
		t.Errorf("labels = %v, want blocked after the cap", labels)
	}
	if len(f.Comments[7]) == 0 || !strings.Contains(f.Comments[7][0], "still conflicts with `preview`") {
		t.Errorf("comments = %q, want one saying it still conflicts", f.Comments[7])
	}
	if runs, _ := e.Store.Runs(); len(runs) != 0 {
		t.Errorf("runs = %v, want the record cleared", runs)
	}
}

// A branch that is merely behind is brought up to date, and the run goes on
// waiting for the new head's checks. It used to push the merge and then fail
// the landing with "no CI waiter is configured".
func TestBehindBranchIsResyncedAndWaitsAgain(t *testing.T) {
	e, _, _ := landingWorld(t, 0)
	f := forgeOf(e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.ChecksBy[200] = green()
	moveIntegration(f, false)

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	labels, _ := f.Labels(t.Context(), 7)
	if slices.Contains(labels, e.Cfg.Labels.Blocked) {
		t.Errorf("labels = %v; a clean resync blocked the issue", labels)
	}
	if len(f.Merged) != 0 {
		t.Errorf("merged %v before the resynced head had checks", f.Merged)
	}
	runs, _ := e.Store.Runs()
	if len(runs) != 1 || !runs[0].InPhase(state.PhaseAwaitingCI) {
		t.Fatalf("runs = %v, want the run still waiting on checks", runs)
	}
	if !slices.Equal(f.Updated, []int{200}) {
		t.Errorf("updated %v, want #200 brought up to date on GitHub", f.Updated)
	}
}

// Every landed pull request used to leave its branch on the forge.
func TestLandingDeletesTheMergedBranch(t *testing.T) {
	e, _, _ := landingWorld(t, 0)
	f := forgeOf(e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.ChecksBy[200] = green()

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !slices.Equal(f.Merged, []int{200}) {
		t.Fatalf("merged %v, want #200", f.Merged)
	}
	if !slices.Equal(f.DeletedBranches, []string{"claude/build-7"}) {
		t.Errorf("deleted %v, want the run's branch", f.DeletedBranches)
	}
}

func TestOnlyARunBranchIsDeleted(t *testing.T) {
	e, f := newEngine(t)
	e.Cfg.Branches.Base, e.Cfg.Branches.Integration = "main", "preview"
	for _, b := range []string{"", "main", "preview", "feature/by-hand"} {
		e.deleteMergedBranch(t.Context(), state.Run{Kind: state.KindBuild, Ref: 7, Branch: b})
	}
	if len(f.DeletedBranches) != 0 {
		t.Errorf("deleted %v, want nothing outside the run prefix", f.DeletedBranches)
	}
}

// The tick saw #200 green, but by the time landing read it again the branch
// had moved — another landing had GitHub merge the integration branch in —
// and the new head had no checks yet. That is a run still waiting on CI, not
// one for the operator (slotbooks #646, labelled blocked over exactly this).
func TestLandingWaitsWhenTheHeadLosesItsChecks(t *testing.T) {
	e, _, _ := landingWorld(t, 0)
	f := forgeOf(e)
	f.AddIssue(7, time.Now(), e.Cfg.Labels.Queued, e.Cfg.Labels.Working)
	f.HeadSHA[200] = "merged-in"
	f.ChecksSeq[200] = [][]forge.Check{green()}

	if err := e.advanceAwaitingCI(t.Context()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged a head with no checks")
	}
	labels, _ := f.Labels(t.Context(), 7)
	if slices.Contains(labels, e.Cfg.Labels.Blocked) {
		t.Errorf("labels = %v, want no blocked label: the checks had not settled", labels)
	}
	runs, _ := e.Store.Runs()
	if len(runs) != 1 || !runs[0].InPhase(state.PhaseAwaitingCI) {
		t.Errorf("runs = %v, want the run still awaiting CI", runs)
	}
}
