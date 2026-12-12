package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/bake"
	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/git"
	"github.com/Common-Pattern/claudeflow/internal/state"
	"github.com/Common-Pattern/claudeflow/internal/tick"
)

func baker(cfg config.Config, st *state.Store) bake.Baker { return tick.NewBaker(cfg, st, logf) }

// runBake is `claudeflow bake [now]`: report the current bake, or bake now.
func runBake(ctx context.Context, cfg config.Config, st *state.Store, args []string) error {
	if !cfg.Sandbox.Baking() {
		return errors.New("this project bakes no image: baking needs a container sandbox and sandbox.bake.every above zero")
	}
	b := baker(cfg, st)
	switch {
	case len(args) == 0:
		fmt.Println(bakeSummary(ctx, b, time.Now()))
		return nil
	case len(args) == 1 && args[0] == "now":
		r, err := bakeNow(ctx, cfg, b)
		if err != nil {
			return err
		}
		fmt.Printf("baked %s at %.12s in %s\n", b.Name, r.Commit, r.Took.Truncate(time.Second))
		return nil
	default:
		return errors.New("usage: claudeflow bake [now]")
	}
}

// bakeSummary is one line on the current bake, for status and bake.
func bakeSummary(ctx context.Context, b bake.Baker, now time.Time) string {
	r, err := b.Last()
	if err != nil {
		return "bake:    " + err.Error()
	}
	failed := ""
	if !r.FailedAt.IsZero() && r.FailedAt.After(r.At) {
		failed = fmt.Sprintf(" — the last attempt, %s ago, failed: %s", now.Sub(r.FailedAt).Truncate(time.Minute), r.Err)
	}
	if r.Image == "" {
		return "bake:    nothing baked yet; runs start from " + b.Base + failed
	}
	line := fmt.Sprintf("bake:    %s at %.12s, baked %s ago in %s", b.Name, r.Commit,
		now.Sub(r.At).Truncate(time.Minute), r.Took.Truncate(time.Second))
	if image, _ := b.Image(ctx); image == b.Base {
		// Why is the due reason that follows: a changed base or install hook.
		line += "; runs start from " + b.Base + " until the next bake"
	}
	if due, why := b.Due(ctx, now); due {
		line += "; due: " + why
	}
	return line + failed
}

// bakeNow fetches the integration branch and bakes it.
func bakeNow(ctx context.Context, cfg config.Config, b bake.Baker) (bake.Record, error) {
	if err := git.New(cfg.Paths.Root).Fetch(ctx); err != nil {
		// The last fetch is still a sound thing to bake; the run fetches the
		// rest.
		logf("bake: fetch before baking: %v", err)
	}
	r, err := b.Bake(ctx)
	if err != nil {
		return r, err
	}
	logf("bake: baked %s at %.12s in %s", b.Name, r.Commit, r.Took.Truncate(time.Second))
	return r, nil
}

// refreshBake keeps the baked image current for as long as serve runs.
//
// It runs beside the tick, as data preparation does: a bake installs every
// dependency the project has, and dispatch must not wait on it. Runs that
// start meanwhile use the bake that is current, or the sandbox image when
// there is none.
func refreshBake(ctx context.Context, cfg config.Config, st *state.Store) {
	b := baker(cfg, st)
	retry := min(cfg.Sandbox.Bake.Every/4, 30*time.Minute)
	repo := git.New(cfg.Paths.Root)
	for {
		// The watched files are compared against the branch as fetched.
		if err := repo.Fetch(ctx); err != nil && ctx.Err() == nil {
			logf("bake: fetch: %v", err)
		}
		r, _ := b.Last()
		recentFailure := !r.FailedAt.IsZero() && r.FailedAt.After(r.At) && time.Since(r.FailedAt) < retry
		if due, why := b.Due(ctx, time.Now()); due && !recentFailure {
			logf("bake: due: %s", why)
			if _, err := b.Bake(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				logf("bake: %v; runs keep the previous bake, retrying in %s", err, retry)
			} else if r, err := b.Last(); err == nil {
				logf("bake: baked %s at %.12s in %s", b.Name, r.Commit, r.Took.Truncate(time.Second))
			}
		} else {
			// Runs that ended since the last pass may have let go of an
			// older bake.
			b.Tidy(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

// runSprites is `claudeflow sprites [build]`: report the sprite image runs
// fork, or build a new one now.
func runSprites(ctx context.Context, cfg config.Config, st *state.Store, args []string) error {
	if cfg.Sandbox.Kind != config.SandboxSprites {
		return errors.New("this project's runs are not on sprites: sandbox.kind is " + cfg.Sandbox.Kind)
	}
	sb, ok := engine(cfg, st).Sandbox.(tick.SpritesSandbox)
	if !ok {
		return errors.New("no sprites sandbox")
	}
	switch {
	case len(args) == 0:
		img, ok := sb.Image()
		if !ok {
			fmt.Println("no sprite image yet; serve builds one, or run claudeflow sprites build")
		} else {
			fmt.Printf("%s@%s, built %s ago from %.12s in %s\n", img.Sprite, img.Checkpoint,
				time.Since(img.At).Truncate(time.Minute), img.Commit, img.Took.Truncate(time.Second))
		}
		if due, why, err := sb.ImageDue(ctx); err != nil {
			return err
		} else if due {
			fmt.Println("due: " + why)
		}
		return nil
	case len(args) == 1 && args[0] == "build":
		img, err := sb.BuildImage(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("built %s@%s in %s\n", img.Sprite, img.Checkpoint, img.Took.Truncate(time.Second))
		return nil
	default:
		return errors.New("usage: claudeflow sprites [build]")
	}
}
