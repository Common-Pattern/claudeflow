// Package land merges a green pull request and leaves the machine in a state
// the operator can actually look at.
//
// This is a package rather than instructions in a skill because every step
// below has a failure mode that reads like success, and prose handed to an
// agent gets paraphrased. The merge happening on the server while the local
// checkout silently keeps serving pre-merge code is the one that cost the most.
package land

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/forge"
	"github.com/Common-Pattern/claudeflow/internal/git"
)

// Outcomes a caller must be able to tell apart. The skills instruct the agent
// to report these and stop rather than work around them.
var (
	// ErrConflict means the integration branch conflicts with the work.
	ErrConflict = errors.New("integration branch conflicts with this branch")
	// ErrResynced means the branch had fallen behind, GitHub merged the
	// integration branch into it cleanly, and no waiter was configured to see
	// the checks through. Nothing failed: the pushed head needs its own
	// green before it lands, and the caller waits for that its own way.
	ErrResynced = errors.New("branch resynced with the integration branch; checks must pass again")
	// ErrChecksAfterSync means CI failed once the branch was brought up to date.
	ErrChecksAfterSync = errors.New("checks failed after syncing with the integration branch")
	// ErrChecksNotGreen means a required check is missing or not passing.
	ErrChecksNotGreen = errors.New("a required check is not green")
	// ErrChecksPending means the checks have not settled on the head being
	// landed: none reported yet, some still running, a required one not yet
	// scheduled, or the head moved while they were read. Nothing has failed,
	// so the caller waits and asks again. Errors carrying it also carry
	// ErrChecksNotGreen.
	ErrChecksPending = errors.New("checks have not settled")
	// ErrMergeRefused means the forge refused the merge.
	ErrMergeRefused = errors.New("merge refused")
	// ErrLocalDiverged means the local checkout cannot fast-forward.
	ErrLocalDiverged = errors.New("local checkout has commits and cannot fast-forward")
)

// Waiter blocks until a pull request's checks settle, returning the final set.
type Waiter func(ctx context.Context, pr int) ([]forge.Check, error)

// HookFunc runs a project hook by name. Landing calls the install hook after a
// fast-forward.
type HookFunc func(ctx context.Context, command string) error

// Lander merges one pull request.
type Lander struct {
	Cfg    config.Config
	Client forge.Client
	Repo   *git.Repo
	// Wait blocks on CI after a branch is re-synced. Without it, Land pushes
	// the re-sync and returns ErrResynced for the caller to wait on its own.
	Wait Waiter
	// RunHook is optional; without it the install hook is skipped.
	RunHook HookFunc
	// Poll and PollLimit pace the wait for an update's merge commit to reach
	// the branch. Zero means every 2 seconds for up to 30.
	Poll, PollLimit time.Duration
	// Required names the checks that must be green. Empty means "whatever the
	// pull request reports, as long as none of it failed".
	Required []string
	// Log receives progress. Optional.
	Log func(format string, args ...any)
}

func (l Lander) logf(format string, args ...any) {
	if l.Log != nil {
		l.Log(format, args...)
	}
}

// Result describes what landing did.
type Result struct {
	PR             int
	MergedSHA      string
	Resynced       bool
	StandingPR     int
	OpenedStanding bool
	// Closes are the issues this landing will close, once the standing pull
	// request is merged into the base branch.
	Closes []int
}

// Land merges pr into the integration branch.
//
// Callers must serialise: two runs landing at once each pass CI against a base
// the other is about to move, and the local checkout ends up fast-forwarded to
// a tree neither of them tested. Lock in the caller, around this whole call.
//
// Everything before the merge happens on the forge, not in a checkout: a
// branch that has fallen behind is brought up to date by GitHub's own merge of
// the integration branch into it, so landing needs no worktree of the branch
// and nothing on this machine can disagree with what was pushed.
func (l Lander) Land(ctx context.Context, pr int) (Result, error) {
	res := Result{PR: pr}
	integration := l.Cfg.Branches.Integration

	headSHA, err := l.Client.PRHeadSHA(ctx, pr)
	if err != nil {
		return res, fmt.Errorf("read head: %w", err)
	}

	// CI proves the branch works against the base it was cut from. If the
	// integration branch has moved since, that proof is about a tree that no
	// longer exists.
	behind, err := l.Client.BehindBy(ctx, integration, headSHA)
	if err != nil {
		return res, fmt.Errorf("compare with %s: %w", integration, err)
	}
	if behind > 0 {
		l.logf("branch is %d commits behind %s; having GitHub merge it in", behind, integration)
		if err := l.Client.UpdateBranch(ctx, pr, headSHA); err != nil {
			if errors.Is(err, forge.ErrUpdateConflict) {
				return res, ErrConflict
			}
			// An update asked for on an earlier tick, or a push, can move the
			// head between reading it and asking. That is the branch moving
			// on, not a failure: its new head needs its own checks.
			if now, herr := l.Client.PRHeadSHA(ctx, pr); herr == nil && now != headSHA {
				res.Resynced = true
				return res, ErrResynced
			}
			return res, fmt.Errorf("update the branch from %s: %w", integration, err)
		}
		res.Resynced = true
		moved, err := l.awaitNewHead(ctx, pr, headSHA)
		if err != nil {
			return res, err
		}

		if l.Wait == nil || !moved {
			return res, ErrResynced
		}
		l.logf("updated; re-waiting on checks")
		checks, err := l.Wait(ctx, pr)
		if err != nil {
			return res, fmt.Errorf("wait for checks: %w", err)
		}
		if err := l.verdict(checks); errors.Is(err, ErrChecksPending) {
			return res, err
		} else if err != nil {
			return res, fmt.Errorf("%w: %v", ErrChecksAfterSync, forge.Failed(checks))
		}
		if headSHA, err = l.Client.PRHeadSHA(ctx, pr); err != nil {
			return res, fmt.Errorf("read head: %w", err)
		}
	}
	res.MergedSHA = headSHA

	checks, err := l.Client.Checks(ctx, pr)
	if err != nil {
		return res, fmt.Errorf("read checks: %w", err)
	}
	if err := l.verdict(checks); err != nil {
		return res, err
	}
	// gh reports the checks of whatever the head is when it is asked. If the
	// branch moved after headSHA was read — an update, a push — those were
	// another commit's checks, and the merge below, pinned to headSHA, would
	// be refused anyway.
	if now, err := l.Client.PRHeadSHA(ctx, pr); err != nil {
		return res, fmt.Errorf("read head: %w", err)
	} else if now != headSHA {
		return res, fmt.Errorf("%w: %w: the head moved from %s to %s", ErrChecksNotGreen, ErrChecksPending, short(headSHA), short(now))
	}

	// Read the closing references before merging, while the pull request is
	// still the thing being talked about.
	var closes []int
	if body, err := l.Client.PRBody(ctx, pr); err == nil {
		closes = forge.ClosingRefs(body)
	} else {
		l.logf("could not read the pull request body: %v", err)
	}

	l.logf("merging #%d at %s", pr, short(headSHA))
	if err := l.Client.Merge(ctx, pr, headSHA); err != nil {
		return res, fmt.Errorf("%w: %w", ErrMergeRefused, err)
	}
	res.Closes = closes
	l.settleAfterMerge(ctx, &res)

	// The merge happened on the server, so nothing about it touched this
	// machine. Without the next two steps the local checkout keeps serving
	// pre-merge code, and every check the operator runs afterwards passes
	// honestly against a tree missing the thing that just landed.
	if err := l.syncLocal(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// settleAfterMerge carries a merged pull request's closing references onto the
// standing pull request.
//
// It runs before the local sync, not after: it needs only the forge, and a
// checkout that cannot fast-forward must not also leave the issue with nothing
// that will ever close it. A failure here is logged rather than returned — the
// merge already happened, and must not read as a failed merge. StandingPR stays
// zero when nothing was settled, which is how a caller tells.
func (l Lander) settleAfterMerge(ctx context.Context, res *Result) {
	var err error
	res.StandingPR, res.OpenedStanding, err = l.ensureStanding(ctx, res.Closes)
	if err != nil {
		l.logf("merged, but could not settle the standing pull request: %v", err)
	}
}

// AfterMerge finishes a pull request someone else merged: the same local sync
// and closing-reference carry-over that Land does after its own merge.
//
// When a human merges, the merge happens in a browser. Without this the
// checkout keeps serving pre-merge code exactly as it would after a server-side
// merge claudeflow made itself, and an issue whose pull request merged into a
// separate integration branch never gets closed.
func (l Lander) AfterMerge(ctx context.Context, pr int) (Result, error) {
	res := Result{PR: pr}
	if body, err := l.Client.PRBody(ctx, pr); err == nil {
		res.Closes = forge.ClosingRefs(body)
	} else {
		l.logf("could not read the pull request body: %v", err)
	}
	l.settleAfterMerge(ctx, &res)
	if err := l.syncLocal(ctx); err != nil {
		return res, err
	}
	return res, nil
}

func (l Lander) syncLocal(ctx context.Context) error {
	if err := l.Repo.Fetch(ctx); err != nil {
		return fmt.Errorf("fetch in checkout: %w", err)
	}
	l.logf("fast-forwarding the checkout")
	if err := l.Repo.FastForward(ctx, "origin/"+l.Cfg.Branches.Integration); err != nil {
		if errors.Is(err, git.ErrNotFastForward) {
			return ErrLocalDiverged
		}
		return fmt.Errorf("fast-forward checkout: %w", err)
	}

	// A fast-forward that brings in a new dependency or workspace package is
	// not finished at the merge: nothing links it until the install hook runs,
	// and the next process to reload dies on a missing module.
	if l.RunHook != nil && l.Cfg.Hooks.Install != "" {
		l.logf("re-running the install hook")
		if err := l.RunHook(ctx, l.Cfg.Hooks.Install); err != nil {
			l.logf("install hook reported a problem: %v", err)
		}
	}
	return nil
}

// ensureStanding keeps the integration pull request open.
//
// Where CI runs on pull requests, a push to the integration branch is gated
// only because that standing pull request makes it a push to some pull
// request's head. If it lapses, the integration branch is silently ungated.
func (l Lander) ensureStanding(ctx context.Context, closes []int) (pr int, opened bool, err error) {
	if l.Cfg.Branches.SingleBranch() {
		// With no separate integration branch the work merged straight into
		// the base branch, so GitHub has already closed the issues itself.
		return 0, false, nil
	}
	pr, err = l.Client.StandingPR(ctx, l.Cfg.Branches.Base, l.Cfg.Branches.Integration)
	switch {
	case err == nil:
		// Carry the closing references forward. GitHub closes an issue only
		// when a pull request merges into the default branch, so the `Closes
		// #N` on the branch that just merged into the integration branch does
		// nothing at all — without this the work ships and the issue stays
		// open.
		if len(closes) > 0 {
			if err := l.updateStanding(ctx, pr, closes, nil); err != nil {
				l.logf("could not carry closing references onto #%d: %v", pr, err)
			}
		}
		return pr, false, nil
	case !errors.Is(err, forge.ErrNoStandingPR):
		return 0, false, err
	}

	title := fmt.Sprintf("%s → %s", l.Cfg.Branches.Integration, l.Cfg.Branches.Base)
	body := fmt.Sprintf("Opened by claudeflow on %s to keep %s gated by CI.",
		time.Now().UTC().Format(time.RFC3339), l.Cfg.Branches.Integration)
	body = forge.WithClosingRefs(body, closes)
	pr, err = l.Client.CreatePR(ctx, l.Cfg.Branches.Base, l.Cfg.Branches.Integration, title, body)
	if err != nil {
		// Identical branches is the ordinary case, not a fault: there is
		// nothing to open a pull request for until something lands.
		return 0, false, err
	}
	l.logf("opened the standing pull request #%d", pr)
	return pr, true, nil
}

// awaitNewHead waits for GitHub to put the merge commit an update asked for on
// the branch, and reports whether it arrived.
//
// The update API answers before the commit exists. Reading checks before the
// head moves would read the old head's green, and a merge pinned to the old
// head would land the very tree the update was for replacing.
func (l Lander) awaitNewHead(ctx context.Context, pr int, old string) (bool, error) {
	poll, limit := l.Poll, l.PollLimit
	if poll == 0 {
		poll = 2 * time.Second
	}
	if limit == 0 {
		limit = 30 * time.Second
	}
	deadline := time.Now().Add(limit)
	for {
		head, err := l.Client.PRHeadSHA(ctx, pr)
		if err != nil {
			return false, fmt.Errorf("read head after the update: %w", err)
		}
		if head != old {
			return true, nil
		}
		if time.Now().After(deadline) {
			l.logf("the update has not reached the branch yet")
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// verdict is nil when checks are green. Otherwise it is ErrChecksNotGreen,
// also carrying ErrChecksPending unless a check that counts has failed.
func (l Lander) verdict(checks []forge.Check) error {
	if l.green(checks) {
		return nil
	}
	failed := forge.Failed(checks)
	if len(l.Required) > 0 {
		failed = slices.DeleteFunc(failed, func(name string) bool { return !slices.Contains(l.Required, name) })
	}
	if len(failed) > 0 {
		return fmt.Errorf("%w: %v", ErrChecksNotGreen, failed)
	}
	var why string
	switch pending := forge.Pending(checks); {
	case len(checks) == 0:
		why = "no checks reported yet"
	case len(pending) > 0:
		why = fmt.Sprintf("still running: %v", pending)
	default:
		why = fmt.Sprintf("not reported yet: %v", l.missing(checks))
	}
	return fmt.Errorf("%w: %w: %s", ErrChecksNotGreen, ErrChecksPending, why)
}

// missing is the required checks that have not been reported at all.
func (l Lander) missing(checks []forge.Check) []string {
	var out []string
	for _, name := range l.Required {
		if !slices.ContainsFunc(checks, func(c forge.Check) bool { return c.Name == name }) {
			out = append(out, name)
		}
	}
	return out
}

func (l Lander) green(checks []forge.Check) bool {
	if len(l.Required) > 0 {
		return forge.AllPassed(checks, l.Required...)
	}
	if len(checks) == 0 {
		// No checks at all is not evidence of anything. Refusing here is what
		// stops a merge landing before CI was ever scheduled.
		return false
	}
	return len(forge.Failed(checks)) == 0 && len(forge.Pending(checks)) == 0
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// mergedLookback is how many of the integration branch's merged pull requests
// ReconcileStanding reads. Anything older has almost always shipped to the base
// branch already, and checking it costs a larger response on every tick.
const mergedLookback = 100

// ReconcileStanding rebuilds the standing pull request's landed list and
// closing block from what is actually on the integration branch: every pull request merged into
// it whose merge commit the standing pull request still carries, which is to
// say has not reached the base branch yet.
//
// Landing adds to the block too, but only ever on top of what the body already
// says. A body rewritten by hand, by a tool, or by an edit that raced a landing
// loses its references, and the next landing builds on the gap: work ships and
// its issues stay open, with nothing to show they were dropped. Deriving the
// block from the merged pull requests on every tick puts them back.
//
// The landed list is written only here, so a landing shows up in it on the next
// tick. It covers pull requests people merged as well as claudeflow's own.
//
// It only adds. A reference someone put there by hand is theirs to remove.
func (l Lander) ReconcileStanding(ctx context.Context) error {
	if l.Cfg.Branches.SingleBranch() {
		return nil
	}
	pr, err := l.Client.StandingPR(ctx, l.Cfg.Branches.Base, l.Cfg.Branches.Integration)
	if errors.Is(err, forge.ErrNoStandingPR) {
		return nil
	}
	if err != nil {
		return err
	}
	commits, err := l.Client.PRCommits(ctx, pr)
	if err != nil {
		return fmt.Errorf("read commits on #%d: %w", pr, err)
	}
	pending := make(map[string]struct{}, len(commits))
	for _, c := range commits {
		pending[c] = struct{}{}
	}
	merged, err := l.Client.MergedInto(ctx, l.Cfg.Branches.Integration, mergedLookback)
	if err != nil {
		return fmt.Errorf("list pull requests merged into %s: %w", l.Cfg.Branches.Integration, err)
	}
	var refs []int
	var landed []forge.MergedPR
	for _, m := range merged {
		if _, ok := pending[m.MergeCommit]; ok {
			landed = append(landed, m)
			refs = append(refs, forge.ClosingRefs(m.Body)...)
		}
	}
	if len(landed) == 0 {
		return nil
	}
	return l.updateStanding(ctx, pr, refs, landed)
}

// updateStanding merges refs into the standing pull request's closing block,
// and landed into its list of merged pull requests.
//
// Read-modify-write rather than append: several landings accumulate onto one
// pull request, and each must preserve what the others put there.
func (l Lander) updateStanding(ctx context.Context, pr int, refs []int, landed []forge.MergedPR) error {
	body, err := l.Client.PRBody(ctx, pr)
	if err != nil {
		return fmt.Errorf("read standing body: %w", err)
	}
	// A body edited in the browser comes back with CRLF line endings.
	body = strings.ReplaceAll(body, "\r\n", "\n")
	updated := forge.WithLanded(forge.WithClosingRefs(body, refs), landed)
	if updated == body {
		return nil
	}
	if err := l.Client.UpdatePRBody(ctx, pr, updated); err != nil {
		return fmt.Errorf("update standing body: %w", err)
	}
	if now := forge.ClosingRefs(updated); !slices.Equal(now, forge.ClosingRefs(body)) {
		l.logf("standing pull request #%d now closes %v on merge", pr, now)
	} else {
		l.logf("updated the landed list on standing pull request #%d", pr)
	}
	return nil
}
