// Package actions runs a repository's GitHub Actions jobs, each on a fresh Fly
// Sprite or in a fresh container on this host (see podman.go), for that
// repository alone.
//
// claudeflow is per repository, and so is this. The runners are registered on
// the repository through gh's own login, so they can take its jobs and no
// other repository's; the sprites are named for it, forked from its own runner
// base or its own bake, and only this repository's claudeflow ever touches
// them. Two repositories served from one host share nothing here but the Fly
// organization.
//
// This host keeps every long-lived credential. A sprite gets only a single-use
// runner configuration, through stdin, and is destroyed when its one job ends.
package actions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/Common-Pattern/claudeflow/internal/config"
	"github.com/Common-Pattern/claudeflow/internal/git"
	"github.com/Common-Pattern/claudeflow/internal/sprites"
)

// Timings. Reconcile is how often runners are checked against the jobs
// assigned to the scale set between messages, and reap how often orphaned
// sprites are looked for.
const (
	reconcileEvery = 15 * time.Second
	reapEvery      = 20 * time.Second
	watchEvery     = 30 * time.Second
	maxJob         = 6 * time.Hour // GitHub's own limit on a job
	imagesEvery    = 10 * time.Minute
	imageRetry     = 30 * time.Minute
)

// Pool runs one repository's jobs.
type Pool struct {
	// Repo is "owner/name".
	Repo string
	Cfg  config.Actions
	// Root is the repository's checkout, which a bake archives the
	// integration branch from.
	Root string
	// Branch is the integration branch, the only one ever baked.
	Branch string
	// Dir holds the image records and runner logs.
	Dir string
	// GH and Fly are the binaries; empty means gh on PATH and FlyBin.
	GH, Fly string
	Log     func(format string, args ...any)

	mu   sync.Mutex
	live map[string]*runner
	// ss is the scale set client and ssID the repository's scale set, once
	// the listener has found it.
	ss   *scaleset.Client
	ssID int
	// wanted is how many jobs the scale set last said were assigned to it.
	wanted int
	// inherited is how many runners an earlier serve started are busy with
	// jobs of the scale set: they count against wanted until they finish.
	inherited int
	// waiting is why runners cannot start now, said once.
	waiting string
	// done remembers runners that just finished: the sprite list takes a
	// moment to stop listing a destroyed sprite, and reap must not take it
	// for an orphan meanwhile.
	done map[string]time.Time
}

// New returns the pool for a configuration.
func New(cfg config.Config, log func(string, ...any)) *Pool {
	return &Pool{
		Repo: cfg.Repo, Cfg: cfg.Actions, Root: cfg.Paths.Root, Branch: cfg.Branches.Integration,
		Dir: filepath.Join(cfg.Paths.State, "actions"), Log: log,
	}
}

type runner struct {
	name    string
	started time.Time
	// phase is starting, waiting, running or done.
	phase string
	// slot is which of this host's caches a container runner has; 0 on
	// sprites.
	slot int
}

func (p *Pool) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(format, args...)
	}
}

// name is the repository's name, as the runner names its work directory.
func (p *Pool) name() string { _, n, _ := strings.Cut(p.Repo, "/"); return n }

// prefix starts the name of every sprite this repository's claudeflow makes,
// and nothing else's: cf-<owner>-<name>.
func (p *Pool) prefix() string { return sprites.Prefix(p.Repo) }

func (p *Pool) jobPrefix() string { return p.prefix() + "-job-" }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Serve runs the repository's jobs until ctx ends. Runners live when it ends
// are left running; the next Serve reaps them once their jobs finish.
func (p *Pool) Serve(ctx context.Context) {
	where := p.Cfg.Sprites.Org + " sprites"
	images := p.images
	if p.local() {
		where, images = "this host's podman", p.localImages
	}
	p.logf("actions: running %s jobs labelled [%s] on %s (at most %d at once)",
		p.Repo, strings.Join(p.Cfg.Labels, " "), where, p.Cfg.Max)
	go images(ctx)
	go p.every(ctx, reapEvery, p.reap)
	go p.every(ctx, reconcileEvery, p.reconcile)
	failed := ""
	for {
		err := p.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		// Said once per distinct reason, not every retry.
		if err != nil && err.Error() != failed {
			p.logf("actions: %v; listening again in %s", err, retryListen)
			failed = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryListen):
		}
	}
}

// every runs f every interval until ctx ends.
func (p *Pool) every(ctx context.Context, interval time.Duration, f func(context.Context)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		f(ctx)
	}
}

// images keeps the runner base and the bake current.
func (p *Pool) images(ctx context.Context) {
	var baseFailed, bakeFailed time.Time
	repo := git.New(p.Root)
	p.tidyImages(ctx)
	for {
		if due, why := p.BaseDue(); due && time.Since(baseFailed) > imageRetry {
			p.logf("actions: runner base due: %s", why)
			if _, err := p.BuildBase(ctx); err != nil && ctx.Err() == nil {
				p.logf("actions: building the runner base: %v; retrying in %s", err, imageRetry)
				baseFailed = time.Now()
			}
		}
		if p.Cfg.Bake.Script != "" {
			if err := repo.Fetch(ctx); err != nil && ctx.Err() == nil {
				p.logf("actions: %v", err)
			}
			if due, why := p.BakeDue(ctx, time.Now()); due && time.Since(bakeFailed) > imageRetry {
				p.logf("actions: bake due: %s", why)
				if _, err := p.Bake(ctx); err != nil && ctx.Err() == nil {
					p.logf("actions: bake: %v; jobs keep the previous image, retrying in %s", err, imageRetry)
					bakeFailed = time.Now()
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(imagesEvery):
		}
	}
}

// setPhase moves a runner on, unless the scale set has already said its job
// is done.
func (p *Pool) setPhase(r *runner, phase string) {
	p.mu.Lock()
	if r.phase != "done" {
		r.phase = phase
	}
	p.mu.Unlock()
}

// run is one runner's life: fork, register, run one job, destroy.
func (p *Pool) run(ctx context.Context, r *runner, src Image) {
	defer p.finish(ctx, r)
	if _, err := p.fly(ctx, nil, "fork", src.Sprite, "--checkpoint", src.Checkpoint, "--name", r.name); err != nil {
		p.logf("actions: %s: %v", r.name, err)
		return
	}
	// A sprite stops after 30 seconds without activity, and neither the
	// runner's long poll nor a running job counts. Hold it awake from the
	// start, before anything runs in it, and renew the hold while it runs.
	held := time.Time{}
	hold := func() {
		if _, err := p.fly(ctx, nil, "keep-awake", r.name, "--for", "20m"); err == nil {
			held = time.Now()
		} else {
			p.logf("actions: %s: keep-awake: %v", r.name, err)
		}
	}
	hold()
	// And stop it idling out at all: holds last an hour at most, and one
	// that fails to renew would stop the sprite under its job.
	if err := p.client().NoAutoIdle(ctx, r.name); err != nil {
		p.logf("actions: %s: %v; relying on keep-awake", r.name, err)
	}
	jit, err := p.jitConfig(ctx, r.name)
	if err != nil {
		p.logf("actions: %s: %v", r.name, err)
		return
	}
	// The parallelism reaches the job as CI_PARALLELISM through the runner's
	// .env file. "none" stands in for no value: the Sprites API refuses an
	// empty argument.
	par := "none"
	if p.Cfg.Parallelism > 0 {
		par = fmt.Sprint(p.Cfg.Parallelism)
	}
	// Through stdin, not argv or the environment: no process list on either
	// host carries the configuration.
	if _, err := p.fly(ctx, []byte(jit), "exec", "-s", r.name, "--stdin", "--", "sudo", "sh", "-c", `
umask 077
cat > /opt/actions-runner/jitconfig
if [ "$1" != none ]; then echo "CI_PARALLELISM=$1" > /opt/actions-runner/.env; else rm -f /opt/actions-runner/.env; fi
systemctl start actions-runner`, "_", par); err != nil {
		p.logf("actions: %s: starting the runner: %v", r.name, err)
		return
	}
	p.setPhase(r, "waiting")
	p.logf("actions: %s: runner started from %s", r.name, src.Ref())

	took := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchEvery):
		}
		if time.Since(held) > 5*time.Minute {
			hold()
		}
		out, err := p.fly(ctx, nil, "exec", "-s", r.name, "--", "sh", "-c",
			`systemctl is-active actions-runner; sudo journalctl -u actions-runner -o cat | grep -c "Running job"`)
		fields := strings.Fields(out)
		state := ""
		if len(fields) > 0 {
			state = fields[0]
		}
		if len(fields) > 1 && fields[1] != "0" && !took {
			took = true
			p.setPhase(r, "running")
		}
		switch state {
		case "active", "activating":
		case "inactive", "failed":
			p.logf("actions: %s: runner finished (%s) after %s", r.name, state, time.Since(r.started).Truncate(time.Second))
			p.collect(ctx, r)
			return
		default:
			if err != nil {
				p.logf("actions: %s: reading the runner's state: %v", r.name, err)
			}
		}
		// A runner that has not taken a job by now is not needed: another
		// runner took the job it was started for. GitHub refuses to delete a
		// busy runner, so a job landing on it meanwhile is never cut off.
		if !took && time.Since(r.started) > p.Cfg.Idle {
			if p.retire(ctx, r.name) {
				p.logf("actions: %s: took no job in %s; retired", r.name, p.Cfg.Idle)
				return
			}
		}
		if time.Since(r.started) > maxJob {
			p.logf("actions: %s: over %s; giving up on it", r.name, maxJob)
			return
		}
	}
}

// retire removes an idle runner's registration, reporting whether it did.
func (p *Pool) retire(ctx context.Context, name string) bool {
	regs, err := p.registrations(ctx, name)
	if err != nil {
		return false
	}
	for _, reg := range regs {
		if reg.Name == name && !reg.Busy {
			return p.unregister(ctx, reg.ID) == nil
		}
	}
	return false
}

// collect keeps the runner's journal, and logs which job it ran and how that
// ended.
func (p *Pool) collect(ctx context.Context, r *runner) {
	out, _ := p.fly(ctx, nil, "exec", "-s", r.name, "--", "sudo", "journalctl", "-u", "actions-runner", "--no-pager", "-o", "cat")
	dir := filepath.Join(p.Dir, "runners")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, r.name+".log"), []byte(out), 0o644)
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "Running job") || strings.Contains(l, "completed with result") {
			p.logf("actions: %s: %s", r.name, strings.TrimSpace(l))
		}
	}
}

// finish destroys a runner's sprite, whatever became of it, unless serve is
// stopping: then it is left for the next serve to reap once its job ends.
func (p *Pool) finish(ctx context.Context, r *runner) {
	if ctx.Err() != nil {
		return
	}
	if err := p.destroy(ctx, r.name); err != nil && !strings.Contains(err.Error(), "not found") {
		p.logf("actions: %s: destroy: %v; reaped later", r.name, err)
	}
	p.mu.Lock()
	delete(p.live, r.name)
	if p.done == nil {
		p.done = map[string]time.Time{}
	}
	p.done[r.name] = time.Now()
	p.mu.Unlock()
	if p.local() {
		p.reconcile(ctx) // a job may be waiting for this runner's slot
	}
}

// owned is the runners this process started that are live or just
// finished.
func (p *Pool) owned() map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	owned := map[string]bool{}
	for n := range p.live {
		owned[n] = true
	}
	for n, at := range p.done {
		if time.Since(at) < 3*time.Minute {
			owned[n] = true
		} else {
			delete(p.done, n)
		}
	}
	return owned
}

// inheritedBusy counts the registered runners busy with a job that this
// process did not start: an earlier serve's, still running when it stopped.
func inheritedBusy(regs []registration, owned map[string]bool) int {
	n := 0
	for _, r := range regs {
		if r.Busy && r.Status == "online" && !owned[r.Name] {
			n++
		}
	}
	return n
}

// countInherited learns how many of an earlier serve's runners are still
// busy, so that a restart does not start runners for jobs that have them.
func (p *Pool) countInherited(ctx context.Context) {
	regs, err := p.registrations(ctx, p.jobPrefix())
	if err != nil {
		p.logf("actions: listing runners: %v; an earlier serve's busy runners may be doubled", err)
		return
	}
	n := inheritedBusy(regs, p.owned())
	p.mu.Lock()
	p.inherited = n
	p.mu.Unlock()
	if n > 0 {
		p.logf("actions: %d runner(s) from an earlier serve are busy; counting them", n)
	}
}

// reap destroys this repository's runner sprites that no live runner owns,
// left by a crash or a restart, and removes registrations of runners gone
// offline. A sprite whose runner is busy is left to finish its job: it is
// destroyed only once its registration is gone, and GitHub refuses to delete
// a busy runner's registration.
func (p *Pool) reap(ctx context.Context) {
	names, err := p.machines(ctx)
	if err != nil {
		return
	}
	regs, err := p.registrations(ctx, p.jobPrefix())
	if err != nil {
		return
	}
	byName := map[string]registration{}
	for _, r := range regs {
		byName[r.Name] = r
	}
	owned := p.owned()
	p.mu.Lock()
	p.inherited = inheritedBusy(regs, owned)
	p.mu.Unlock()
	for _, n := range names {
		if owned[n] {
			continue
		}
		reg, registered := byName[n]
		if reg.Busy {
			continue
		}
		if registered && p.unregister(ctx, reg.ID) != nil {
			continue // took a job since the list was read
		}
		if p.destroy(ctx, n) == nil {
			p.logf("actions: %s: orphaned runner; destroyed", n)
		}
	}
	live := map[string]bool{}
	for _, n := range names {
		live[n] = true
	}
	for _, r := range regs {
		if r.Status == "offline" && !owned[r.Name] && !live[r.Name] {
			if p.unregister(ctx, r.ID) == nil {
				p.logf("actions: %s: removed a stale registration", r.Name)
			}
		}
	}
	p.pruneLogs()
}

// pruneLogs keeps a week of runner journals.
func (p *Pool) pruneLogs() {
	dir := filepath.Join(p.Dir, "runners")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 7*24*time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// Live describes the runners this process is running, for status.
func (p *Pool) Live() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, r := range p.live {
		out = append(out, fmt.Sprintf("%s %s, %s", r.name, r.phase, time.Since(r.started).Truncate(time.Second)))
	}
	sort.Strings(out)
	return out
}

// Summary is what status says about the repository's runners.
func (p *Pool) Summary(ctx context.Context, now time.Time) []string {
	if p.local() {
		return p.localSummary(ctx, now)
	}
	var lines []string
	base, ok := p.loadImage("base")
	if due, why := p.BaseDue(); due {
		lines = append(lines, "runner base: "+why+"; serve builds it")
	} else if ok {
		lines = append(lines, fmt.Sprintf("runner base: %s, built %s ago", base.Ref(), now.Sub(base.At).Truncate(time.Minute)))
	}
	if p.Cfg.Bake.Script != "" {
		b, ok := p.loadImage("bake")
		switch {
		case ok:
			line := fmt.Sprintf("bake: %s at %.12s, %s ago", b.Ref(), b.Commit, now.Sub(b.At).Truncate(time.Minute))
			if due, why := p.BakeDue(ctx, now); due {
				line += "; due: " + why
			}
			lines = append(lines, line)
		default:
			lines = append(lines, "bake: none yet")
		}
	}
	if names, err := p.sprites(ctx, p.jobPrefix()); err == nil {
		lines = append(lines, fmt.Sprintf("runners: %d sprite(s) live", len(names)))
	}
	return lines
}
