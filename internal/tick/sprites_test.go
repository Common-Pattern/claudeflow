package tick

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/runner"
	"github.com/Common-Pattern/claudeflow/internal/state"
)

// fakeFly is a flyctl that records each call, one per line with its
// arguments separated by tabs, and keeps each call's stdin as stdin-<n>.
// It answers podman inspect from status, tail from remote-log, and list from
// list.
const fakeFly = `#!/bin/bash
d=$(dirname "$0")
n=$(wc -l < "$d/calls" 2>/dev/null || echo 0)
(IFS=$'\t'; echo "$*") >> "$d/calls"
case " $* " in
  *" --stdin "*) cat > "$d/stdin-$n" ;;
esac
case " $* " in
  *" podman inspect "*) cat "$d/status" ;;
  *" tail -c "*) off=$(printf '%s\n' "$@" | grep '^+' | tr -d +); tail -c "+$off" "$d/remote-log" ;;
  *" list "*) cat "$d/list" 2>/dev/null ;;
esac
exit 0
`

func newSpritesTest(t *testing.T) (SpritesSandbox, string) {
	t.Helper()
	e, _ := newEngine(t)
	dir := t.TempDir()
	fly := filepath.Join(dir, "fly")
	if err := os.WriteFile(fly, []byte(fakeFly), 0o755); err != nil {
		t.Fatal(err)
	}
	e.Cfg.Repo = "Owner/Name"
	e.Cfg.Agent.Command = "no-such-agent-cli"
	e.Cfg.Sandbox.Kind = config.SandboxSprites
	e.Cfg.Sandbox.Image = "localhost/name-sandbox"
	e.Cfg.Sandbox.Env = []string{"CLAUDE_CODE_OAUTH_TOKEN"}
	e.Cfg.Sandbox.Sprites = config.Sprites{Org: "org", Fly: fly, CPUs: 8, RAM: 16}
	self := filepath.Join(dir, "claudeflow")
	if err := os.WriteFile(self, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSpritesSandbox(e, self)
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(SpriteImage{Sprite: "cf-owner-name-image-ab12", Checkpoint: "v3", Key: "k"})
	if err := os.WriteFile(s.imagePath(), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func flyCalls(t *testing.T, dir string) [][]string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, "calls"))
	var calls [][]string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if l != "" {
			calls = append(calls, strings.Split(l, "\t"))
		}
	}
	return calls
}

func hasCall(calls [][]string, want ...string) int {
	for i, c := range calls {
		line := " " + strings.Join(c, " ") + " "
		ok := true
		for _, w := range want {
			if !strings.Contains(line, " "+w+" ") {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// A run is forked from the sprite image, kept awake, and its container
// started there with the secrets passed by name: their values travel on
// stdin, never in a command line.
func TestSpritesLaunchForksTheImageAndPassesSecretsOnStdin(t *testing.T) {
	s, dir := newSpritesTest(t)
	t.Setenv("GH_TOKEN", "gh-secret-value")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth-secret-value")
	inbox := s.e.Store.InboxDir("build-7")
	r := state.Run{Kind: state.KindBuild, Ref: 7, Branch: "claude/7", Log: filepath.Join(s.e.Store.LogDir(), "build-7.log")}
	got, err := s.Launch(t.Context(), Launch{
		Run: r, Command: "no-such-agent-cli", Args: []string{"-p"},
		Env: runner.Env{"CLAUDEFLOW_INBOX": inbox}, Timeout: time.Hour,
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if !strings.HasPrefix(got.Sandbox, "cf-owner-name-run-build-7-") {
		t.Errorf("Sandbox = %q, want a run sprite of this repository", got.Sandbox)
	}
	calls := flyCalls(t, dir)
	if hasCall(calls, "fork", "cf-owner-name-image-ab12", "--checkpoint", "v3", "--name", got.Sandbox) < 0 {
		t.Errorf("no fork of the image in %v", calls)
	}
	if hasCall(calls, "config", "update", "-s", got.Sandbox, "--no-auto-idle") < 0 {
		t.Errorf("the run's sprite is not kept awake: %v", calls)
	}
	run := hasCall(calls, "exec", "-s", got.Sandbox, "--stdin", "podman", "run", "--env", "GH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "localhost/name-sandbox", "sandbox-run")
	if run < 0 {
		t.Fatalf("no podman run with the secrets passed by name in %v", calls)
	}
	for _, c := range calls {
		for _, a := range c {
			if strings.Contains(a, "secret-value") {
				t.Fatalf("a secret is in a command line: %v", c)
			}
		}
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin-"+strconv.Itoa(run)))
	for _, v := range []string{"gh-secret-value", "oauth-secret-value"} {
		if !strings.Contains(string(stdin), v) {
			t.Errorf("stdin of podman run lacks a secret: %q", stdin)
		}
	}
	if hasCall(calls, "mkdir", "-p", inbox+"/pending") < 0 {
		t.Errorf("the run's inbox is not made on its sprite: %v", calls)
	}
}

// Asking whether a run is alive pulls what it added to its transcript, from
// where the host's copy ends.
func TestSpritesAliveSyncsTheTranscript(t *testing.T) {
	s, dir := newSpritesTest(t)
	log := filepath.Join(t.TempDir(), "build-7.log")
	if err := os.WriteFile(log, []byte("prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "remote-log"), []byte("prompt\nturn one\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "status"), []byte("running\n"), 0o644)
	r := state.Run{Kind: state.KindBuild, Ref: 7, Log: log, Sandbox: "cf-owner-name-run-build-7-aa"}
	if !s.Alive(r) {
		t.Error("Alive = false for a running container")
	}
	if got, _ := os.ReadFile(log); string(got) != "prompt\nturn one\n" {
		t.Errorf("log = %q, want the sprite's", got)
	}
	_ = os.WriteFile(filepath.Join(dir, "status"), []byte("exited\n"), 0o644)
	if s.Alive(r) {
		t.Error("Alive = true for an exited container")
	}
	if got, _ := os.ReadFile(log); string(got) != "prompt\nturn one\n" {
		t.Errorf("log = %q after a second sync, want it unchanged", got)
	}
}

// Tidying removes this repository's run and image sprites that nothing
// names, and nothing else.
func TestSpritesTidyRemovesOnlyOrphans(t *testing.T) {
	s, dir := newSpritesTest(t)
	if err := s.e.Store.SaveRun(state.Run{Kind: state.KindBuild, Ref: 1, Sandbox: "cf-owner-name-run-build-1-aa00"}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "list"), []byte(strings.Join([]string{
		"cf-owner-name-run-build-1-aa00", "cf-owner-name-run-build-2-bb00",
		"cf-owner-name-image-ab12", "cf-owner-name-image-cd34",
		"cf-owner-other-run-build-3-cc00",
		// Another repository's, whose name starts with this one's.
		"cf-owner-name-run-build-run-build-4-dd00", "cf-owner-name-image-run-build-5-ee00",
	}, "\n")), 0o644)
	s.Tidy(t.Context())
	calls := flyCalls(t, dir)
	var destroyed []string
	for _, c := range calls {
		if len(c) > 3 && c[1] == "destroy" {
			destroyed = append(destroyed, c[4])
		}
	}
	sort.Strings(destroyed)
	want := "cf-owner-name-image-cd34 cf-owner-name-run-build-2-bb00"
	if strings.Join(destroyed, " ") != want {
		t.Errorf("destroyed %v, want %s", destroyed, want)
	}
}

// A run started in a container on this host, before the repository moved to
// sprites, is not looked for on a sprite.
func TestSpritesLeavesHostContainerRunsToTheContainerSandbox(t *testing.T) {
	s, dir := newSpritesTest(t)
	f := newFakeSandbox()
	s.host = f
	r := state.Run{Kind: state.KindBuild, Ref: 9, Sandbox: "claudeflow-owner-name-build-9"}
	f.alive[r.Sandbox] = true
	if !s.Alive(r) {
		t.Error("Alive = false for a live host container")
	}
	if err := s.Teardown(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if len(f.torn) != 1 {
		t.Errorf("torn = %v, want the host container torn down", f.torn)
	}
	if calls := flyCalls(t, dir); len(calls) != 0 {
		t.Errorf("fly was asked about a host container: %v", calls)
	}
}

// The transcript loop pulls a live sprite run's transcript between ticks,
// and asks nothing about runs parked on checks or still on this host.
func TestSpritesTranscriptLoopPullsLiveRuns(t *testing.T) {
	s, dir := newSpritesTest(t)
	log := filepath.Join(t.TempDir(), "build-7.log")
	_ = os.WriteFile(log, []byte("prompt\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "remote-log"), []byte("prompt\nturn one\n"), 0o644)
	for _, r := range []state.Run{
		{Kind: state.KindBuild, Ref: 7, Log: log, Sandbox: "cf-owner-name-run-build-7-aa00"},
		{Kind: state.KindBuild, Ref: 8, Log: log, Phase: state.PhaseAwaitingCI},
		{Kind: state.KindBuild, Ref: 9, Log: log, Sandbox: "claudeflow-owner-name-build-9"},
	} {
		if err := s.e.Store.SaveRun(r); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.SyncTranscripts(ctx, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := os.ReadFile(log); string(got) == "prompt\nturn one\n" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if got, _ := os.ReadFile(log); string(got) != "prompt\nturn one\n" {
		t.Fatalf("log = %q, want the sprite's", got)
	}
	for _, c := range flyCalls(t, dir) {
		if hasCall([][]string{c}, "-s", "cf-owner-name-run-build-7-aa00") < 0 {
			t.Errorf("fly asked about something other than the live run: %v", c)
		}
	}
}

// The data archive is whole: a file whose size is not a multiple of tar's
// block reads back to the end.
func TestTarDirIsComplete(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("x", 512*3+17)
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "sub", "dump"), []byte(body), 0o644)
	archive, err := tarDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	cmd := exec.Command("tar", "-xf", "-", "-C", out)
	cmd.Stdin = bytes.NewReader(archive)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, msg)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "sub", "dump")); string(got) != body {
		t.Errorf("read back %d bytes, want %d", len(got), len(body))
	}
}

// A run forked from a baked image starts from the bake, with slot 1's warm
// image store, and is sent neither claudeflow nor data the image carries.
func TestSpritesLaunchFromABakedImageSendsOnlyWhatChanged(t *testing.T) {
	s, dir := newSpritesTest(t)
	data := t.TempDir()
	_ = os.WriteFile(filepath.Join(data, "dump"), []byte("rows"), 0o644)
	raw, _ := json.Marshal(SpriteImage{Sprite: "cf-owner-name-image-ab12", Checkpoint: "v3", Key: "k",
		Commit: "abc123", At: time.Now(), Baked: "localhost/claudeflow-owner-name-baked", Data: data, Self: fileID(s.self)})
	if err := os.WriteFile(s.imagePath(), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	r := state.Run{Kind: state.KindBuild, Ref: 7, Slot: 3, Branch: "claude/7", Data: data,
		Log: filepath.Join(s.e.Store.LogDir(), "build-7.log")}
	got, err := s.Launch(t.Context(), Launch{Run: r, Command: "no-such-agent-cli", Timeout: time.Hour})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	calls := flyCalls(t, dir)
	if hasCall(calls, "podman", "run", "localhost/claudeflow-owner-name-baked") < 0 {
		t.Errorf("not started from the bake: %v", calls)
	}
	if !strings.Contains(fmt.Sprint(calls), "claudeflow-owner-name-store1:") {
		t.Errorf("not given slot 1's warm store: %v", calls)
	}
	for _, c := range calls {
		line := strings.Join(c, " ")
		if strings.Contains(line, " "+s.self+" 755") || strings.Contains(line, "tar -xf") {
			t.Errorf("sent what the image carries: %v", c)
		}
	}
	if got.Sandbox == "" {
		t.Error("no sprite recorded")
	}
}
