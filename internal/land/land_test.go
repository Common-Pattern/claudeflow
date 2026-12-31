package land

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/forge"
	"github.com/Common-Pattern/claudeflow/internal/git"
)

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

// run executes git in dir with the operator's global config neutralised, so a
// developer's gpgsign or hooksPath cannot change what these tests measure.
func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// world builds an origin, a checkout on the integration branch, and a feature
// worktree branched from it.
type world struct {
	origin, checkout, worktree string
}

func newWorld(t *testing.T) world {
	t.Helper()
	needGit(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	run(t, root, "init", "--bare", "-b", "preview", origin)

	checkout := filepath.Join(root, "checkout")
	run(t, root, "clone", origin, checkout)
	// Landing merges through git.Repo, which inherits the process environment
	// rather than this helper's. A machine with no git identity — a CI runner,
	// a fresh container — then fails the merge with "Committer identity
	// unknown". Configure the repository the way a real checkout is.
	// Worktrees share this config, so setting it once covers them too.
	run(t, checkout, "config", "user.email", "t@example.com")
	run(t, checkout, "config", "user.name", "t")
	run(t, checkout, "commit", "--allow-empty", "-m", "base")
	run(t, checkout, "push", "-u", "origin", "preview")

	worktree := filepath.Join(root, "wt")
	run(t, checkout, "worktree", "add", "-b", "claude/issue-1", worktree, "preview")
	run(t, worktree, "commit", "--allow-empty", "-m", "work")
	run(t, worktree, "push", "-u", "origin", "claude/issue-1")

	return world{origin: origin, checkout: checkout, worktree: worktree}
}

func cfg() config.Config {
	c := config.Default()
	c.Repo, c.User = "acme/widgets", "alice"
	c.Branches = config.Branches{Base: "main", Integration: "preview", Prefix: "claude/"}
	return c
}

func greenChecks() []forge.Check {
	return []forge.Check{
		{Name: "Unit Tests", Done: true, Passed: true},
		{Name: "Lint", Done: true, Passed: true},
	}
}

func lander(w world, f *forge.Fake) Lander {
	return Lander{Cfg: cfg(), Client: f, Repo: git.New(w.checkout), Required: []string{"Unit Tests", "Lint"}}
}

func TestLandMergesAndSyncsTheCheckout(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.HeadSHA[7] = "abc"
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}

	res, err := lander(w, f).Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if len(f.Merged) != 1 || f.Merged[0] != 7 {
		t.Errorf("Merged = %v, want [7]", f.Merged)
	}
	if res.MergedSHA != "abc" {
		t.Errorf("Result.MergedSHA = %q, want the pull request's head", res.MergedSHA)
	}
}

// The merge happens on the server and touches nothing locally. Without the
// fast-forward the checkout keeps serving pre-merge code and every later check
// passes honestly against the wrong tree.
func TestLandFastForwardsTheLocalCheckout(t *testing.T) {
	w := newWorld(t)
	// Simulate the merge having landed on origin already.
	run(t, w.worktree, "push", "origin", "HEAD:preview")

	before := run(t, w.checkout, "rev-parse", "HEAD")
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}

	if _, err := lander(w, f).Land(t.Context(), 7); err != nil {
		t.Fatalf("Land: %v", err)
	}
	after := run(t, w.checkout, "rev-parse", "HEAD")
	if before == after {
		t.Error("checkout HEAD did not move; the local tree is still pre-merge")
	}
}

func TestLandRefusesWhenAChecksIsFailing(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = []forge.Check{
		{Name: "Unit Tests", Done: true, Passed: false},
		{Name: "Lint", Done: true, Passed: true},
	}
	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksNotGreen) {
		t.Fatalf("err = %v, want ErrChecksNotGreen", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged despite a failing check")
	}
}

func TestLandRefusesWhenAChecksIsStillRunning(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = []forge.Check{
		{Name: "Unit Tests", Done: false},
		{Name: "Lint", Done: true, Passed: true},
	}
	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksNotGreen) {
		t.Fatalf("err = %v, want ErrChecksNotGreen", err)
	}
	if !strings.Contains(err.Error(), "still running") {
		t.Errorf("err = %q, want it to name the pending check", err)
	}
}

// A required check that is absent is the same answer as one that failed. This
// is what stops a merge landing before CI was ever scheduled.
func TestLandRefusesWhenARequiredCheckIsAbsent(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = []forge.Check{{Name: "Vercel", Done: true, Passed: true}}

	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksNotGreen) {
		t.Fatalf("err = %v, want ErrChecksNotGreen", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged with the required checks absent — this is the pre-CI merge bug")
	}
}

func TestLandRefusesWhenThereAreNoChecksAtAll(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	l := lander(w, f)
	l.Required = nil // fall back to "nothing failed or pending"

	_, err := l.Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksNotGreen) {
		t.Errorf("err = %v, want ErrChecksNotGreen; no checks is not evidence of anything", err)
	}
}

// behind sets pull request 7 up as having fallen behind the integration
// branch: GitHub's compare reports base commits its head does not have.
func behind(f *forge.Fake) {
	f.HeadSHA[7] = "abc"
	f.Behind["abc"] = 2
}

func fastLander(w world, f *forge.Fake) Lander {
	l := lander(w, f)
	l.Poll, l.PollLimit = time.Millisecond, 50*time.Millisecond
	return l
}

func TestLandResyncsAndRewaitsWhenBehind(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	behind(f)
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}

	waited := 0
	l := fastLander(w, f)
	l.Wait = func(context.Context, int) ([]forge.Check, error) { waited++; return greenChecks(), nil }

	res, err := l.Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if !res.Resynced {
		t.Error("Result.Resynced = false, want true")
	}
	if !slices.Equal(f.Updated, []int{7}) {
		t.Errorf("Updated = %v, want [7]: the branch is brought up to date on GitHub", f.Updated)
	}
	if waited != 1 {
		t.Errorf("waited %d times, want 1 — CI must re-run against the moved base", waited)
	}
	if res.MergedSHA == "abc" {
		t.Error("merged the head from before the update")
	}
}

// The supervisor has no waiter: it already polls checks once a tick. A clean
// re-sync is handed back as ErrResynced, not reported as a failure, and
// nothing merges until the updated head has its own green.
func TestLandWithoutAWaiterReturnsErrResynced(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	behind(f)
	f.ChecksBy[7] = greenChecks()
	res, err := fastLander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrResynced) {
		t.Fatalf("err = %v, want ErrResynced", err)
	}
	if !res.Resynced {
		t.Error("Result.Resynced = false, want true")
	}
	if len(f.Merged) != 0 {
		t.Error("merged a re-synced head before its checks ran")
	}
}

func TestLandReportsChecksFailingAfterResync(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	behind(f)
	f.ChecksBy[7] = greenChecks()
	l := fastLander(w, f)
	l.Wait = func(context.Context, int) ([]forge.Check, error) {
		return []forge.Check{
			{Name: "Unit Tests", Done: true, Passed: false},
			{Name: "Lint", Done: true, Passed: true},
		}, nil
	}

	_, err := l.Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksAfterSync) {
		t.Fatalf("err = %v, want ErrChecksAfterSync", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged after CI failed on the resynced tree")
	}
}

func TestLandReportsAConflict(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	behind(f)
	f.Conflicting[7] = true
	f.ChecksBy[7] = greenChecks()
	l := fastLander(w, f)
	l.Wait = func(context.Context, int) ([]forge.Check, error) { return greenChecks(), nil }

	_, err := l.Land(t.Context(), 7)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged despite a conflict")
	}
}

// GitHub accepts an update before its merge commit exists. If the head has not
// moved by the time the wait runs out, the run waits on its next tick rather
// than reading the old head's checks as the new head's.
func TestLandDoesNotMergeWhileAnUpdateIsInFlight(t *testing.T) {
	w := newWorld(t)
	f := &stuckHead{Fake: forge.NewFake()}
	behind(f.Fake)
	f.ChecksBy[7] = greenChecks()
	l := fastLander(w, f.Fake)
	l.Client = f
	l.Wait = func(context.Context, int) ([]forge.Check, error) { return greenChecks(), nil }

	_, err := l.Land(t.Context(), 7)
	if !errors.Is(err, ErrResynced) {
		t.Fatalf("err = %v, want ErrResynced", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged the stale head while the update was still in flight")
	}
}

// stuckHead accepts an update but never moves the head.
type stuckHead struct{ *forge.Fake }

func (stuckHead) UpdateBranch(context.Context, int, string) error { return nil }

func TestLandOpensTheStandingPRWhenMissing(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	// No standing PR.

	res, err := lander(w, f).Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if !res.OpenedStanding {
		t.Error("OpenedStanding = false; the integration branch is left ungated")
	}
}

func TestLandLeavesAnExistingStandingPRAlone(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}

	res, err := lander(w, f).Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if res.OpenedStanding {
		t.Error("opened a second standing pull request")
	}
	if res.StandingPR != 238 {
		t.Errorf("StandingPR = %d, want 238", res.StandingPR)
	}
}

func TestLandSkipsStandingPRForSingleBranchProjects(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()

	l := lander(w, f)
	l.Cfg.Branches = config.Branches{Base: "preview", Integration: "preview"}

	res, err := l.Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if res.OpenedStanding {
		t.Error("opened a standing pull request for a single-branch project")
	}
}

func TestLandRunsTheInstallHookAfterFastForward(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}

	ran := 0
	l := lander(w, f)
	l.Cfg.Hooks.Install = "true"
	l.RunHook = func(context.Context, string) error { ran++; return nil }

	if _, err := l.Land(t.Context(), 7); err != nil {
		t.Fatalf("Land: %v", err)
	}
	if ran != 1 {
		t.Errorf("install hook ran %d times, want 1 — a new dependency is unlinked without it", ran)
	}
}

func TestLandReportsALocalDivergence(t *testing.T) {
	w := newWorld(t)
	// Both sides must move. A checkout that is merely *ahead* of origin still
	// fast-forwards (git reports "Already up to date" and exits 0); only a
	// genuine fork refuses.
	run(t, w.worktree, "push", "origin", "HEAD:preview")
	run(t, w.checkout, "commit", "--allow-empty", "-m", "local only")

	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}

	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrLocalDiverged) {
		t.Fatalf("err = %v, want ErrLocalDiverged", err)
	}
	// The merge itself did happen; only the local sync failed.
	if len(f.Merged) != 1 {
		t.Errorf("Merged = %v, want the merge to have gone through before the sync failed", f.Merged)
	}
}

// GitHub closes an issue only when a pull request merges into the default
// branch. The agent's pull request merges into the integration branch, so its
// `Closes #N` does nothing — without carrying it forward the work ships and the
// issue stays open.
func TestLandCarriesClosingRefsToTheStandingPR(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}
	f.Bodies[7] = "## Summary\n\nfixed the thing\n\nCloses #192"
	f.Bodies[238] = "preview → main"

	res, err := lander(w, f).Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if len(res.Closes) != 1 || res.Closes[0] != 192 {
		t.Errorf("Result.Closes = %v, want [192]", res.Closes)
	}
	if !strings.Contains(f.Bodies[238], "Fixes #192") {
		t.Errorf("standing body = %q, want it to close #192 on merge", f.Bodies[238])
	}
	if !strings.Contains(f.Bodies[238], "preview → main") {
		t.Error("the existing standing body was lost")
	}
}

func TestLandAccumulatesClosingRefsAcrossLandings(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.Standing = []int{238}
	f.Bodies[238] = "preview → main"

	for _, tc := range []struct {
		pr    int
		issue int
	}{{7, 192}, {8, 193}} {
		f.ChecksBy[tc.pr] = greenChecks()
		f.Bodies[tc.pr] = fmt.Sprintf("Closes #%d", tc.issue)
		if _, err := lander(w, f).Land(t.Context(), tc.pr); err != nil {
			t.Fatalf("Land #%d: %v", tc.pr, err)
		}
	}
	refs := forge.ClosingRefs(f.Bodies[238])
	if len(refs) != 2 || refs[0] != 192 || refs[1] != 193 {
		t.Errorf("standing refs = %v, want [192 193]", refs)
	}
}

func TestLandWithNoClosingRefLeavesTheStandingBodyAlone(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}
	f.Bodies[7] = "## Summary\n\nno issue reference here"
	f.Bodies[238] = "preview → main"

	if _, err := lander(w, f).Land(t.Context(), 7); err != nil {
		t.Fatalf("Land: %v", err)
	}
	if f.Bodies[238] != "preview → main" {
		t.Errorf("standing body = %q, want it untouched", f.Bodies[238])
	}
}

// A newly opened standing pull request must carry the references too.
func TestLandOpensStandingPRWithClosingRefs(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Bodies[7] = "Closes #192"

	res, err := lander(w, f).Land(t.Context(), 7)
	if err != nil {
		t.Fatalf("Land: %v", err)
	}
	if !res.OpenedStanding {
		t.Fatal("no standing pull request was opened")
	}
	if !strings.Contains(f.Bodies[res.StandingPR], "Fixes #192") {
		t.Errorf("new standing body = %q, want it to close #192", f.Bodies[res.StandingPR])
	}
}

// Carrying closing references needs only the forge. A checkout that cannot
// fast-forward must not also leave the issue with nothing that will close it.
func TestLandCarriesClosingRefsEvenWhenTheCheckoutDiverged(t *testing.T) {
	w := newWorld(t)
	run(t, w.worktree, "push", "origin", "HEAD:preview")
	run(t, w.checkout, "commit", "--allow-empty", "-m", "local only")

	f := forge.NewFake()
	f.ChecksBy[7] = greenChecks()
	f.Standing = []int{238}
	f.Bodies[7] = "Closes #192"

	res, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrLocalDiverged) {
		t.Fatalf("err = %v, want ErrLocalDiverged", err)
	}
	if !strings.Contains(f.Bodies[238], "Fixes #192") {
		t.Errorf("standing body = %q, want it to close #192 despite the failed sync", f.Bodies[238])
	}
	if res.StandingPR != 238 {
		t.Errorf("StandingPR = %d, want 238", res.StandingPR)
	}
}

func TestAfterMergeCarriesClosingRefsEvenWhenTheCheckoutDiverged(t *testing.T) {
	w := newWorld(t)
	run(t, w.worktree, "push", "origin", "HEAD:preview")
	run(t, w.checkout, "commit", "--allow-empty", "-m", "local only")

	f := forge.NewFake()
	f.Standing = []int{238}
	f.Bodies[7] = "Closes #192"

	res, err := lander(w, f).AfterMerge(t.Context(), 7)
	if !errors.Is(err, ErrLocalDiverged) {
		t.Fatalf("err = %v, want ErrLocalDiverged", err)
	}
	if !strings.Contains(f.Bodies[238], "Fixes #192") || res.StandingPR != 238 {
		t.Errorf("standing body = %q, StandingPR = %d; want #192 carried onto 238", f.Bodies[238], res.StandingPR)
	}
}

// With no standing pull request there is nothing to carry references onto, and
// a caller must be able to tell rather than claim one will close the issue.
func TestAfterMergeReportsNoStandingPRForSingleBranchProjects(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.Bodies[7] = "Closes #192"
	l := lander(w, f)
	l.Cfg.Branches.Base = "preview"
	l.Cfg.Branches.Integration = "preview"

	res, err := l.AfterMerge(t.Context(), 7)
	if err != nil {
		t.Fatalf("AfterMerge: %v", err)
	}
	if res.StandingPR != 0 {
		t.Errorf("StandingPR = %d, want 0", res.StandingPR)
	}
}

// The standing pull request on slotbooks lost its closing block to an edit
// between two landings, and the next landing built on the gap: #344's work was
// on the integration branch and nothing would ever have closed it.
func TestReconcileStandingRestoresDroppedClosingRefs(t *testing.T) {
	f := forge.NewFake()
	f.Standing = []int{361}
	f.Bodies[361] = "preview → main\n\n" + forge.ClosesMarker + "\nFixes #345\n"
	f.Commits[361] = []string{"c363", "work", "c366"}
	f.MergedPRs["preview"] = []forge.MergedPR{
		{Number: 366, Body: "Closes #345", MergeCommit: "c366"},
		{Number: 363, Body: "## Summary\n\nCloses #344", MergeCommit: "c363"},
		// Already on main: its issue was closed when main took it.
		{Number: 300, Body: "Closes #10", MergeCommit: "c300"},
	}

	if err := (Lander{Cfg: cfg(), Client: f}).ReconcileStanding(t.Context()); err != nil {
		t.Fatalf("ReconcileStanding: %v", err)
	}
	if got := forge.ClosingRefs(f.Bodies[361]); !slices.Equal(got, []int{344, 345}) {
		t.Errorf("standing refs = %v, want [344 345]", got)
	}
	if !strings.HasPrefix(f.Bodies[361], "preview → main") {
		t.Error("the rest of the standing body was lost")
	}
}

func TestReconcileStandingKeepsReferencesAddedByHand(t *testing.T) {
	f := forge.NewFake()
	f.Standing = []int{361}
	body := "preview → main\n\n" + forge.ClosesMarker + "\nFixes #344\nFixes #999\n"
	f.Bodies[361] = body
	f.Commits[361] = []string{"c363"}
	f.MergedPRs["preview"] = []forge.MergedPR{{Number: 363, Body: "Closes #344", MergeCommit: "c363"}}

	if err := (Lander{Cfg: cfg(), Client: f}).ReconcileStanding(t.Context()); err != nil {
		t.Fatalf("ReconcileStanding: %v", err)
	}
	if got := forge.ClosingRefs(f.Bodies[361]); !slices.Equal(got, []int{344, 999}) {
		t.Errorf("standing refs = %v, want [344 999]", got)
	}
}

func TestReconcileStandingListsWhatLanded(t *testing.T) {
	f := forge.NewFake()
	f.Standing = []int{361}
	// The browser saves a body with CRLF line endings.
	f.Bodies[361] = "preview → main\r\n\r\n" + forge.ClosesMarker + "\r\nFixes #344\r\n\r\na note"
	f.Commits[361] = []string{"c363", "c364"}
	f.MergedPRs["preview"] = []forge.MergedPR{
		{Number: 364, Title: "Tidy", MergeCommit: "c364"},
		{Number: 363, Title: "Typed cells", Body: "Closes #344", MergeCommit: "c363"},
		{Number: 300, Title: "Shipped", MergeCommit: "c300"},
	}
	want := "preview → main\n\n" + forge.LandedMarker + "\n## Landed\n\n- #363 Typed cells (#344)\n- #364 Tidy\n\n" +
		forge.ClosesMarker + "\nFixes #344\n\na note"

	// The second pass must find nothing to do.
	for range 2 {
		if err := (Lander{Cfg: cfg(), Client: f}).ReconcileStanding(t.Context()); err != nil {
			t.Fatalf("ReconcileStanding: %v", err)
		}
		if f.Bodies[361] != want {
			t.Errorf("standing body = %q, want %q", f.Bodies[361], want)
		}
	}
}

func TestReconcileStandingWithNothingToReconcile(t *testing.T) {
	t.Run("no standing pull request", func(t *testing.T) {
		f := forge.NewFake()
		if err := (Lander{Cfg: cfg(), Client: f}).ReconcileStanding(t.Context()); err != nil {
			t.Errorf("ReconcileStanding: %v", err)
		}
	})
	t.Run("single branch", func(t *testing.T) {
		f := forge.NewFake()
		f.Err = errors.New("the forge must not be asked")
		c := cfg()
		c.Branches.Integration = c.Branches.Base
		if err := (Lander{Cfg: c, Client: f}).ReconcileStanding(t.Context()); err != nil {
			t.Errorf("ReconcileStanding: %v", err)
		}
	})
}

// Right after GitHub merges the integration branch in, the new head has no
// checks yet. That is not settled, and nothing has failed: the caller must
// wait, not hand the pull request to the operator (slotbooks #646).
func TestLandWaitsWhenTheHeadHasNoChecksYet(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.HeadSHA[7] = "abc"

	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksPending) {
		t.Fatalf("err = %v, want ErrChecksPending", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged with no checks reported")
	}
}

// A required check GitHub has not scheduled yet, while others have finished,
// is the same race: CI's workflow often appears after Vercel's checks.
func TestLandWaitsForARequiredCheckNotYetReported(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.HeadSHA[7] = "abc"
	f.ChecksBy[7] = []forge.Check{{Name: "Vercel", Done: true, Passed: true}, {Name: "Lint", Done: true, Passed: true}}

	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksPending) || !strings.Contains(err.Error(), "Unit Tests") {
		t.Fatalf("err = %v, want ErrChecksPending naming Unit Tests", err)
	}
}

// A failed required check is red, not pending.
func TestLandReportsARedCheckAsNotPending(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.HeadSHA[7] = "abc"
	f.ChecksBy[7] = []forge.Check{{Name: "Unit Tests", Done: true}, {Name: "Lint", Done: true, Passed: true}}

	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksNotGreen) || errors.Is(err, ErrChecksPending) {
		t.Fatalf("err = %v, want ErrChecksNotGreen without ErrChecksPending", err)
	}
}

// gh reports the checks of the head as it is when asked. If the branch moved
// after the head was read, green checks belong to another commit.
func TestLandWaitsWhenTheHeadMovesUnderTheChecks(t *testing.T) {
	w := newWorld(t)
	f := forge.NewFake()
	f.HeadSeq[7] = []string{"abc"}
	f.HeadSHA[7] = "def"
	f.ChecksBy[7] = greenChecks()

	_, err := lander(w, f).Land(t.Context(), 7)
	if !errors.Is(err, ErrChecksPending) {
		t.Fatalf("err = %v, want ErrChecksPending", err)
	}
	if len(f.Merged) != 0 {
		t.Error("merged on checks read from a different head")
	}
}
