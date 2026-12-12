package doctor

import (
	"context"

	"github.com/Common-Pattern/claudeflow/internal/actions"
)

// checkActions reports whether this host can make the repository's runners:
// flyctl is installed, logged in, and can list sprites in the configured
// organization. Without that, the repository's self-hosted jobs queue and
// nothing takes them.
func checkActions(ctx context.Context, o Options) Result {
	const name = "actions runners"
	fly := actions.FlyBin(o.Cfg.Actions.Sprites.Fly)
	if _, err := o.look()(fly); err != nil {
		return Result{name, Fail, "flyctl not found",
			"install it (curl -L https://fly.io/install.sh | sh) or set actions.sprites.fly"}
	}
	org := o.Cfg.Actions.Sprites.Org
	if out, err := o.run()(ctx, fly, "sprites", "list", "-o", org, "-q"); err != nil {
		return Result{name, Fail, "cannot list sprites in " + org + ": " + firstLine(out),
			"log in with fly auth login, as an account in the " + org + " organization"}
	}
	return Result{name, OK, "sprites in " + org + " via " + fly, ""}
}
