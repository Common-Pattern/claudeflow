package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/actions"
	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/git"
)

// runActions is `claudeflow actions [serve | base | bake]`.
func runActions(ctx context.Context, cfg config.Config, src configSource, args []string) error {
	if !cfg.Actions.Enabled() {
		return errors.New("this project runs no Actions jobs: set actions.runner in its configuration")
	}
	p := actions.New(cfg, logf)
	if cfg.Actions.Runner == config.ActionsPodman && len(args) == 1 {
		switch args[0] {
		case "base":
			return p.BuildLocal(ctx)
		case "bake":
			return errors.New("actions.runner podman has no bake: its runners keep their caches between jobs")
		}
	}
	switch {
	case len(args) == 0:
		for _, l := range p.Summary(ctx, time.Now()) {
			fmt.Println(l)
		}
		return nil
	case len(args) == 1 && args[0] == "serve":
		return serveActions(ctx, p, src)
	case len(args) == 1 && args[0] == "base":
		_, err := p.BuildBase(ctx)
		return err
	case len(args) == 1 && args[0] == "bake":
		if err := git.New(cfg.Paths.Root).Fetch(ctx); err != nil {
			return err
		}
		if due, why := p.BaseDue(); due {
			logf("actions: %s; building it first", why)
			if _, err := p.BuildBase(ctx); err != nil {
				return err
			}
		}
		_, err := p.Bake(ctx)
		return err
	default:
		return errors.New("usage: claudeflow actions [serve | base | bake]")
	}
}

// startPool serves p until the returned stop is called, which waits a
// little for it to let go of its scale-set session, so that the serve that
// follows can listen at once rather than wait for the session to lapse.
func startPool(ctx context.Context, p *actions.Pool) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { p.Serve(ctx); close(done) }()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	}
}

// serveActions runs the repository's Actions jobs and nothing else, for a
// repository whose issues claudeflow does not work. Like serve, it restarts
// to apply a configuration changed on the integration branch.
func serveActions(ctx context.Context, p *actions.Pool, src configSource) error {
	if src.Note != "" {
		logf("config: %s", src.Note)
	}
	logf("config: %s", src)
	defer startPool(ctx, p)()
	var refused []byte
	for {
		select {
		case <-ctx.Done():
			logf("shutting down; live runners are left to finish their jobs")
			return nil
		case <-time.After(time.Minute):
		}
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
			logf("config: %s changed; restarting to apply it, live runners are left to finish", src)
			return errRestart
		}
	}
}
