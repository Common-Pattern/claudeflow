package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// registration is a runner registered on the repository.
type registration struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Busy   bool   `json:"busy"`
	Status string `json:"status"`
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

// unregister removes a runner's registration. GitHub refuses while the runner
// is busy, which is what makes retiring an idle runner safe: a job that lands
// on it between the check and the delete makes the delete fail, and runs.
func (p *Pool) unregister(ctx context.Context, id int64) error {
	_, err := p.gh(ctx, "api", "-X", "DELETE", "repos/"+p.Repo+"/actions/runners/"+strconv.FormatInt(id, 10))
	return err
}
