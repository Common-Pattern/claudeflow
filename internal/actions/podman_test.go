package actions

import (
	"slices"
	"strings"
	"testing"

	"github.com/Common-Pattern/claudeflow/internal/config"
)

func TestFreeSlots(t *testing.T) {
	live := map[string]*runner{"a": {slot: 1, phase: "done"}}
	if got := freeSlots(map[int]bool{3: true}, live, 4); !slices.Equal(got, []int{2, 4}) {
		t.Errorf("free = %v, want 2 and 4: a done runner and a leftover container hold theirs", got)
	}
}

func TestLocalArgs(t *testing.T) {
	p := &Pool{Repo: "Acme/Tools", Cfg: config.Actions{Runner: config.ActionsPodman, Parallelism: 4,
		Limits: config.ContainerLimits{CPUs: 2, RAM: 10}}}
	args := strings.Join(p.localArgs(&runner{name: "n", slot: 2}, "/bin/cf"), " ")
	for _, want := range []string{
		"--memory=10g --memory-swap=10g", "CI_PARALLELISM=4", "--cpu-quota=200000", "cf-acme-tools-actions-store2:/var/lib/containers",
		"--env ACTIONS_RUNNER_INPUT_JITCONFIG ",
		"localhost/cf-acme-tools-runner /bin/cf actions-run /opt/actions-runner/run.sh",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q:\n%s", want, args)
		}
	}
}
