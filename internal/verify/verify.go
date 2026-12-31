// Package verify runs a project's full check for the agent, as `claudeflow
// verify`.
//
// A full check can outlast the longest command an agent CLI allows, and while
// the agent waits on one nothing can reach it: a comment from the operator is
// handed over only when a tool call ends (see package inbox). So the check
// runs in a process of its own, the supervisor, and `claudeflow verify` only
// waits for it. The wait ends when the check does, when a comment arrives, or
// shortly before the agent CLI would cut it off. Calling it again rejoins the
// check, unless files have changed since it started, in which case its result
// would describe code that no longer exists and a new one replaces it.
//
// The state directory holds one check at a time:
//
//	lock           held while a waiter decides whether to start or rejoin
//	check/alive    locked by the supervisor for as long as it lives
//	check/meta     what was started, when, and on which files
//	check/output.log
//	check/result   the exit code, once the check has finished
//	check/reported present once a waiter has reported the result
package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/inbox"
	"github.com/Common-Pattern/claudeflow/internal/runner"
)

const (
	// ExitUnfinished is returned when the wait ended before the check did. It
	// is not zero, so that nothing chained after the check with && goes ahead.
	ExitUnfinished = 75
	// ExitUsage is returned for a call that makes no sense.
	ExitUsage = 2

	// DefaultWait is kept under the ten minutes the agent CLI allows a command.
	DefaultWait = 9*time.Minute + 30*time.Second

	poll      = 300 * time.Millisecond
	stopGrace = 5 * time.Second
)

// Environment variables a run is given.
const (
	// EnvVerify is the command the agent runs: this one, wrapping the
	// project's. The project's own check sees its own command there.
	EnvVerify = "CLAUDEFLOW_VERIFY"
	// EnvCommand is the project's check command itself.
	EnvCommand = "CLAUDEFLOW_VERIFY_COMMAND"
)

// Check is one agent's use of the project's check.
type Check struct {
	// Command is the project's check, run through sh in Dir.
	Command string
	Dir     string
	// Inbox is the run's comment inbox. Empty when it has none.
	Inbox string
	// State is where the check is kept between calls.
	State string
	// Self is the claudeflow binary, started again as the supervisor.
	Self string
	// Agent is the agent's process: the check stops when it has gone. Zero
	// when unknown.
	Agent int
	// Wait is the longest one call waits.
	Wait time.Duration
	Out  io.Writer
}

type meta struct {
	Command string
	Dir     string
	Agent   int
	PID     int
	Started time.Time
	Tree    string
}

type result struct {
	Exit     int
	Finished time.Time
}

// FromEnv is the check for the run this process is part of.
func FromEnv() (Check, error) {
	command := os.Getenv(EnvCommand)
	if command == "" {
		return Check{}, fmt.Errorf("%s is not set: `claudeflow verify` is for agents inside a run whose project sets hooks.verify", EnvCommand)
	}
	dir := os.Getenv("CLAUDEFLOW_WORKTREE")
	if dir == "" {
		var err error
		if dir, err = os.Getwd(); err != nil {
			return Check{}, err
		}
	}
	self, err := os.Executable()
	if err != nil {
		return Check{}, err
	}
	agent := agentPID()
	// Two runs can use one worktree in turn. The agent's pid keeps the second
	// from picking up what the first left.
	sum := sha256.Sum256([]byte(dir + "\x00" + strconv.Itoa(agent)))
	return Check{
		Command: command,
		Dir:     dir,
		Inbox:   os.Getenv("CLAUDEFLOW_INBOX"),
		State:   filepath.Join(os.TempDir(), fmt.Sprintf("claudeflow-verify-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))),
		Self:    self,
		Agent:   agent,
		Wait:    DefaultWait,
		Out:     os.Stdout,
	}, nil
}

func (c Check) dir() string               { return filepath.Join(c.State, "check") }
func (c Check) path(name string) string   { return filepath.Join(c.dir(), name) }
func (c Check) say(f string, args ...any) { fmt.Fprintf(c.Out, f+"\n", args...) }

// Run starts the check, or rejoins the one already going, and waits. It
// returns the check's own exit code, or ExitUnfinished.
//
// With rejoin set it takes whatever check there is, whether or not files have
// changed. That is the way out for a project whose check rewrites its own
// files every time.
func (c Check) Run(ctx context.Context, rejoin bool) (int, error) {
	if inbox.Pending(c.Inbox) {
		c.say("claudeflow verify: not started. The operator has left a comment; read it first, then run this again.")
		return ExitUnfinished, nil
	}
	m, code, err := c.join(ctx, rejoin)
	if err != nil || code != 0 {
		return code, err
	}

	deadline := time.Now().Add(c.Wait)
	for {
		// Liveness is read before the result: a supervisor writes the result
		// and then goes, so one seen gone has already written it.
		alive := c.alive()
		if r, ok := c.result(); ok {
			return c.report(ctx, m, r), nil
		}
		took := time.Since(m.Started).Round(time.Second)
		switch {
		case !alive:
			c.say("claudeflow verify: the check was stopped after %s without a result. Run this again to start it over. Output: %s", took, c.path("output.log"))
			return ExitUnfinished, nil
		case inbox.Pending(c.Inbox):
			c.say("claudeflow verify: NOT FINISHED. The operator has left a comment, so this stopped waiting; the check itself is still going (%s so far). Read the comment. If it changes nothing, run this again to rejoin the check. If you edit files, running this again starts the check over.", took)
			return ExitUnfinished, nil
		case time.Now().After(deadline):
			c.say("claudeflow verify: NOT FINISHED after %s, and still going. Run this again now to keep waiting. Output so far: %s", took, c.path("output.log"))
			return ExitUnfinished, nil
		}
		select {
		case <-ctx.Done():
			return ExitUnfinished, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// join finds the check to wait for, starting one where there is none fit.
func (c Check) join(ctx context.Context, rejoin bool) (meta, int, error) {
	if err := os.MkdirAll(c.State, 0o700); err != nil {
		return meta{}, 1, err
	}
	lock, err := os.OpenFile(filepath.Join(c.State, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return meta{}, 1, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return meta{}, 1, err
	}

	tree := snapshot(ctx, c.Dir)
	m, known := c.meta()
	_, finished := c.result()
	// A supervisor outlives its result by a moment; there is nothing in that
	// moment to rejoin.
	alive := known && !finished && c.alive()
	_, err = os.Stat(c.path("reported"))
	unread := finished && err != nil

	if known && (alive || unread) {
		changed := changes(ctx, c.Dir, m.Tree, tree)
		if rejoin || len(changed) == 0 {
			if alive {
				c.say("claudeflow verify: rejoined the check started %s ago.", time.Since(m.Started).Round(time.Second))
			}
			return m, 0, nil
		}
		c.say("claudeflow verify: starting over, because files changed since the last check started: %s", some(changed, 8))
		c.say("(If the check itself writes those files, `$%s wait` waits for it regardless.)", EnvVerify)
	} else if rejoin {
		c.say("claudeflow verify: there is no check to wait for; run $%s to start one.", EnvVerify)
		return meta{}, ExitUsage, nil
	}
	if alive {
		if err := c.stop(m); err != nil {
			return meta{}, 1, err
		}
	}
	m, err = c.start(tree)
	if err != nil {
		return meta{}, 1, fmt.Errorf("start the check: %w", err)
	}
	return m, 0, nil
}

// start launches the supervisor in a session of its own, so that the end of
// the tool call that started it is not the end of the check.
func (c Check) start(tree string) (meta, error) {
	if err := os.RemoveAll(c.dir()); err != nil {
		return meta{}, err
	}
	if err := os.MkdirAll(c.dir(), 0o700); err != nil {
		return meta{}, err
	}
	// Locked here and inherited, so there is no moment at which the check has
	// started and does not look alive.
	held, err := os.OpenFile(c.path("alive"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return meta{}, err
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		return meta{}, err
	}
	m := meta{Command: c.Command, Dir: c.Dir, Agent: c.Agent, Started: time.Now(), Tree: tree}
	if err := write(c.path("meta"), m); err != nil {
		return meta{}, err
	}
	cmd := exec.Command(c.Self, "verify", "supervise", c.dir())
	cmd.Dir = c.Dir
	cmd.ExtraFiles = []*os.File{held}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return meta{}, err
	}
	m.PID = cmd.Process.Pid
	// Reaped if it ends while this process still waits; init's otherwise.
	go func() { _ = cmd.Wait() }()
	return m, write(c.path("pid"), m.PID)
}

// stop ends a live check and waits until it has gone, so that two never run
// on one worktree.
func (c Check) stop(m meta) error {
	if m.PID == 0 {
		return errors.New("a check is running, but its process is not recorded")
	}
	if err := syscall.Kill(m.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("stop the last check: %w", err)
	}
	for end := time.Now().Add(4 * stopGrace); c.alive(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			return fmt.Errorf("the last check (pid %d) did not stop", m.PID)
		}
	}
	return nil
}

func (c Check) report(ctx context.Context, m meta, r result) int {
	_ = os.WriteFile(c.path("reported"), nil, 0o600)
	took := r.Finished.Sub(m.Started).Round(time.Second)
	log := c.path("output.log")
	if r.Exit == 0 {
		c.say("claudeflow verify: PASSED in %s (%s). Full output: %s", took, m.Command, log)
	} else {
		c.say("claudeflow verify: FAILED with exit code %d after %s (%s). Full output: %s", r.Exit, took, m.Command, log)
		summarise(c.Out, log)
	}
	if changed := changes(ctx, c.Dir, m.Tree, snapshot(ctx, c.Dir)); len(changed) > 0 {
		c.say("These files changed while the check ran: %s. If the check wrote them, they may need committing; if you did, this result does not cover them.", some(changed, 8))
	}
	return r.Exit
}

func (c Check) meta() (meta, bool) {
	var m meta
	if read(c.path("meta"), &m) != nil {
		return meta{}, false
	}
	_ = read(c.path("pid"), &m.PID)
	return m, true
}

func (c Check) result() (result, bool) {
	var r result
	return r, read(c.path("result"), &r) == nil
}

// alive reports whether a supervisor holds the check's lock. The kernel drops
// it however the supervisor ends, which a recorded pid could not promise.
func (c Check) alive() bool {
	f, err := os.OpenFile(c.path("alive"), os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// Supervise runs the check kept in dir to its end and records how it went. It
// is what start launches; its descriptor 3 is the lock that says it is alive.
func Supervise(dir string) error {
	// The check's own processes must not hold the lock: a server one of them
	// leaves behind would keep the check looking alive.
	syscall.CloseOnExec(3)
	var m meta
	if err := read(filepath.Join(dir, "meta"), &m); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if m.Agent != 0 {
		// A local run is stopped by its process group, which this is not in.
		go func() {
			for isAgent(m.Agent) {
				time.Sleep(2 * time.Second)
			}
			cancel()
		}()
	}
	p, err := runner.Start(ctx, runner.Spawn{
		Command:   "sh",
		Args:      []string{"-c", m.Command},
		Dir:       m.Dir,
		Env:       runner.Env{EnvVerify: m.Command},
		LogPath:   filepath.Join(dir, "output.log"),
		StopGrace: stopGrace,
	})
	if err != nil {
		return err
	}
	res := p.Wait()
	if err := p.Err(); err != nil {
		return err // stopped: there is no result to record
	}
	return write(filepath.Join(dir, "result"), result{Exit: res.ExitCode, Finished: time.Now()})
}

// agentPID finds the agent this process runs under: the furthest ancestor
// that carries the run's environment. Zero where there is no /proc to ask.
func agentPID() int {
	agent := 0
	for pid := os.Getppid(); pid > 1 && isAgent(pid); pid = parent(pid) {
		agent = pid
	}
	return agent
}

// isAgent reports whether pid is alive and was started with a run's
// environment, which also tells it from a stranger that reused the number.
func isAgent(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	return err == nil && strings.Contains("\x00"+string(raw), "\x00"+EnvCommand+"=")
}

func parent(pid int) int {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	// The name, in parentheses, may hold anything; the fields follow the last.
	fields := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}

func write(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func read(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}
