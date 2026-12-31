package verify

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/inbox"
)

// The test binary stands in for claudeflow when a check starts its supervisor.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "verify" && os.Args[2] == "supervise" {
		if err := Supervise(os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// newCheck is a check on a fresh repository, with the output of its calls.
func newCheck(t *testing.T, command string) (Check, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@example.test"}, {"config", "user.name", "t"},
		{"commit", "-q", "--allow-empty", "-m", "start"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	var out bytes.Buffer
	c := Check{Command: command, Dir: dir, Inbox: t.TempDir(), State: t.TempDir(),
		Self: os.Args[0], Wait: 20 * time.Second, Out: &out}
	t.Cleanup(func() {
		if m, ok := c.meta(); ok && c.alive() {
			_ = c.stop(m)
		}
	})
	return c, &out
}

func run(t *testing.T, c Check, out *bytes.Buffer, rejoin bool, wantCode int, wantText string) {
	t.Helper()
	out.Reset()
	code, err := c.Run(context.Background(), rejoin)
	if err != nil {
		t.Fatal(err)
	}
	if code != wantCode || !strings.Contains(out.String(), wantText) {
		t.Fatalf("exit %d, want %d with %q:\n%s", code, wantCode, wantText, out)
	}
}

func put(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// starts counts how often the check's command has run.
func starts(t *testing.T, path string) int {
	t.Helper()
	raw, _ := os.ReadFile(path)
	return strings.Count(string(raw), "x")
}

func TestReportsTheChecksOwnResult(t *testing.T) {
	t.Parallel()
	c, out := newCheck(t, "true && echo fine")
	run(t, c, out, false, 0, "PASSED")

	c, out = newCheck(t, "echo '\x1b[31m--- FAIL: TestX\x1b[0m'; seq 100; exit 3")
	run(t, c, out, false, 3, "FAILED with exit code 3")
	if !strings.Contains(out.String(), "1: --- FAIL: TestX\n") || !strings.Contains(out.String(), "\n100\n") {
		t.Errorf("summary lacks the failure or the end:\n%s", out)
	}
	if strings.Contains(out.String(), "\n50\n") {
		t.Errorf("summary carries the whole output:\n%s", out)
	}
}

func TestEachReportedCheckIsFollowedByANewOne(t *testing.T) {
	t.Parallel()
	count := filepath.Join(t.TempDir(), "n")
	c, out := newCheck(t, "printf x >> "+count)
	run(t, c, out, false, 0, "PASSED")
	run(t, c, out, false, 0, "PASSED")
	if n := starts(t, count); n != 2 {
		t.Errorf("check ran %d times, want 2", n)
	}
}

func TestACommentEndsTheWaitAndTheCheckGoesOn(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	count, gate := filepath.Join(tmp, "n"), filepath.Join(tmp, "gate")
	c, out := newCheck(t, fmt.Sprintf("printf x >> %s; until [ -e %s ]; do sleep 0.05; done", count, gate))

	time.AfterFunc(700*time.Millisecond, func() {
		_ = inbox.Write(c.Inbox, inbox.Message{Thread: "issue-1", At: time.Now(), Where: "issue #1", Body: "wait"})
	})
	run(t, c, out, false, ExitUnfinished, "NOT FINISHED. The operator has left a comment")

	// Until it is read, nothing waits.
	run(t, c, out, false, ExitUnfinished, "not started")
	if _, err := inbox.Take(c.Inbox); err != nil {
		t.Fatal(err)
	}
	put(t, tmp, "gate", "")
	run(t, c, out, false, 0, "PASSED")
	if n := starts(t, count); n != 1 {
		t.Errorf("check ran %d times, want the one rejoined", n)
	}
}

func TestTheWaitIsBoundedAndCanBeResumed(t *testing.T) {
	t.Parallel()
	c, out := newCheck(t, "sleep 1.5")
	c.Wait = 100 * time.Millisecond
	run(t, c, out, false, ExitUnfinished, "NOT FINISHED after")
	c.Wait = 20 * time.Second
	run(t, c, out, false, 0, "rejoined")
}

// A result for code that has since been edited must not be passed off as one
// for the code as it is.
func TestAnEditStartsTheCheckOver(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	count, gate := filepath.Join(tmp, "n"), filepath.Join(tmp, "gate")
	c, out := newCheck(t, fmt.Sprintf("printf x >> %s; until [ -e %s ]; do sleep 0.05; done", count, gate))
	c.Wait = 500 * time.Millisecond
	run(t, c, out, false, ExitUnfinished, "NOT FINISHED")

	put(t, c.Dir, "new.txt", "edited")
	run(t, c, out, false, ExitUnfinished, "starting over, because files changed since the last check started: new.txt")

	// It finishes unwatched, and the edit comes after.
	put(t, tmp, "gate", "")
	for i := 0; c.alive(); i++ {
		if i > 100 {
			t.Fatal("check did not finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
	put(t, c.Dir, "new.txt", "edited again")
	c.Wait = 20 * time.Second
	run(t, c, out, false, 0, "starting over")
	if n := starts(t, count); n != 3 {
		t.Errorf("check ran %d times, want 3", n)
	}
}

// A commit changes no file, so it does not throw a check away.
func TestACommitDoesNotStartTheCheckOver(t *testing.T) {
	t.Parallel()
	c, out := newCheck(t, "sleep 1.5")
	put(t, c.Dir, "a.txt", "a")
	c.Wait = 100 * time.Millisecond
	run(t, c, out, false, ExitUnfinished, "NOT FINISHED")
	if _, err := git(context.Background(), c.Dir, nil, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(context.Background(), c.Dir, nil, "commit", "-qm", "a"); err != nil {
		t.Fatal(err)
	}
	c.Wait = 20 * time.Second
	run(t, c, out, false, 0, "rejoined")
}

func TestWaitTakesACheckThatRewritesFiles(t *testing.T) {
	t.Parallel()
	c, out := newCheck(t, "date +%s%N > stamp; sleep 1.5")
	c.Wait = 700 * time.Millisecond
	run(t, c, out, false, ExitUnfinished, "NOT FINISHED")
	c.Wait = 20 * time.Second
	run(t, c, out, true, 0, "These files changed while the check ran: stamp")
	run(t, c, out, true, ExitUsage, "no check to wait for")
}

func TestSnapshotLeavesTheIndexAlone(t *testing.T) {
	t.Parallel()
	c, _ := newCheck(t, "true")
	put(t, c.Dir, "a.txt", "a")
	if snapshot(context.Background(), c.Dir) == "" {
		t.Fatal("no snapshot")
	}
	if out, _ := git(context.Background(), c.Dir, nil, "status", "--porcelain"); out != "?? a.txt" {
		t.Errorf("status = %q, want a.txt still untracked", out)
	}
}

// A process the check leaves behind must not keep it looking alive, and one
// that is killed must not look finished.
func TestAliveIsTheSupervisorAlone(t *testing.T) {
	t.Parallel()
	c, out := newCheck(t, "setsid sleep 8 & true")
	run(t, c, out, false, 0, "PASSED")
	// The race detector holds a process for a second as it exits.
	for end := time.Now().Add(4 * time.Second); c.alive(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a leftover process keeps the check alive")
		}
	}

	c, out = newCheck(t, "sleep 30")
	time.AfterFunc(700*time.Millisecond, func() {
		if m, ok := c.meta(); ok {
			_ = c.stop(m)
		}
	})
	run(t, c, out, false, ExitUnfinished, "stopped after")
}

// The check is outside the agent's process group, so it watches for the agent.
func TestTheCheckStopsWhenTheAgentGoes(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs /proc")
	}
	agent := exec.Command("sleep", "1")
	agent.Env = append(os.Environ(), EnvCommand+"=x")
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = agent.Wait() }()
	c, out := newCheck(t, "sleep 30")
	c.Agent = agent.Process.Pid
	run(t, c, out, false, ExitUnfinished, "without a result")
}
