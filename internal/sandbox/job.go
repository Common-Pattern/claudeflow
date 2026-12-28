package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// RunJob is what an Actions runner container runs: it readies the nested
// podman as a run's sandbox does, then runs args, the runner, and returns its
// exit code.
func RunJob(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("no runner command")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	note := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "claudeflow: "+format+"\n", a...) }
	cleanNestedEngine(ctx, note)
	// Images are kept for the next job, but not for ever.
	if _, err := podman(ctx, "image", "prune", "--force", "--filter", "until=168h"); err != nil {
		note("pruning old images: %v", err)
	}
	serveAPI(ctx, note)
	checks := &Healthchecks{Podman: podman, Every: time.Second}
	go checks.Run(ctx)

	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}
