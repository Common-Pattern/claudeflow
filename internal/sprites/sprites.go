// Package sprites drives Fly Sprites through flyctl, for the parts of
// claudeflow that run a repository's work on them: its Actions runners and its
// agent runs.
//
// Everything here works on one Fly organization and on sprites whose names the
// caller chooses. Callers name every sprite for the repository it belongs to,
// so that a repository's claudeflow only ever touches its own.
package sprites

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The base setup, run as root in a fresh sprite created with --init systemd:
// podman with the Sprites 2 workarounds, and the Actions runner unless
// SKIP_RUNNER is set. NftNoFib is the nft wrapper the setup installs, which a
// container that runs its own podman on a sprite needs mounted too.
var (
	//go:embed files/setup.sh
	SetupScript []byte
	//go:embed files/nft-nofib
	NftNoFib []byte
)

// NftNoFibPath is where the setup installs NftNoFib on the sprite.
const NftNoFibPath = "/usr/local/sbin/nft-nofib"

// Client runs flyctl against one organization.
type Client struct {
	// Bin is flyctl; empty means FlyBin("").
	Bin string
	Org string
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

func (c Client) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return FlyBin("")
}

// Run runs `fly sprites <sub> -o <org> args...` and returns its standard
// output. The organization goes right after the subcommand: after exec's `--`
// it would be part of the command. A failure carries the last line flyctl
// printed.
func (c Client) Run(ctx context.Context, stdin io.Reader, sub string, args ...string) (string, error) {
	full := append([]string{"sprites", sub, "-o", c.Org}, args...)
	cmd := exec.CommandContext(ctx, c.bin(), full...)
	cmd.Env = append(os.Environ(), "FLY_NO_PROMPT=1")
	cmd.Stdin = stdin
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
		return stdout.String(), fmt.Errorf("fly sprites %s %s: %s", sub, strings.Join(args[:min(len(args), 1)], " "), msg)
	}
	return stdout.String(), nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// Exec runs a command in a sprite, feeding it stdin when that is not nil.
// No argument may be empty: the Sprites API refuses one.
func (c Client) Exec(ctx context.Context, stdin io.Reader, sprite string, command ...string) (string, error) {
	args := []string{"-s", sprite}
	if stdin != nil {
		args = append(args, "--stdin")
	}
	return c.Run(ctx, stdin, "exec", append(append(args, "--"), command...)...)
}

// Send copies a local file into a sprite at path, as root with mode, through
// exec's stdin: `fly sprites file push` refuses files above a few megabytes.
func (c Client) Send(ctx context.Context, sprite, local, path, mode string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.SendReader(ctx, sprite, f, path, mode)
}

// SendReader copies what r holds into a sprite at path, as root with mode.
func (c Client) SendReader(ctx context.Context, sprite string, r io.Reader, path, mode string) error {
	_, err := c.Exec(ctx, r, sprite, "sudo", "sh", "-c",
		`mkdir -p "$(dirname "$1")" && cat > "$1.part" && chmod "$2" "$1.part" && mv "$1.part" "$1"`, "_", path, mode)
	return err
}

// Fork makes sprite name from a checkpoint of src.
func (c Client) Fork(ctx context.Context, src, checkpoint, name string) error {
	_, err := c.Run(ctx, nil, "fork", src, "--checkpoint", checkpoint, "--name", name)
	return err
}

// Create makes a fresh sprite with systemd as its init.
func (c Client) Create(ctx context.Context, name string, cpus, ramGB int) error {
	_, err := c.Run(ctx, nil, "create", name, "--init", "systemd", "--skip-console",
		"--max-cpus", fmt.Sprint(cpus), "--max-ram-gb", fmt.Sprint(ramGB))
	return err
}

// KeepAwake holds a sprite awake for d (at most an hour), or releases the hold
// when d is empty.
func (c Client) KeepAwake(ctx context.Context, name, d string) error {
	if d == "" {
		_, err := c.Run(ctx, nil, "keep-awake", name, "--release")
		return err
	}
	_, err := c.Run(ctx, nil, "keep-awake", name, "--for", d)
	return err
}

// NoAutoIdle keeps a sprite running however long it is idle, until it is
// destroyed: a sprite otherwise stops after half a minute without activity,
// and nothing a process inside it does counts.
func (c Client) NoAutoIdle(ctx context.Context, name string) error {
	_, err := c.Run(ctx, nil, "config", "update", "-s", name, "--no-auto-idle")
	return err
}

// Destroy removes a sprite.
func (c Client) Destroy(ctx context.Context, name string) error {
	_, err := c.Run(ctx, nil, "destroy", name, "-y")
	return err
}

// NotFound reports whether err says the sprite does not exist.
func NotFound(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not found")
}

// List returns the organization's sprites whose names start with prefix.
func (c Client) List(ctx context.Context, prefix string) ([]string, error) {
	out, err := c.Run(ctx, nil, "list", "-q", "--prefix", prefix)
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

// Checkpoint takes a checkpoint of a sprite and returns its id.
func (c Client) Checkpoint(ctx context.Context, name, comment string) (string, error) {
	out, err := c.Run(ctx, nil, "checkpoint", "create", "-s", name, "--comment", comment, "--json")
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

// Setup runs the base setup in a fresh sprite, returning what it printed.
// skipRunner leaves out the Actions runner.
func (c Client) Setup(ctx context.Context, name string, skipRunner bool) (string, error) {
	for file, body := range map[string][]byte{"setup.sh": SetupScript, "nft-nofib": NftNoFib} {
		if err := c.SendReader(ctx, name, bytes.NewReader(body), "/var/tmp/sprite-base/"+file, "755"); err != nil {
			return "", err
		}
	}
	env := "SKIP_RUNNER="
	if skipRunner {
		env = "SKIP_RUNNER=1"
	}
	out, err := c.Exec(ctx, nil, name, "sudo", "env", env, "bash", "-c", "bash /var/tmp/sprite-base/setup.sh 2>&1; s=$?; rm -rf /var/tmp/sprite-base; exit $s")
	return out, err
}

// Prefix is the start of every sprite name for repo ("owner/name"):
// cf-<owner>-<name>, lowercased, with anything else made a hyphen.
func Prefix(repo string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(repo) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 40 {
		s = s[:40]
	}
	return "cf-" + s
}
