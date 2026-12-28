package actions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Common-Pattern/claudeflow/internal/config"
	sandboximage "github.com/Common-Pattern/claudeflow/sandbox"
)

// With actions.runner podman, a job runs in a container on this host rather
// than on a sprite. As in an agent's sandbox, the job's own containers run on
// a podman nested in that one, so two jobs never see each other's names,
// ports or networks, nor the host's.
//
// The container is new for every job. What is kept is a slot's two volumes,
// the nested podman's images and the runner's work directory, so that a job
// finds the images, package store and tool cache the slot's last job left.
// Containers, volumes and networks in the nested podman are removed before
// each job, and actions/checkout cleans the checkout. There are actions.max
// slots, and a slot has one runner at a time.

const (
	labelRunnerRepo = "claudeflow.actions.repo"
	labelRunnerSlot = "claudeflow.actions.slot"
	labelRunnerKey  = "claudeflow.actions.key"
	// localWatchEvery is how often a runner container is looked at.
	localWatchEvery = 3 * time.Second
	// localImageAge is how old the runner image may get. GitHub turns away
	// runners that fall too far behind its latest release.
	localImageAge = 7 * 24 * time.Hour
)

// local reports whether jobs run in containers on this host.
func (p *Pool) local() bool { return p.Cfg.Runner == config.ActionsPodman }

func (p *Pool) podman(ctx context.Context, args ...string) (string, error) {
	return command(ctx, nil, nil, "podman", args...)
}

// localImage is the repository's runner image.
func (p *Pool) localImage() string { return "localhost/" + p.prefix() + "-runner" }

func localKey() string {
	return hash(string(sandboximage.Containerfile), string(sandboximage.RunnerContainerfile))
}

// localDue reports whether the runner image needs building, and why. have is
// whether there is one that jobs can use meanwhile.
func (p *Pool) localDue(ctx context.Context, now time.Time) (why string, have bool) {
	out, err := p.podman(ctx, "image", "inspect", "--format",
		`{{index .Labels "`+labelRunnerKey+`"}} {{.Created.Unix}}`, p.localImage())
	fields := strings.Fields(out)
	if err != nil || len(fields) != 2 {
		return "no runner image yet", false
	}
	if fields[0] != localKey() {
		return "the runner image's Containerfile changed", true
	}
	created, _ := strconv.ParseInt(fields[1], 10, 64)
	if now.Sub(time.Unix(created, 0)) >= localImageAge {
		return fmt.Sprintf("older than %s", localImageAge), true
	}
	return "", true
}

func (p *Pool) localKeyIs(ctx context.Context, key string) bool {
	out, err := p.podman(ctx, "image", "inspect", "--format", `{{index .Labels "`+labelRunnerKey+`"}}`, p.localImage())
	return err == nil && strings.TrimSpace(out) == key
}

// BuildLocal builds the repository's runner image, on a sandbox image of its
// own built from the Containerfile in this claudeflow.
func (p *Pool) BuildLocal(ctx context.Context) error {
	unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()
	started := time.Now()
	p.logf("actions: building the runner image %s", p.localImage())
	// An image that is only old is built from nothing, for current packages
	// and the current runner; one whose Containerfile changed reuses layers.
	_, have := p.localDue(ctx, started)
	fresh := have && p.localKeyIs(ctx, localKey())
	dir, err := os.MkdirTemp("", "claudeflow-runner-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	base := p.localImage() + "-base"
	// The base is named for the repository, not claudeflow-sandbox, which
	// belongs to whoever built it on this host.
	runner := strings.Replace(string(sandboximage.RunnerContainerfile), "FROM "+sandboximage.Tag+"\n", "FROM "+base+"\n", 1)
	var log string
	for _, b := range []struct{ tag, file string }{
		{base, string(sandboximage.Containerfile)},
		{p.localImage(), runner},
	} {
		file := filepath.Join(dir, "Containerfile")
		if err := os.WriteFile(file, []byte(b.file), 0o644); err != nil {
			return err
		}
		args := append([]string{"build"}, p.Cfg.Limits.Args()...)
		args = append(args, "--label", labelRunnerKey+"="+localKey(), "-t", b.tag, "-f", file)
		if b.tag == base {
			args = append(args, "--pull=newer")
		} else {
			args = append(args, "--pull=never")
		}
		if fresh {
			args = append(args, "--no-cache")
		}
		out, err := p.podman(ctx, append(args, dir)...)
		log += out
		p.writeLog("runner-image.log", log)
		if err != nil {
			return fmt.Errorf("%w (see %s)", err, filepath.Join(p.Dir, "runner-image.log"))
		}
	}
	p.logf("actions: built the runner image in %s", time.Since(started).Truncate(time.Second))
	return nil
}

// localImages keeps the runner image current. Jobs use the one there is until
// the next is built.
func (p *Pool) localImages(ctx context.Context) {
	var failed time.Time
	for {
		if why, _ := p.localDue(ctx, time.Now()); why != "" && time.Since(failed) > imageRetry {
			p.logf("actions: runner image due: %s", why)
			if err := p.BuildLocal(ctx); err != nil && ctx.Err() == nil {
				p.logf("actions: building the runner image: %v; retrying in %s", err, imageRetry)
				failed = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(imagesEvery):
		}
	}
}

// containers lists this repository's runner containers, running or not.
func (p *Pool) containers(ctx context.Context) ([]string, error) {
	out, err := p.podman(ctx, "ps", "--all", "--filter", "label="+labelRunnerRepo+"="+p.Repo, "--format", "{{.Names}}")
	return strings.Fields(out), err
}

// takenSlots are the slots a container holds, an earlier serve's included.
func (p *Pool) takenSlots(ctx context.Context) (map[int]bool, error) {
	out, err := p.podman(ctx, "ps", "--all", "--filter", "label="+labelRunnerRepo+"="+p.Repo,
		"--format", `{{index .Labels "`+labelRunnerSlot+`"}}`)
	if err != nil {
		return nil, err
	}
	taken := map[int]bool{}
	for _, f := range strings.Fields(out) {
		if n, err := strconv.Atoi(f); err == nil {
			taken[n] = true
		}
	}
	return taken, nil
}

// freeSlots are the slots from 1 to most that neither a container nor a live
// runner holds. A runner whose job is done holds its slot until its container
// is gone.
func freeSlots(taken map[int]bool, live map[string]*runner, most int) []int {
	held := map[int]bool{}
	for _, r := range live {
		held[r.slot] = true
	}
	var free []int
	for n := 1; n <= most; n++ {
		if !taken[n] && !held[n] {
			free = append(free, n)
		}
	}
	return free
}

func (p *Pool) reconcileLocal(ctx context.Context) {
	if _, have := p.localDue(ctx, time.Now()); !have {
		p.waitingFor("the runner image is not built yet; jobs wait for it")
		return
	}
	p.waitingFor("")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live == nil {
		p.live = map[string]*runner{}
	}
	n := toStart(p.live, p.inherited, p.wanted, p.Cfg.Max)
	if n <= 0 {
		return
	}
	// Read under the lock: a runner leaves p.live only once its container is
	// gone, so a slot is never seen free while either still has it.
	taken, err := p.takenSlots(ctx)
	if err != nil {
		return
	}
	for _, slot := range freeSlots(taken, p.live, p.Cfg.Max) {
		if n--; n < 0 {
			return
		}
		r := &runner{name: p.jobPrefix() + randHex(4), started: time.Now(), phase: "starting", slot: slot}
		p.live[r.name] = r
		p.logf("actions: %s: starting for a job assigned to the scale set, in slot %d", r.name, slot)
		go p.runLocal(ctx, r)
	}
}

// localArgs is the podman command line that starts a runner. See
// sandbox.Podman.RunArgs for why it is privileged and the container's root.
func (p *Pool) localArgs(r *runner, self string) []string {
	args := []string{
		"run", "--detach", "--name", r.name,
		"--label", labelRunnerRepo + "=" + p.Repo,
		"--label", labelRunnerSlot + "=" + strconv.Itoa(r.slot),
		"--init", "--pids-limit=-1", "--user", "0:0", "--privileged",
		"--volume", self + ":" + self + ":ro",
		"--volume", fmt.Sprintf("%s-actions-store%d:/var/lib/containers", p.prefix(), r.slot),
		"--volume", fmt.Sprintf("%s-actions-work%d:/opt/actions-runner/_work", p.prefix(), r.slot),
		"--env", "RUNNER_ALLOW_RUNASROOT=1",
		"--env", "HOME=/root",
		// By name: the value is in no command line.
		"--env", "ACTIONS_RUNNER_INPUT_JITCONFIG",
	}
	if p.Cfg.Parallelism > 0 {
		args = append(args, "--env", "CI_PARALLELISM="+strconv.Itoa(p.Cfg.Parallelism))
	}
	args = append(args, p.Cfg.Limits.Args()...)
	return append(args, p.localImage(), self, "actions-run", "/opt/actions-runner/run.sh")
}

// runLocal is one runner's life in a container: register, run one job, remove.
func (p *Pool) runLocal(ctx context.Context, r *runner) {
	defer p.finish(ctx, r)
	self, err := os.Executable()
	if err != nil {
		p.logf("actions: %s: %v", r.name, err)
		return
	}
	jit, err := p.jitConfig(ctx, r.name)
	if err != nil {
		p.logf("actions: %s: %v", r.name, err)
		return
	}
	if _, err := command(ctx, nil, []string{"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jit}, "podman",
		p.localArgs(r, self)...); err != nil {
		p.logf("actions: %s: starting the runner: %v", r.name, err)
		return
	}
	p.setPhase(r, "waiting")
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(localWatchEvery):
		}
		out, err := p.podman(ctx, "container", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}", r.name)
		if ctx.Err() != nil {
			return
		}
		state, rest, _ := strings.Cut(strings.TrimSpace(out), " ")
		switch {
		case err != nil && strings.Contains(err.Error(), "no such container"):
			p.logf("actions: %s: its container is gone", r.name)
			return
		case err != nil:
			p.logf("actions: %s: reading the runner's state: %v", r.name, err)
		case state == "exited" || state == "stopped":
			p.logf("actions: %s: runner finished (exit code, out of memory: %s) after %s", r.name, rest, time.Since(r.started).Truncate(time.Second))
			p.collectLocal(ctx, r)
			return
		}
		p.mu.Lock()
		idle := r.phase == "waiting"
		p.mu.Unlock()
		if idle && time.Since(r.started) > p.Cfg.Idle && p.retire(ctx, r.name) {
			p.logf("actions: %s: took no job in %s; retired", r.name, p.Cfg.Idle)
			p.collectLocal(ctx, r)
			return
		}
		if time.Since(r.started) > maxJob {
			p.logf("actions: %s: over %s; giving up on it", r.name, maxJob)
			return
		}
	}
}

// collectLocal keeps the runner's output.
func (p *Pool) collectLocal(ctx context.Context, r *runner) {
	out, err := command(ctx, nil, nil, "sh", "-c", `exec podman logs "$1" 2>&1`, "_", r.name)
	if err != nil {
		return
	}
	dir := filepath.Join(p.Dir, "runners")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, r.name+".log"), []byte(out), 0o644)
}

func (p *Pool) localSummary(ctx context.Context, now time.Time) []string {
	line := "runner image: " + p.localImage()
	if why, _ := p.localDue(ctx, now); why != "" {
		line = "runner image: " + why + "; serve builds it"
	}
	lines := []string{line}
	if names, err := p.containers(ctx); err == nil {
		lines = append(lines, fmt.Sprintf("runners: %d container(s) on this host, of at most %d", len(names), p.Cfg.Max))
	}
	return lines
}
