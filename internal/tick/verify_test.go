package tick

import (
	"strings"
	"testing"

	"github.com/Common-Pattern/claudeflow/internal/state"
)

func TestRunsAreGivenTheWrappedCheck(t *testing.T) {
	e, _ := newEngine(t)
	e.Cfg.Hooks.Verify = "make lint && make test"
	env := e.runEnv(Start{Kind: state.KindBuild, Ref: 7}, state.Run{Kind: state.KindBuild, Ref: 7})
	if env["CLAUDEFLOW_VERIFY_COMMAND"] != "make lint && make test" {
		t.Errorf("CLAUDEFLOW_VERIFY_COMMAND = %q", env["CLAUDEFLOW_VERIFY_COMMAND"])
	}
	// The shell splits it unquoted, so it must be exactly two plain words.
	if f := strings.Fields(env["CLAUDEFLOW_VERIFY"]); len(f) != 2 || f[1] != "verify" || strings.Contains(f[0], "'") {
		t.Errorf("CLAUDEFLOW_VERIFY = %q", env["CLAUDEFLOW_VERIFY"])
	}
	if !strings.Contains(e.systemPrompt(state.KindBuild, []byte("skill")), "Running the full check") {
		t.Error("the system prompt does not explain exit code 75")
	}
	if strings.Contains(e.systemPrompt(state.KindPlan, []byte("skill")), "Running the full check") {
		t.Error("a run without a stack is told to run the check")
	}
}

func TestNoCheckIsNotWrapped(t *testing.T) {
	e, _ := newEngine(t)
	e.Cfg.Hooks.Verify = ""
	env := e.runEnv(Start{Kind: state.KindBuild, Ref: 7}, state.Run{Kind: state.KindBuild, Ref: 7})
	if env["CLAUDEFLOW_VERIFY"] != "" {
		t.Errorf("CLAUDEFLOW_VERIFY = %q for a project with no check", env["CLAUDEFLOW_VERIFY"])
	}
	if _, set := env["CLAUDEFLOW_VERIFY_COMMAND"]; set {
		t.Error("CLAUDEFLOW_VERIFY_COMMAND set for a project with no check")
	}
}
