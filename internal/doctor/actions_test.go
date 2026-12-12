package doctor

import (
	"context"
	"testing"

	"github.com/Common-Pattern/claudeflow/internal/config"
)

// A repository that only has its Actions jobs run needs no agent and no
// Compose stack on this host, so neither is checked; the fly login is.
func TestActionsOnlySkipsAgentAndCompose(t *testing.T) {
	f, cfg := healthy(t)
	cfg.User, cfg.Compose.File = "", ""
	cfg.Actions.Runner, cfg.Actions.Sprites.Org = config.ActionsSprites, "acme-sprites"
	f.missing["claude"] = true
	r := Run(context.Background(), f.options(cfg, true))
	if got := find(r, "actions runners"); got.Status != OK {
		t.Errorf("actions runners = %+v", got)
	}
	for _, name := range []string{"agent cli", "compose", "compose file"} {
		if got := find(r, name); got.Status != "missing" {
			t.Errorf("%s was checked: %+v", name, got)
		}
	}
}

func TestActionsWithoutFlyLoginFails(t *testing.T) {
	f, cfg := healthy(t)
	cfg.Actions.Runner, cfg.Actions.Sprites.Org = config.ActionsSprites, "acme-sprites"
	cfg.Actions.Sprites.Fly = "/opt/fly"
	f.fails["/opt/fly sprites list"] = true
	if got := find(Run(context.Background(), f.options(cfg, true)), "actions runners"); got.Status != Fail {
		t.Errorf("actions runners = %+v, want a failure", got)
	}
}
