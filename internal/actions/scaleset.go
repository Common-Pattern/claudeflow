package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// The repository's jobs reach its runners through a runner scale set: a
// group of runners registered on the repository, with the labels jobs ask
// for, that GitHub assigns jobs to. claudeflow holds a message session on it
// and long-polls for news, so it learns of a queued job the moment GitHub
// assigns it rather than on its next look at the jobs API. Each message
// carries how many jobs are assigned to the scale set, and claudeflow keeps
// that many runners, up to actions.max.
//
// The scale set is kept for good, not deleted when serve stops: a job GitHub
// has assigned to a scale set stays with it, and deleting the scale set would
// strand the job. Jobs assigned while serve is down wait for it to return.

// retryListen is how long to wait before listening again after the session
// or the long poll fails.
const retryListen = 30 * time.Second

// defaultRunnerGroup is the repository's own runner group: a repository's
// runners have no other.
const defaultRunnerGroup = 1

// scaleSetName is the repository's scale set, named for it as its sprites
// are: cf-<owner>-<name>.
func (p *Pool) scaleSetName() string { return p.prefix() }

// listen holds a message session on the repository's scale set and keeps
// runners for the jobs assigned to it, until ctx ends or the session fails.
func (p *Pool) listen(ctx context.Context) error {
	token, err := p.gh(ctx, "auth", "token")
	if err != nil {
		return fmt.Errorf("gh auth token: %w", err)
	}
	c, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     "https://github.com/" + p.Repo,
		PersonalAccessToken: strings.TrimSpace(token),
	})
	if err != nil {
		return err
	}
	ss, err := p.ensureScaleSet(ctx, c)
	if err != nil {
		return err
	}
	c.SetSystemInfo(scaleset.SystemInfo{System: "claudeflow", Subsystem: "actions", ScaleSetID: ss.ID})
	p.mu.Lock()
	p.ss, p.ssID = c, ss.ID
	p.mu.Unlock()

	host, _ := os.Hostname()
	sess, err := c.MessageSessionClient(ctx, ss.ID, "claudeflow@"+host)
	if err != nil {
		if errors.Is(err, scaleset.ConflictError) {
			return errors.New("another session holds the scale set (one left by a serve that did not stop cleanly lapses on its own)")
		}
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := sess.Close(ctx); err != nil {
			p.logf("actions: closing the scale-set session: %v", err)
		}
	}()
	l, err := listener.New(sess, listener.Config{ScaleSetID: ss.ID, MaxRunners: p.Cfg.Max})
	if err != nil {
		return err
	}
	p.countInherited(ctx)
	p.logf("actions: listening on scale set %s (%d) for jobs labelled [%s]", ss.Name, ss.ID, strings.Join(p.Cfg.Labels, " "))
	return l.Run(ctx, scaler{p, sess})
}

// ensureScaleSet finds the repository's scale set, or makes it, with the
// configured labels.
func (p *Pool) ensureScaleSet(ctx context.Context, c *scaleset.Client) (*scaleset.RunnerScaleSet, error) {
	labels := make([]scaleset.Label, len(p.Cfg.Labels))
	for i, l := range p.Cfg.Labels {
		labels[i] = scaleset.Label{Name: l}
	}
	ss, err := c.GetRunnerScaleSet(ctx, defaultRunnerGroup, p.scaleSetName())
	if err != nil {
		return nil, fmt.Errorf("find scale set %s: %w", p.scaleSetName(), err)
	}
	if ss == nil {
		ss, err = c.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name: p.scaleSetName(), RunnerGroupID: defaultRunnerGroup, Labels: labels,
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return nil, fmt.Errorf("create scale set %s: %w", p.scaleSetName(), err)
		}
		p.logf("actions: created scale set %s (%d)", ss.Name, ss.ID)
		return ss, nil
	}
	if !sameLabels(ss.Labels, p.Cfg.Labels) {
		ss.Labels = labels
		if ss, err = c.UpdateRunnerScaleSet(ctx, ss.ID, ss); err != nil {
			return nil, fmt.Errorf("update scale set %s's labels: %w", p.scaleSetName(), err)
		}
		p.logf("actions: scale set %s now takes jobs labelled [%s]", ss.Name, strings.Join(p.Cfg.Labels, " "))
	}
	return ss, nil
}

// sameLabels reports whether a scale set's labels are exactly want, without
// regard to case or order, as GitHub compares them.
func sameLabels(have []scaleset.Label, want []string) bool {
	a := make([]string, 0, len(have))
	for _, l := range have {
		a = append(a, strings.ToLower(l.Name))
	}
	b := make([]string, 0, len(want))
	for _, l := range want {
		b = append(b, strings.ToLower(l))
	}
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// scaler handles the scale set's messages.
type scaler struct {
	p    *Pool
	sess listener.Client
}

func (s scaler) Scale(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	p := s.p
	if m == nil {
		// The long poll timed out with nothing new.
		p.reconcile(ctx)
		return nil
	}
	// Acquire what is offered first, so it is assigned as early as can be.
	// Acquiring a job twice is harmless, should this message come again.
	if len(m.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(m.JobAvailableMessages))
		for _, j := range m.JobAvailableMessages {
			ids = append(ids, j.RunnerRequestID)
		}
		if _, err := s.sess.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquire jobs: %w", err)
		}
	}
	for _, j := range m.JobAssignedMessages {
		p.logf("actions: job %q assigned%s", j.JobDisplayName, waited(j.QueueTime, time.Now()))
	}
	for _, j := range m.JobStartedMessages {
		p.markRunning(j.RunnerName)
		p.logf("actions: %s: running job %q%s", j.RunnerName, j.JobDisplayName, waited(j.QueueTime, j.RunnerAssignTime))
	}
	for _, j := range m.JobCompletedMessages {
		p.markDone(j.RunnerName)
		if j.RunnerName != "" {
			p.logf("actions: %s: job %q %s", j.RunnerName, j.JobDisplayName, j.Result)
		}
	}
	if m.Statistics != nil {
		p.setWanted(m.Statistics.TotalAssignedJobs)
	}
	p.reconcile(ctx)
	return nil
}

// waited says how long a job was queued before to, when GitHub sent both
// times: its messages leave out the ones it has not got.
func waited(queued, to time.Time) string {
	if queued.IsZero() || to.IsZero() || to.Before(queued) {
		return ""
	}
	return fmt.Sprintf(", queued %s before", to.Sub(queued).Truncate(time.Second))
}

func (p *Pool) setWanted(n int) {
	p.mu.Lock()
	p.wanted = n
	p.mu.Unlock()
}

func (p *Pool) markRunning(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r, ok := p.live[name]; ok && r.phase != "done" {
		r.phase = "running"
	}
}

// markDone takes a runner whose job ended out of the count at once, rather
// than when its sprite is next looked at.
func (p *Pool) markDone(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r, ok := p.live[name]; ok {
		r.phase = "done"
	}
}

// toStart is how many runners to start so that there is one for every job
// assigned to the scale set, but no more than most: runners whose job is done
// do not count, and inherited ones, busy since an earlier serve, do.
func toStart(live map[string]*runner, inherited, wanted, most int) int {
	active := inherited
	for _, r := range live {
		if r.phase != "done" {
			active++
		}
	}
	return min(wanted, most) - active
}

// reconcile starts runners until there is one for every job assigned to the
// scale set.
func (p *Pool) reconcile(ctx context.Context) {
	if p.local() {
		p.reconcileLocal(ctx)
		return
	}
	src, err := p.Source()
	if err != nil {
		p.waitingFor(fmt.Sprintf("%v; jobs wait for it", err))
		return
	}
	p.waitingFor("")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live == nil {
		p.live = map[string]*runner{}
	}
	for range max(0, toStart(p.live, p.inherited, p.wanted, p.Cfg.Max)) {
		r := &runner{name: p.jobPrefix() + randHex(4), started: time.Now(), phase: "starting"}
		p.live[r.name] = r
		p.logf("actions: %s: starting for a job assigned to the scale set", r.name)
		go p.run(ctx, r, src)
	}
}

// waitingFor logs why runners cannot start, once per reason.
func (p *Pool) waitingFor(why string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if why != "" && why != p.waiting {
		p.logf("actions: %s", why)
	}
	p.waiting = why
}

// jitConfig registers a single-use runner in the scale set and returns its
// encoded configuration.
func (p *Pool) jitConfig(ctx context.Context, name string) (string, error) {
	p.mu.Lock()
	c, id := p.ss, p.ssID
	p.mu.Unlock()
	if c == nil {
		return "", errors.New("no scale set yet")
	}
	jit, err := c.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, id)
	if err != nil {
		return "", err
	}
	return jit.EncodedJITConfig, nil
}
