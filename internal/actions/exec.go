package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// FlyBin resolves the flyctl binary: the configured one, fly on PATH, or
// where Fly's installer puts it.
func FlyBin(configured string) string {
	if configured != "" {
		if strings.HasPrefix(configured, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				return filepath.Join(home, configured[2:])
			}
		}
		return configured
	}
	if p, err := exec.LookPath("fly"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".fly", "bin", "fly")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "fly"
}

// fly runs `fly sprites <sub> -o <org> args...`. The organization goes right
// after the subcommand: after exec's `--` it would be part of the command.
func (p *Pool) fly(ctx context.Context, stdin []byte, sub string, args ...string) (string, error) {
	full := append([]string{"sprites", sub, "-o", p.Cfg.Sprites.Org}, args...)
	return command(ctx, stdin, []string{"FLY_NO_PROMPT=1"}, p.flyBin(), full...)
}

func (p *Pool) flyBin() string {
	if p.Fly != "" {
		return p.Fly
	}
	return FlyBin(p.Cfg.Sprites.Fly)
}

// sprites lists the organization's sprites whose names start with prefix.
func (p *Pool) sprites(ctx context.Context, prefix string) ([]string, error) {
	out, err := p.fly(ctx, nil, "list", "-q", "--prefix", prefix)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, prefix) {
			names = append(names, l)
		}
	}
	return names, nil
}

func (p *Pool) destroy(ctx context.Context, name string) error {
	_, err := p.fly(ctx, nil, "destroy", name, "-y")
	return err
}

// checkpoint takes a checkpoint of a sprite and returns its id.
func (p *Pool) checkpoint(ctx context.Context, name, comment string) (string, error) {
	out, err := p.fly(ctx, nil, "checkpoint", "create", "-s", name, "--comment", comment, "--json")
	if err != nil {
		return "", err
	}
	var cp struct {
		Checkpoint string `json:"checkpoint"`
	}
	if err := json.Unmarshal([]byte(out), &cp); err != nil || cp.Checkpoint == "" {
		return "", fmt.Errorf("checkpoint of %s: unexpected reply %q", name, strings.TrimSpace(out))
	}
	return cp.Checkpoint, nil
}

func (p *Pool) gh(ctx context.Context, args ...string) (string, error) {
	bin := p.GH
	if bin == "" {
		bin = "gh"
	}
	return command(ctx, nil, nil, bin, args...)
}
