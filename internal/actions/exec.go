package actions

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Common-Pattern/claudeflow/internal/sprites"
)

// command runs name with args, feeding it stdin, and returns its standard
// output. A failure carries the last line of what it printed to standard error.
func command(ctx context.Context, stdin []byte, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := lastLine(stderr.String())
		if msg == "" {
			msg = lastLine(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		sub := strings.Join(args[:min(len(args), 2)], " ")
		return stdout.String(), fmt.Errorf("%s %s: %s", filepath.Base(name), sub, msg)
	}
	return stdout.String(), nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// client is the repository's flyctl client.
func (p *Pool) client() sprites.Client {
	bin := p.Fly
	if bin == "" {
		bin = sprites.FlyBin(p.Cfg.Sprites.Fly)
	}
	return sprites.Client{Bin: bin, Org: p.Cfg.Sprites.Org}
}

// fly runs `fly sprites <sub> -o <org> args...`.
func (p *Pool) fly(ctx context.Context, stdin []byte, sub string, args ...string) (string, error) {
	var r io.Reader
	if stdin != nil {
		r = bytes.NewReader(stdin)
	}
	return p.client().Run(ctx, r, sub, args...)
}

// sprites lists the organization's sprites whose names start with prefix.
func (p *Pool) sprites(ctx context.Context, prefix string) ([]string, error) {
	return p.client().List(ctx, prefix)
}

// machines lists the sprites or containers runners were started in.
func (p *Pool) machines(ctx context.Context) ([]string, error) {
	if p.local() {
		return p.containers(ctx)
	}
	return p.sprites(ctx, p.jobPrefix())
}

func (p *Pool) destroy(ctx context.Context, name string) error {
	if p.local() {
		_, err := p.podman(ctx, "rm", "--force", "--ignore", "--time", "0", "--volumes", name)
		return err
	}
	return p.client().Destroy(ctx, name)
}

// checkpoint takes a checkpoint of a sprite and returns its id.
func (p *Pool) checkpoint(ctx context.Context, name, comment string) (string, error) {
	return p.client().Checkpoint(ctx, name, comment)
}

func (p *Pool) gh(ctx context.Context, args ...string) (string, error) {
	bin := p.GH
	if bin == "" {
		bin = "gh"
	}
	return command(ctx, nil, nil, bin, args...)
}
