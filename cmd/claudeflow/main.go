// Command claudeflow drives a coding agent from GitHub issue labels.
//
// It claims a labelled issue, creates a git worktree, brings up a
// project-defined environment, runs the agent in it, and lands the result on
// the integration branch. See the README for configuration.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/Common-Pattern/claudeflow/internal/actions"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/compose"
	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/doctor"
	"github.com/Common-Pattern/claudeflow/internal/forge"
	"github.com/Common-Pattern/claudeflow/internal/git"
	"github.com/Common-Pattern/claudeflow/internal/housekeep"
	"github.com/Common-Pattern/claudeflow/internal/inbox"
	"github.com/Common-Pattern/claudeflow/internal/land"
	"github.com/Common-Pattern/claudeflow/internal/runner"
	"github.com/Common-Pattern/claudeflow/internal/sandbox"
	"github.com/Common-Pattern/claudeflow/internal/scaffold"
	"github.com/Common-Pattern/claudeflow/internal/state"
	"github.com/Common-Pattern/claudeflow/internal/tick"
	"github.com/Common-Pattern/claudeflow/internal/transcripts"
	"github.com/Common-Pattern/claudeflow/internal/verify"
)

// Set by the linker at release time; see .goreleaser.yaml.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

const usage = `claudeflow — drive a coding agent from GitHub issue labels

Usage:
  claudeflow [-c config] <command> [arguments]

Commands:
  serve          supervise runs continuously
  once           run a single tick and exit
  status         show runs, queues and flags
  pause          stop starting new runs; live runs continue
  resume         start dispatching again
  stop           pause, then stop every live run
  land <pr>      merge a green pull request and sync the checkout
  housekeep      reclaim landed worktrees now
  data [prepare] show the prepared data runs are given, or prepare it now
  bake [now]     show the image runs start from, or bake a new one now
  sprites [build]
                 show the sprite image runs fork, or build a new one now
  actions [serve | base | bake]
                 show this repository's Actions runners; run its jobs and
                 nothing else; or build its runner base or bake now
  init           write a starter claudeflow.yaml in this directory
  doctor         check dependencies, authentication and configuration
  labels         create or update the labels in the repository
  version        print version information
  inbox          (run by a run's agent hooks) hand over comments made during it
  verify [wait]  (run by a run's agent) run the project's full check, or rejoin
                 the one already running
  sandbox-run    (run inside a sandbox container) prepare a run and start its agent
  actions-run    (run inside a runner container) prepare its podman and run one Actions job

Flags:
  -c path        config file (default: claudeflow.yaml, then .claudeflow.yaml)
`

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "claudeflow:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("c", "", "config file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()

	args := flag.Args()
	if len(args) == 0 {
		flag.Usage()
		return errors.New("no command given")
	}
	cmd, rest := args[0], args[1:]

	if cmd == "version" {
		fmt.Printf("claudeflow %s (%s, built %s)\n", version, commit, date)
		return nil
	}

	// inbox is run by the agent CLI's hooks inside a run, from the run's
	// worktree, where no config file is to be found. Everything it needs is in
	// CLAUDEFLOW_INBOX.
	if cmd == "inbox" {
		return runInbox()
	}

	// verify is run by a run's agent, and finds what it needs as inbox does.
	if cmd == "verify" {
		code, err := runVerify(rest)
		if err != nil {
			fmt.Fprintln(os.Stderr, "claudeflow verify:", err)
			if code == 0 {
				code = 1
			}
		}
		os.Exit(code)
	}

	// sandbox-run is a sandbox container's command: claudeflow's own binary,
	// mounted in, preparing the run its spec describes and running the agent.
	// There is no config file in there; the spec is everything.
	if cmd == "sandbox-run" {
		if len(rest) != 1 {
			return errors.New("sandbox-run needs a spec file")
		}
		code, err := sandbox.Inside(context.Background(), rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, "claudeflow sandbox:", err)
		}
		os.Exit(code)
	}

	// actions-run is a runner container's command, as sandbox-run is a
	// sandbox's.
	if cmd == "actions-run" {
		code, err := sandbox.RunJob(context.Background(), rest)
		if err != nil {
			fmt.Fprintln(os.Stderr, "claudeflow actions-run:", err)
		}
		os.Exit(code)
	}

	// init comes before the config is loaded, for the obvious reason.
	if cmd == "init" {
		// Detection is a couple of short commands, each bounded by the
		// runner's own timeout; the signal context is not set up yet.
		return runInit(context.Background())
	}

	// doctor runs before the config is required: "can this host run anything"
	// is a useful question when the config is the thing that is wrong.
	fetchBeforeLoad = cmd == "serve" || (cmd == "actions" && len(rest) == 1 && rest[0] == "serve")
	cfg, cfgSrc, cfgErr := loadConfig(*cfgPath)
	if cmd == "doctor" {
		return runDoctor(cfg, cfgSrc, cfgErr)
	}
	if cfgErr != nil {
		return cfgErr
	}
	st, err := state.Open(cfg.Paths.State)
	if err != nil {
		return err
	}

	// Interrupts stop the supervisor, not the runs it started. A run is a
	// detached process with its own group and its own record on disk, so a
	// restarted supervisor re-adopts it rather than orphaning it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// A configuration without a Compose file only runs the repository's
	// Actions jobs: serve runs those, and the commands about issues and runs
	// have nothing to act on.
	if !cfg.WorksIssues() {
		switch cmd {
		case "serve":
			return serveActions(ctx, actions.New(cfg, logf), cfgSrc)
		case "status":
			fmt.Printf("repo:    %s (Actions jobs only; no compose.file, so no issues are worked)\n", cfg.Repo)
			for _, l := range actions.New(cfg, logf).Summary(ctx, time.Now()) {
				fmt.Printf("actions: %s\n", l)
			}
			return nil
		case "actions":
		default:
			return fmt.Errorf("%s works on issues and runs, and this configuration has no compose.file: it only runs the repository's Actions jobs", cmd)
		}
	}

	switch cmd {
	case "serve":
		return serve(ctx, cfg, cfgSrc, st, rest)
	case "once":
		return engine(cfg, st).Once(ctx)
	case "status":
		return status(ctx, cfg, st)
	case "pause":
		if err := st.SetFlag(state.Paused, ""); err != nil {
			return err
		}
		fmt.Println("paused — live runs continue")
		return nil
	case "resume":
		if err := st.ClearFlag(state.Paused); err != nil {
			return err
		}
		if err := st.ClearFlag(state.RateLimited); err != nil {
			return err
		}
		fmt.Println("resumed")
		return nil
	case "stop":
		return stopAll(engine(cfg, st), st)
	case "land":
		return landPR(ctx, cfg, st, rest)
	case "housekeep":
		return runHousekeep(ctx, cfg, st, rest)
	case "data":
		return runData(ctx, cfg, st, rest)
	case "bake":
		return runBake(ctx, cfg, st, rest)
	case "sprites":
		return runSprites(ctx, cfg, st, rest)
	case "actions":
		return runActions(ctx, cfg, cfgSrc, rest)
	case "labels":
		return ensureLabels(ctx, cfg)
	default:
		flag.Usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// runInit writes a starter configuration, filling in what the checkout and gh
// already know.
func runInit(ctx context.Context) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	facts := scaffold.Detect(ctx, scaffold.Runner(doctor.ExecRunner), dir)
	path, err := scaffold.Write(dir, facts)
	if err != nil {
		if errors.Is(err, scaffold.ErrExists) {
			return fmt.Errorf("%w — delete or move it to start again", err)
		}
		return err
	}

	fmt.Printf("wrote %s\n", path)
	if missing := facts.Missing(); len(missing) > 0 {
		fmt.Printf("\nfill in: %s\n", strings.Join(missing, ", "))
	}
	fmt.Print(`
Then, in order:

  1. write the Compose file it names, describing the environment a run gets
  2. claudeflow labels    # create the label set in the repository
  3. claudeflow doctor    # check the host, the config and the versions
  4. claudeflow once      # one tick, in the foreground
`)
	return nil
}

// runDoctor reports on the host and exits non-zero if anything would stop a
// run, so it is usable as a precondition in a script.
func runDoctor(cfg config.Config, cfgSrc configSource, cfgErr error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	report := doctor.Run(ctx, doctor.Options{
		Cfg: cfg, HaveConfig: cfgErr == nil, CfgErr: cfgErr, CfgPath: cfgSrc.String(), CfgNote: cfgSrc.Note,
		Version: version,
		// Version lookups go through gh, which is already a dependency and
		// already holds the credentials. An offline host gets "could not
		// check" rather than a failure.
		Latest: doctor.GHLatest(doctor.ExecRunner),
	})
	fmt.Print(report)
	if report.Failed() {
		return errors.New("doctor found problems that would stop a run")
	}
	return nil
}

func engine(cfg config.Config, st *state.Store) tick.Engine {
	e := tick.Engine{
		Cfg:    cfg,
		Client: forge.NewGH(cfg.Repo),
		Store:  st,
		Repo:   git.New(cfg.Paths.Root),
		Log:    logf,
	}
	switch cfg.Sandbox.Kind {
	case config.SandboxSprites:
		sb, err := tick.NewSpritesSandbox(e)
		if err != nil {
			fmt.Fprintln(os.Stderr, "claudeflow:", err)
			os.Exit(1)
		}
		e.Sandbox = sb
	case config.SandboxContainer:
		sb, err := tick.NewContainerSandbox(e)
		if err != nil {
			// Falling back to the host would run an agent configured to be
			// contained with the operator's own access. Refuse instead.
			fmt.Fprintln(os.Stderr, "claudeflow:", err)
			os.Exit(1)
		}
		e.Sandbox = sb
	}
	return e
}

// stackFor returns the Compose stack for a slot. Each slot is its own Compose
// project, so a teardown can only reach what that project owns.
func stackFor(cfg config.Config, slot int) compose.Compose {
	return compose.Compose{
		Bin:     cfg.Compose.Bin,
		File:    cfg.Compose.File,
		Project: cfg.Compose.Project(slot),
		Dir:     cfg.Paths.Root,
		Env:     map[string]string{"CLAUDEFLOW_SLOT": strconv.Itoa(slot)},
	}
}

func logf(format string, args ...any) {
	fmt.Printf("%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// errRestart ends serve so that the service manager starts it again, on a
// configuration that has changed.
var errRestart = errors.New("restarting to apply a changed configuration")

func serve(ctx context.Context, cfg config.Config, src configSource, st *state.Store, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	interval := fs.Duration("interval", 2*time.Minute, "longest wait between ticks")
	watch := fs.Duration("watch", 15*time.Second, "how often to ask GitHub whether anything changed; 0 waits out the interval")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if src.Note != "" {
		logf("config: %s", src.Note)
	}
	logf("config: %s", src)
	e := engine(cfg, st)
	if cfg.Transcripts.Enabled() {
		go serveTranscripts(ctx, cfg, st)
	}
	if cfg.Data.Enabled() {
		go refreshData(ctx, cfg, st)
	}
	if cfg.Sandbox.Baking() {
		go refreshBake(ctx, cfg, st)
	}
	if sb, ok := e.Sandbox.(tick.SpritesSandbox); ok {
		go sb.Serve(ctx, 10*time.Minute)
		go sb.SyncTranscripts(ctx, tick.TranscriptEvery)
	}
	if cfg.Actions.Enabled() {
		defer startPool(ctx, actions.New(cfg, logf))()
	}
	gh := forge.NewGH(cfg.Repo)
	var etag string
	waker := tick.Waker{
		Interval: *interval,
		Every:    *watch,
		Changed: func(ctx context.Context) (bool, error) {
			next, changed, err := gh.IssuesChanged(ctx, etag)
			etag = next
			return changed, err
		},
		Log: logf,
	}
	if *watch > 0 {
		// Take the baseline before the first tick, so that the first check
		// compares against something and a change made during that tick is
		// still seen. A failure here only means the first check ticks early.
		if next, _, err := gh.IssuesChanged(ctx, ""); err == nil {
			etag = next
		}
		logf("claudeflow %s supervising %s every %s, sooner on a change (checked every %s)", version, cfg.Repo, *interval, *watch)
	} else {
		logf("claudeflow %s supervising %s every %s", version, cfg.Repo, *interval)
	}

	// Tick immediately rather than waiting out the first interval: a restart
	// should re-adopt and reap straight away, not minutes later.
	var checked time.Time
	var refused []byte
	for {
		if err := e.Once(ctx); err != nil {
			logf("tick failed: %v", err)
		}
		// A configuration landed on the integration branch is applied by
		// starting again: everything serve runs was built from the old one.
		// Runs are left running, as for any restart, and the service manager
		// starts serve again.
		if time.Since(checked) >= time.Minute {
			checked = time.Now()
			raw, parseErr, err := src.changed(ctx)
			switch {
			case err != nil:
				logf("config: checking %s: %v", src, err)
			case raw == nil:
			case parseErr != nil:
				if !bytes.Equal(raw, refused) {
					refused = raw
					logf("config: %s changed and is unusable; keeping the one running: %v", src, parseErr)
				}
			default:
				logf("config: %s changed; restarting to apply it, live runs are left running", src)
				return errRestart
			}
		}
		early, err := waker.Wait(ctx)
		if err != nil {
			logf("shutting down; live runs are left running")
			return nil
		}
		if early {
			logf("change on GitHub; ticking early")
		}
	}
}

// serveTranscripts runs the transcript server alongside the supervisor,
// retrying a listen that fails.
//
// It retries rather than exiting because the address is usually an interface
// this process does not own: on a Tailscale host the unit can be ready before
// tailscaled has assigned the address, and the bind fails with "cannot assign
// requested address" for the few seconds until it has. Taking the supervisor
// down over that would stop the runs to protect the log viewer.
func serveTranscripts(ctx context.Context, cfg config.Config, st *state.Store) {
	allow, err := cfg.Transcripts.Prefixes()
	if err != nil {
		// Validation already rejected this; reaching here means the config
		// changed underneath, and serving nothing is the safe reading.
		logf("transcripts: %v", err)
		return
	}
	s := transcripts.Server{
		Dir: st.LogDir(), Addr: cfg.Transcripts.Addr(),
		Allow: allow, Repo: cfg.Repo, Log: logf,
	}
	for {
		if err := s.Serve(ctx); err != nil {
			logf("%v; retrying in 30s", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func status(ctx context.Context, cfg config.Config, st *state.Store) error {
	now := time.Now()
	eng := engine(cfg, st)
	fmt.Printf("repo:    %s\n", cfg.Repo)
	fmt.Printf("branch:  %s → %s\n", cfg.Branches.Integration, cfg.Branches.Base)
	fmt.Printf("merge:   %s\n", cfg.Merge)
	fmt.Printf("limits:  %d builds, %d planning · slots %d–%d\n",
		cfg.Limits.MaxBuilds, cfg.Limits.MaxPlanning, cfg.Slots.Min, cfg.Slots.Max)
	if cfg.Data.Enabled() {
		fmt.Println(dataSummary(cfg, now))
	}
	if cfg.Sandbox.Baking() {
		fmt.Println(bakeSummary(ctx, baker(cfg, st), now))
	}
	if sb, ok := eng.Sandbox.(tick.SpritesSandbox); ok {
		if img, ok := sb.Image(); ok {
			fmt.Printf("sprites: image %s@%s, built %s ago from %.12s\n", img.Sprite, img.Checkpoint,
				now.Sub(img.At).Truncate(time.Minute), img.Commit)
		} else {
			fmt.Println("sprites: no image yet; serve builds one")
		}
	}
	if cfg.Actions.Enabled() {
		for _, l := range actions.New(cfg, logf).Summary(ctx, now) {
			fmt.Printf("actions: %s\n", l)
		}
	}

	switch err := tick.DispatchBlocked(st, now); {
	case errors.Is(err, tick.ErrPaused):
		fmt.Println("dispatch: PAUSED")
	case errors.Is(err, tick.ErrRateLimited):
		until, _ := st.RateLimitedUntil(now)
		fmt.Printf("dispatch: backing off until %s\n", until.Format(time.RFC3339))
	default:
		fmt.Println("dispatch: active")
	}

	runs, err := st.Runs()
	if err != nil {
		return err
	}
	fmt.Println()
	if len(runs) == 0 {
		fmt.Println("no runs")
	} else {
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "KIND\tREF\tSLOT\tPID\tSTATE\tAGE")
		for _, r := range runs {
			label := "exited"
			switch {
			case r.InPhase(state.PhaseAwaitingCI):
				label = fmt.Sprintf("checks on #%d", r.PR)
			case r.InPhase(state.PhaseAwaitingReview):
				label = fmt.Sprintf("review of #%d", r.PR)
			case eng.RunAlive(r):
				label = "live"
			}
			fmt.Fprintf(w, "%s\t#%d\t%d\t%d\t%s\t%dm\n",
				r.Kind, r.Ref, r.Slot, r.PID, label, int(now.Sub(r.Started).Minutes()))
		}
		w.Flush()
	}

	cl := forge.NewGH(cfg.Repo)
	l := cfg.Labels
	for _, group := range []struct{ title, label string }{
		{"waiting on you", l.Question},
		{"waiting for your review", l.Review},
		{"in planning", l.Planning},
		{"queued", l.Queued},
		{"landed", l.Landed},
		{"blocked", l.Blocked},
	} {
		issues, err := cl.OpenIssues(ctx, group.label)
		if err != nil {
			continue
		}
		if group.label == l.Queued {
			// The queued label stays on for good, so it alone lists every
			// issue ever queued; show only those waiting for a build.
			issues, _ = tick.SplitQueued(issues, l)
		}
		fmt.Printf("\n%s:\n", group.title)
		if len(issues) == 0 {
			fmt.Println("  (none)")
		}
		for _, i := range issues {
			fmt.Printf("  #%d %s%s\n", i.Number, i.Title, openBlockers(i))
		}
	}
	return nil
}

// openBlockers names the open issues recorded as blocking i. A queued issue
// with any that have not landed either is held, not started.
func openBlockers(i forge.Issue) string {
	var open []string
	for _, b := range i.BlockedBy {
		if b.Open {
			open = append(open, fmt.Sprintf("#%d", b.Number))
		}
	}
	if len(open) == 0 {
		return ""
	}
	return " (blocked by " + strings.Join(open, ", ") + ")"
}

func stopAll(eng tick.Engine, st *state.Store) error {
	if err := st.SetFlag(state.Paused, ""); err != nil {
		return err
	}
	runs, err := st.Runs()
	if err != nil {
		return err
	}
	for _, r := range runs {
		if !eng.RunAlive(r) {
			continue
		}
		fmt.Printf("stopping %s\n", r.ID())
		if err := eng.StopRun(r); err != nil {
			fmt.Fprintf(os.Stderr, "  could not signal: %v\n", err)
		}
	}
	fmt.Println("stopped. 'claudeflow resume' to dispatch again.")
	return nil
}

func landPR(ctx context.Context, cfg config.Config, st *state.Store, args []string) error {
	if len(args) == 0 {
		return errors.New("land needs a pull request number")
	}
	pr, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("pull request number: %w", err)
	}
	// Serialise: two runs landing at once each pass CI against a base the
	// other is about to move, and the checkout ends up fast-forwarded to a
	// tree neither of them tested.
	unlock, err := lockFile(filepath.Join(cfg.Paths.State, "land.lock"))
	if err != nil {
		return err
	}
	defer unlock()

	cl := forge.NewGH(cfg.Repo)
	l := land.Lander{
		Cfg: cfg, Client: cl, Repo: git.New(cfg.Paths.Root), Log: logf,
		RunHook: func(ctx context.Context, cmd string) error {
			r := runner.Runner{Dir: cfg.Paths.Root, Timeout: cfg.Limits.BuildTimeout}
			_, err := r.Exec(ctx, cmd)
			return err
		},
		Wait: func(ctx context.Context, pr int) ([]forge.Check, error) {
			return waitChecks(ctx, cl, pr)
		},
	}
	res, err := l.Land(ctx, pr)
	if err != nil {
		return err
	}
	fmt.Printf("landed #%d at %s\n", res.PR, res.MergedSHA)
	_ = st
	return nil
}

// waitChecks polls until nothing is pending. gh's own --watch is not used here
// because its exit status conflates "a check failed" with "checks are still
// arriving", and this caller needs the final set either way.
func waitChecks(ctx context.Context, cl forge.Client, pr int) ([]forge.Check, error) {
	for {
		checks, err := cl.Checks(ctx, pr)
		if err != nil {
			return nil, err
		}
		if len(checks) > 0 && len(forge.Pending(checks)) == 0 {
			return checks, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Second):
		}
	}
}

func runHousekeep(ctx context.Context, cfg config.Config, st *state.Store, args []string) error {
	fs := flag.NewFlagSet("housekeep", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "report without changing anything")
	retain := fs.Duration("retain-logs", 14*24*time.Hour, "how long to keep transcripts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	k := housekeep.Keeper{
		Cfg: cfg, Repo: git.New(cfg.Paths.Root), Store: st,
		Alive:        runner.Alive,
		LogRetention: *retain,
		DryRun:       *dry,
		Log:          logf,
		Teardown: func(ctx context.Context, slot int) error {
			return stackFor(cfg, slot).Down(ctx)
		},
	}
	rep, err := k.Run(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("reclaimed %d worktree(s), cleared %d run record(s), deleted %d log(s)\n",
		len(rep.RemovedWorktrees), len(rep.ClearedRuns), rep.DeletedLogs)
	return nil
}

func ensureLabels(ctx context.Context, cfg config.Config) error {
	cl := forge.NewGH(cfg.Repo)
	l := cfg.Labels
	for _, spec := range []struct{ name, color, desc string }{
		{l.Queued, "1f6feb", "Hand this issue to the agent"},
		{l.Working, "d4a72c", "The agent is working on this"},
		{l.Landed, "1a7f37", "Landed on the integration branch; awaiting your check"},
		{l.Question, "8250df", "The agent asked you something; reply to unblock it"},
		{l.Blocked, "cf222e", "The agent stopped; something broke. See its comment"},
		{l.Review, "0969da", "The pull request is green; review and merge it, or comment to revise"},
		{l.Planning, "0e8a16", "With the queued label: talk it through, write no code"},
	} {
		if err := cl.EnsureLabel(ctx, spec.name, spec.color, spec.desc); err != nil {
			return err
		}
		fmt.Printf("  %s\n", spec.name)
	}
	return nil
}

// lockFile takes an exclusive advisory lock, blocking until it is available.
func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// runInbox answers one agent hook call. It never fails the hook: an error is
// reported on stderr, which the agent CLI keeps out of the agent's context,
// and the tool call or finish it was attached to goes ahead.
func runInbox() error {
	dir := os.Getenv("CLAUDEFLOW_INBOX")
	if dir == "" {
		return nil
	}
	if err := inbox.Hook(dir, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "claudeflow inbox:", err)
	}
	return nil
}

// runVerify runs the project's full check for an agent, or, as `verify
// supervise`, is the process that check runs under.
func runVerify(args []string) (int, error) {
	if len(args) == 2 && args[0] == "supervise" {
		return 0, verify.Supervise(args[1])
	}
	rejoin := len(args) == 1 && args[0] == "wait"
	if len(args) > 0 && !rejoin {
		return verify.ExitUsage, errors.New("usage: claudeflow verify [wait]")
	}
	c, err := verify.FromEnv()
	if err != nil {
		return verify.ExitUsage, err
	}
	return c.Run(context.Background(), rejoin)
}
