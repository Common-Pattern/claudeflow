package doctor

import (
	"context"

	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/hostlogin"
	"github.com/Common-Pattern/claudeflow/internal/sprites"
)

// checkActions reports whether this host can make the repository's runners:
// flyctl is installed, logged in, and can list sprites in the configured
// organization. Without that, the repository's self-hosted jobs queue and
// nothing takes them.
func checkActions(ctx context.Context, o Options) Result {
	const name = "actions runners"
	if o.Cfg.Actions.Runner == config.ActionsPodman {
		if _, err := o.look()("podman"); err != nil {
			return Result{name, Fail, "podman not found", "install podman: actions.runner is podman"}
		}
		return Result{name, OK, "containers on this host", ""}
	}
	fly := sprites.FlyBin(o.Cfg.Actions.Sprites.Fly)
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

// checkSandboxSprites reports whether this host can make the sprites runs
// happen on.
func checkSandboxSprites(ctx context.Context, o Options) Result {
	const name = "sandbox sprites"
	fly := sprites.FlyBin(o.Cfg.Sandbox.Sprites.Fly)
	if _, err := o.look()(fly); err != nil {
		return Result{name, Fail, "flyctl not found",
			"install it (curl -L https://fly.io/install.sh | sh) or set sandbox.sprites.fly"}
	}
	org := o.Cfg.Sandbox.Sprites.Org
	if out, err := o.run()(ctx, fly, "sprites", "list", "-o", org, "-q"); err != nil {
		return Result{name, Fail, "cannot list sprites in " + org + ": " + firstLine(out),
			"log in with fly auth login, as an account in the " + org + " organization"}
	}
	return Result{name, OK, "runs on sprites in " + org, ""}
}

// checkSpritesCredentials reports whether the agent CLI on a sprite has a
// credential. A sprite has none of this host's files, so its login must be
// passed by name.
func checkSpritesCredentials(o Options) Result {
	const name = "sandbox credentials"
	if n := hostlogin.Passed(o.Cfg.Sandbox.Env); n != "" {
		return Result{name, OK, "passing " + n, ""}
	}
	return Result{name, Warn, "nothing passed by name gives the agent CLI on a sprite a credential",
		"run claude setup-token, give claudeflow CLAUDE_CODE_OAUTH_TOKEN (an EnvironmentFile in its unit), and list it in sandbox.env"}
}
