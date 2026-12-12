package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Job is a queued Actions job of the repository.
type Job struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Labels []string `json:"labels"`
}

// registration is a runner registered on the repository.
type registration struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Busy   bool   `json:"busy"`
	Status string `json:"status"`
}

// servable reports whether a runner with labels can take a job asking for
// want: every label the job asks for must be among the runner's. GitHub
// compares labels without regard to case.
func servable(want, labels []string) bool {
	if len(want) == 0 {
		return false
	}
	have := make(map[string]bool, len(labels))
	for _, l := range labels {
		have[strings.ToLower(l)] = true
	}
	for _, w := range want {
		if !have[strings.ToLower(w)] {
			return false
		}
	}
	return true
}

// queued returns the repository's queued jobs that these runners can take.
//
// A queued job belongs to an unfinished run, and a run waiting on runners is
// among the latest, so the latest runs are all that need reading: one call,
// and one more per unfinished run.
func (p *Pool) queued(ctx context.Context) ([]Job, error) {
	out, err := p.gh(ctx, "api", "repos/"+p.Repo+"/actions/runs?per_page=30",
		"--jq", `.workflow_runs[] | select(.status != "completed") | .id`)
	if err != nil {
		return nil, err
	}
	var jobs []Job
	for _, run := range strings.Fields(out) {
		raw, err := p.gh(ctx, "api", "repos/"+p.Repo+"/actions/runs/"+run+"/jobs?filter=latest&per_page=100", "--jq", ".jobs[]")
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(strings.NewReader(raw))
		for dec.More() {
			var j Job
			if err := dec.Decode(&j); err != nil {
				return nil, fmt.Errorf("jobs of run %s: %w", run, err)
			}
			if j.Status == "queued" && servable(j.Labels, p.Cfg.Labels) {
				jobs = append(jobs, j)
			}
		}
	}
	return jobs, nil
}

// registrations lists the runners registered on the repository whose names
// start with prefix.
func (p *Pool) registrations(ctx context.Context, prefix string) ([]registration, error) {
	raw, err := p.gh(ctx, "api", "--paginate", "repos/"+p.Repo+"/actions/runners?per_page=100", "--jq", ".runners[]")
	if err != nil {
		return nil, err
	}
	var out []registration
	dec := json.NewDecoder(strings.NewReader(raw))
	for dec.More() {
		var r registration
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("runners: %w", err)
		}
		if strings.HasPrefix(r.Name, prefix) {
			out = append(out, r)
		}
	}
	return out, nil
}

// jitConfig registers a single-use runner on the repository and returns its
// encoded configuration. gh's own login does this: the repository's admins
// may register its runners, and no other token is involved.
func (p *Pool) jitConfig(ctx context.Context, name string) (string, error) {
	args := []string{"api", "-X", "POST", "repos/" + p.Repo + "/actions/runners/generate-jitconfig",
		"-f", "name=" + name, "-F", "runner_group_id=1", "-f", "work_folder=_work"}
	for _, l := range p.Cfg.Labels {
		args = append(args, "-f", "labels[]="+l)
	}
	out, err := p.gh(ctx, append(args, "--jq", ".encoded_jit_config")...)
	return strings.TrimSpace(out), err
}

// unregister removes a runner's registration. GitHub refuses while the runner
// is busy, which is what makes retiring an idle runner safe: a job that lands
// on it between the check and the delete makes the delete fail, and runs.
func (p *Pool) unregister(ctx context.Context, id int64) error {
	_, err := p.gh(ctx, "api", "-X", "DELETE", "repos/"+p.Repo+"/actions/runners/"+strconv.FormatInt(id, 10))
	return err
}
