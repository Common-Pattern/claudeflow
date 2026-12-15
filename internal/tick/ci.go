package tick

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/forge"
	"github.com/Common-Pattern/claudeflow/internal/land"
	"github.com/Common-Pattern/claudeflow/internal/runner"
	"github.com/Common-Pattern/claudeflow/internal/state"
	"github.com/Common-Pattern/claudeflow/skills"
)

// advanceAwaitingCI moves every run whose agent has gone and whose pull request
// is open.
//
// Waiting on checks used to be the agent's step 8: it sat in `gh pr checks
// --watch` for ten or twenty minutes, holding a slot and a model session to do
// nothing but poll. Here the same wait costs one API call per tick. It also
// removes the step an agent is most likely to get wrong — the one run that
// reached this point backgrounded the wait and ended its turn, leaving a
// finished pull request that nothing would ever merge.
//
// Green lands without an agent at all. Red is the only case that needs one, and
// it gets a fresh one with the failure already in hand.
func (e Engine) advanceAwaitingCI(ctx context.Context) error {
	runs, err := e.Store.Runs()
	if err != nil {
		return err
	}
	for _, r := range runs {
		if !r.InPhase(state.PhaseAwaitingCI) || r.PR == 0 {
			continue
		}
		if err := e.advanceOne(ctx, r); err != nil {
			e.logf("%s: %v", r.ID(), err)
		}
	}
	return nil
}

func (e Engine) advanceOne(ctx context.Context, r state.Run) error {
	if e.Cfg.HumanMerges() {
		// A human may merge or close before the checks finish; either ends
		// the run, and waiting on checks for it would wait forever.
		if settled, err := e.settleIfClosed(ctx, r); settled || err != nil {
			return err
		}
	}
	checks, err := e.Client.Checks(ctx, r.PR)
	if err != nil {
		return fmt.Errorf("read checks on #%d: %w", r.PR, err)
	}
	if len(checks) == 0 {
		// GitHub runs no pull_request workflow on a pull request that
		// conflicts with its base, so one opened conflicting would wait here
		// for checks that never come.
		if m, err := e.Client.MergeableState(ctx, r.PR); err == nil && m == forge.MergeableConflict {
			return e.handleConflict(ctx, r)
		}
		// No checks yet is not evidence of anything. In particular it is not
		// "green": a merge here would land before CI was ever scheduled.
		e.logf("%s: no checks reported on #%d yet", r.ID(), r.PR)
		return nil
	}
	if pending := forge.Pending(checks); len(pending) > 0 {
		e.logf("%s: #%d still running %d check(s)", r.ID(), r.PR, len(pending))
		return nil
	}

	if failed := forge.Failed(checks); len(failed) > 0 {
		return e.handleRedCI(ctx, r, checks)
	}
	if e.Cfg.HumanMerges() {
		return e.readyForReview(ctx, r)
	}
	return e.landRun(ctx, r)
}

// landRun merges a run's pull request now that its checks are green.
func (e Engine) landRun(ctx context.Context, r state.Run) error {
	e.logf("%s: #%d is green; landing", r.ID(), r.PR)

	unlock, err := e.lockLanding()
	if err != nil {
		return err
	}
	defer unlock()

	l := land.Lander{
		Cfg: e.Cfg, Client: e.Client, Repo: e.Repo, Log: e.Log,
		Required: e.Cfg.RequiredChecks,
	}
	res, err := l.Land(ctx, r.PR)
	switch {
	case errors.Is(err, land.ErrResynced):
		// GitHub merged the integration branch in. The new head has no
		// checks yet, and this run goes on waiting for them like any other.
		e.logf("%s: #%d was behind %s; GitHub merged it in, waiting on checks again", r.ID(), r.PR, e.Cfg.Branches.Integration)
		return nil
	case errors.Is(err, land.ErrConflict):
		return e.handleConflict(ctx, r)
	case errors.Is(err, land.ErrChecksPending):
		// The checks this tick saw green were on an earlier head: the branch
		// moved since, most often because another landing had GitHub merge
		// the integration branch in. The new head's checks decide, and the
		// next tick reads them like any other run's.
		e.logf("%s: #%d is not ready to land after all: %v", r.ID(), r.PR, err)
		return nil
	case err != nil:
		e.logf("%s: could not land #%d: %v", r.ID(), r.PR, err)
		return e.finishRun(ctx, r, e.Cfg.Labels.Blocked, fmt.Sprintf(
			"Checks passed on #%d but landing did not complete:\n\n```\n%v\n```\n\nThe pull request is still open.", r.PR, err))
	}

	e.deleteMergedBranch(ctx, r)
	body := fmt.Sprintf("Landed #%d on `%s` as `%s`.", res.PR, e.Cfg.Branches.Integration, short(res.MergedSHA))
	if len(res.Closes) > 0 && res.StandingPR != 0 {
		body += fmt.Sprintf("\n\nThe standing pull request will close this issue when it merges into `%s`.", e.Cfg.Branches.Base)
	}
	if err := e.finishRun(ctx, r, e.Cfg.Labels.Landed, body); err != nil {
		return err
	}
	e.updateBehind(ctx, r.PR)
	return nil
}

// updateBehind brings every other pull request waiting on its checks up to
// date with the integration branch, the moment that branch moves.
//
// Landing still refuses a branch that is behind, because green against an old
// base proves nothing about the new one. Waiting until then to catch up cost
// a full CI cycle per landing, after the first one had finished; with several
// pull requests in flight they queued up behind each other, each re-running
// its checks in turn. Updating now restarts their checks against the base they
// will actually merge into, all at once, and a conflict is found while the
// pull request would otherwise sit idle rather than after a CI run spent on a
// branch that could never merge.
//
// The update is GitHub's own merge of the integration branch into the pull
// request, pinned to the head it was asked about, so a branch an agent has
// just pushed to is left for the next landing to look at.
func (e Engine) updateBehind(ctx context.Context, landed int) {
	integration := e.Cfg.Branches.Integration
	for _, r := range mustRuns(e) {
		if !r.InPhase(state.PhaseAwaitingCI) || r.PR == 0 || r.PR == landed {
			continue
		}
		sha, err := e.Client.PRHeadSHA(ctx, r.PR)
		if err != nil || sha == "" {
			continue
		}
		behind, err := e.Client.BehindBy(ctx, integration, sha)
		if err != nil || behind == 0 {
			continue
		}
		err = e.Client.UpdateBranch(ctx, r.PR, sha)
		switch {
		case errors.Is(err, forge.ErrUpdateConflict):
			e.logf("%s: #%d conflicts with %s now that #%d landed", r.ID(), r.PR, integration, landed)
			if err := e.handleConflict(ctx, r); err != nil {
				e.logf("%s: %v", r.ID(), err)
			}
		case err != nil:
			e.logf("%s: could not bring #%d up to date with %s: %v", r.ID(), r.PR, integration, err)
		default:
			e.logf("%s: #%d was %d behind %s; GitHub is merging it in", r.ID(), r.PR, behind, integration)
		}
	}
}

// deleteMergedBranch removes a landed run's branch from the forge, so that
// every pull request claudeflow merges does not leave a branch behind.
//
// The merge itself is done without it (see forge.GH.Merge), and a failure here
// is only logged: the work has landed either way. Only a branch under the run
// prefix is ever touched, never the base or the integration branch. A later
// run for the same issue cuts the branch afresh from the integration branch,
// which is where the landed work now is.
func (e Engine) deleteMergedBranch(ctx context.Context, r state.Run) {
	b := e.Cfg.Branches
	if r.Branch == "" || !strings.HasPrefix(r.Branch, b.Prefix) || b.Prefix == "" ||
		r.Branch == b.Base || r.Branch == b.Integration {
		return
	}
	if err := e.Client.DeleteBranch(ctx, r.Branch); err != nil {
		e.logf("%s: merged, but could not delete the branch %s: %v", r.ID(), r.Branch, err)
		return
	}
	e.logf("%s: deleted the merged branch %s", r.ID(), r.Branch)
}

// handleConflict sends an agent to merge the integration branch into a green
// pull request that no longer merges cleanly. A conflict is the ordinary cost
// of two runs working at once, not a fault for the operator to resolve, so it
// is handled the way red checks are: an agent with the problem in hand, under
// the same attempt cap.
func (e Engine) handleConflict(ctx context.Context, r state.Run) error {
	integration := e.Cfg.Branches.Integration
	if r.Resolves >= e.Cfg.Limits.FixAttempts {
		e.logf("%s: #%d still conflicts with %s after %d attempt(s); giving up", r.ID(), r.PR, integration, r.Resolves)
		return e.finishRun(ctx, r, e.Cfg.Labels.Blocked, fmt.Sprintf(
			"#%d still conflicts with `%s` after %d attempt(s) to resolve it.\n\nThe pull request is open and the branch is intact; it needs a look.",
			r.PR, integration, r.Resolves))
	}
	if liveFixFor(mustRuns(e), r.PR) {
		return nil
	}
	slot, err := e.allocator().Free(ctx, claimedSlots(liveSlotRuns(mustRuns(e))))
	if err != nil {
		e.logf("%s: #%d conflicts with %s but no slot is free to resolve it", r.ID(), r.PR, integration)
		return nil
	}

	r.Resolves++
	r.Phase = state.PhaseRunning
	r.Slot = slot
	if err := e.Store.SaveRun(r); err != nil {
		return err
	}
	e.logf("%s: #%d conflicts with %s; starting resolve attempt %d", r.ID(), r.PR, integration, r.Resolves)

	prompt := fmt.Sprintf(
		"Pull request #%d conflicts with origin/%s. Merge it in and resolve the conflicts, following the run instructions in your system prompt exactly. This is attempt %d of %d.",
		r.PR, integration, r.Resolves, e.Cfg.Limits.FixAttempts)
	if err := e.resume(ctx, r, skills.Resolve, prompt, fmt.Sprintf("resolve-%d", r.PR), runner.Env{
		"CLAUDEFLOW_ATTEMPT": strconv.Itoa(r.Resolves),
	}); err != nil {
		r.Phase = state.PhaseAwaitingCI
		r.Slot = 0
		if serr := e.Store.SaveRun(r); serr != nil {
			return serr
		}
		return fmt.Errorf("start conflict resolution for #%d: %w", r.PR, err)
	}
	return nil
}

// rerunGrace is how long a re-run is given to show up in a pull request's
// checks before the same red is taken as the re-run's answer.
const rerunGrace = 3 * time.Minute

// handleRedCI sends one agent at the failing checks, up to the configured cap,
// once re-running them has not turned them green.
func (e Engine) handleRedCI(ctx context.Context, r state.Run, checks []forge.Check) error {
	if handled, err := e.rerunFirst(ctx, &r, checks); handled || err != nil {
		return err
	}
	names := strings.Join(forge.Failed(checks), ", ")

	if r.Attempts >= e.Cfg.Limits.FixAttempts {
		e.logf("%s: #%d still failing after %d attempt(s); giving up", r.ID(), r.PR, r.Attempts)
		return e.finishRun(ctx, r, e.Cfg.Labels.Blocked, fmt.Sprintf(
			"Checks on #%d are still failing after %d attempt(s): **%s**.\n\nThe pull request is open and the branch is intact; it needs a look.",
			r.PR, r.Attempts, names))
	}
	if liveFixFor(mustRuns(e), r.PR) {
		return nil
	}

	slot, err := e.allocator().Free(ctx, claimedSlots(liveSlotRuns(mustRuns(e))))
	if err != nil {
		e.logf("%s: #%d needs a fix run but no slot is free", r.ID(), r.PR)
		return nil
	}

	r.Attempts++
	r.Phase = state.PhaseRunning
	r.Slot = slot
	if err := e.Store.SaveRun(r); err != nil {
		return err
	}
	e.logf("%s: #%d failed %s; starting fix attempt %d", r.ID(), r.PR, names, r.Attempts)

	if err := e.startFix(ctx, r, names); err != nil {
		// Put it back to waiting so the next tick can try again rather than
		// losing the run entirely.
		r.Phase = state.PhaseAwaitingCI
		if serr := e.Store.SaveRun(r); serr != nil {
			return serr
		}
		return fmt.Errorf("start fix for #%d: %w", r.PR, err)
	}
	return nil
}

// rerunFirst re-runs a pull request's failed jobs instead of sending an agent,
// when that is the likelier cure, and reports whether it did or is waiting on
// one it did.
//
// Most red checks were not the diff. Of twenty fix runs on slotbooks in one
// stretch, seventeen found a flaky test or a lost runner, changed nothing, and
// re-ran the job themselves — each after booting a stack and spending a model
// session to find that out. So a failure gets one re-run per head commit
// before any agent, and checks that were cancelled rather than failed, which
// is a runner going away and never the code, get up to three. Neither counts
// as an attempt. A failure that survives its re-run goes to an agent, which is
// told it did.
func (e Engine) rerunFirst(ctx context.Context, r *state.Run, checks []forge.Check) (bool, error) {
	sha, err := e.Client.PRHeadSHA(ctx, r.PR)
	if err != nil || sha == "" {
		return false, nil
	}
	if sha != r.RerunSHA {
		r.RerunSHA, r.Reruns, r.RerunAt = sha, 0, time.Time{}
	}
	if r.Reruns > 0 && e.now().Sub(r.RerunAt) < rerunGrace {
		// Still the red from before the re-run: give it time to appear.
		return true, nil
	}
	failed := forge.Failed(checks)
	limit := 1
	if len(forge.Cancelled(checks)) == len(failed) {
		limit = 3
	}
	if r.Reruns >= limit {
		return false, nil
	}
	n, err := e.Client.RerunFailed(ctx, sha)
	if n == 0 {
		if err != nil {
			e.logf("%s: could not re-run the failed jobs on #%d: %v", r.ID(), r.PR, err)
		}
		return false, nil
	}
	r.Reruns++
	r.RerunAt = e.now()
	e.logf("%s: #%d failed %s at %s; re-ran its failed jobs (%d of %d), counting no attempt",
		r.ID(), r.PR, strings.Join(failed, ", "), short(sha), r.Reruns, limit)
	return true, e.Store.SaveRun(*r)
}

// finishRun resolves the issue and clears the run.
func (e Engine) finishRun(ctx context.Context, r state.Run, label, body string) error {
	if r.Kind != state.KindReview {
		if r.Log != "" {
			body += "\n\n- Transcript: " + e.transcript(r.Log)
		}
		if err := e.Client.Comment(ctx, r.Ref, body); err != nil {
			e.logf("%s: could not comment: %v", r.ID(), err)
		}
		// Clear every other outcome, not just the working label. An issue that
		// is both landed and blocked tells a reader nothing, and the stale one
		// outlives the run that set it.
		stale := []string{e.Cfg.Labels.Working}
		for _, other := range e.Cfg.Labels.Resolution() {
			if other != label {
				stale = append(stale, other)
			}
		}
		if err := e.Client.EditLabels(ctx, r.Ref, []string{label}, stale); err != nil {
			e.logf("%s: could not set %s: %v", r.ID(), label, err)
		}
	}
	return e.Store.DeleteRun(r.ID())
}

// awaitCI parks a finished agent's run on its pull request.
//
// The stack comes down — the slot is what is scarce, and nothing about waiting
// for checks needs it. The worktree stays, because landing merges the
// integration branch into the branch when it has fallen behind.
func (e Engine) awaitCI(ctx context.Context, r state.Run, pr int) error {
	e.logf("%s: opened #%d; claudeflow takes it from here", r.ID(), pr)
	if err := e.sandbox().Teardown(ctx, r); err != nil {
		e.logf("%s: teardown reported a problem: %v", r.ID(), err)
	}
	if e.Cfg.HumanMerges() && r.PR == 0 {
		// First sight of the pull request. Record where its conversation
		// stands, so that only what the operator says from here on asks for
		// a revision, and nothing said before it opened is lost to the
		// first-sight rule once it is being watched.
		if latest, err := e.Client.LatestCommentBy(ctx, forge.TargetPR, pr, e.Cfg.User); err == nil {
			_ = e.Store.MarkSeen(reviewKey(pr), latest)
		}
	}
	r.PR = pr
	r.Phase = state.PhaseAwaitingCI
	r.PID = 0
	r.Sandbox = ""
	// The slot is released with the stack. Keeping the number would reserve an
	// environment for a run that is only waiting on a web request.
	r.Slot = 0
	return e.Store.SaveRun(r)
}

func mustRuns(e Engine) []state.Run {
	runs, err := e.Store.Runs()
	if err != nil {
		return nil
	}
	return runs
}

func liveSlotRuns(runs []state.Run) []state.Run {
	var out []state.Run
	for _, r := range runs {
		if r.InPhase(state.PhaseRunning) && r.Kind.HoldsSlot() {
			out = append(out, r)
		}
	}
	return out
}

func liveFixFor(runs []state.Run, pr int) bool {
	for _, r := range runs {
		if r.PR == pr && r.InPhase(state.PhaseRunning) {
			return true
		}
	}
	return false
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// lockLanding serialises landing across runs.
//
// Two runs merging into the integration branch at once each pass checks
// against a base the other is about to move, and the checkout ends up
// fast-forwarded to a tree neither of them tested.
func (e Engine) lockLanding() (func(), error) {
	path := filepath.Join(e.Store.Dir(), "land.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open landing lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("take landing lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// failedLogBytes caps the log excerpt handed to a fix run. It is a head start,
// not the whole story: the agent can read the rest itself.
const failedLogBytes = 8000

// startFix brings the run's environment back up and sends an agent at the
// failing checks, with the failure already named.
func (e Engine) startFix(ctx context.Context, r state.Run, failing string) error {
	prompt := fmt.Sprintf(
		"The checks on pull request #%d are failing: %s. Fix them, following the run instructions in your system prompt exactly. This is attempt %d of %d.",
		r.PR, failing, r.Attempts, e.Cfg.Limits.FixAttempts)
	if r.Reruns > 0 {
		prompt += fmt.Sprintf(" claudeflow already re-ran the failed jobs at %s and they failed again, so a flake needs evidence before it is called one.", short(r.RerunSHA))
	}
	if r.RerunSHA != "" {
		if logs, err := e.Client.FailedLogs(ctx, r.RerunSHA, failedLogBytes); err == nil && strings.TrimSpace(logs) != "" {
			prompt += "\n\nThe end of the failed jobs' logs, as claudeflow fetched them:\n\n```\n" + logs + "\n```"
		}
	}
	return e.resume(ctx, r, skills.Fix, prompt, fmt.Sprintf("fix-%d", r.PR), runner.Env{
		"CLAUDEFLOW_FAILING_CHECKS": failing,
		"CLAUDEFLOW_ATTEMPT":        strconv.Itoa(r.Attempts),
	})
}

// resume brings a parked run's environment back up on r.Slot and sends a new
// agent into its existing branch.
func (e Engine) resume(ctx context.Context, r state.Run, name skills.Name, prompt, logName string, extra runner.Env) error {
	instructions, err := skills.Read(name, e.Cfg.Agent.SkillsDir)
	if err != nil {
		return err
	}

	args := []string{
		"-p", prompt,
		"--append-system-prompt", e.systemPrompt(r.Kind, instructions),
		"--permission-mode", "bypassPermissions",
		"--output-format", "stream-json",
		"--verbose",
	}
	if e.Cfg.Agent.Model != "" {
		args = append(args, "--model", e.Cfg.Agent.Model)
	}
	args = append(args, e.Cfg.Agent.ExtraArgs...)
	inboxEnv, inboxFlags := e.inboxArgs(r)
	args = append(args, inboxFlags...)
	// The parked run was settled when its last agent exited; anything still
	// there is stale, and the comments it held are past the seen marker and
	// will be left again for this agent.
	if err := e.Store.ClearInbox(r.ID()); err != nil {
		return err
	}

	logPath := filepath.Join(e.Store.LogDir(),
		fmt.Sprintf("%s-%s.log", logName, e.now().UTC().Format("20060102T150405")))

	r.Data = e.dataForRun(r.ID())
	env := e.runEnv(Start{Kind: r.Kind, Ref: r.Ref, Slot: r.Slot}, r)
	env["CLAUDEFLOW_PR"] = strconv.Itoa(r.PR)
	for k, v := range extra {
		env[k] = v
	}
	for k, v := range inboxEnv {
		env[k] = v
	}

	r.Log = logPath
	e.logPrompt(r.ID(), logPath, args)
	// A fix run is a new process, and the sandbox stamps r.Started afresh.
	// Keeping the first run's start time made every fix look like a recycled
	// pid, and the next tick reaped it and took its stack down while the agent
	// was still working.
	r, err = e.sandbox().Launch(ctx, Launch{
		Run:     r,
		Resume:  true,
		Command: e.Cfg.Agent.Command,
		Args:    args,
		Env:     env,
		Timeout: e.Cfg.Limits.BuildTimeout,
	})
	if err != nil {
		return err
	}
	if err := e.Store.SaveRun(r); err != nil {
		return err
	}
	e.logf("%s: %s run started (%s, slot %d, log %s)", r.ID(), name, where(r), r.Slot, logPath)
	e.announceStart(ctx, r.Ref, string(name), logPath)
	return nil
}
