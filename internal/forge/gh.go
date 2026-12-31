package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GH talks to GitHub through the gh CLI.
type GH struct {
	Repo string
	// Bin is the gh executable. Empty means "gh" on PATH.
	Bin string
}

// NewGH returns a client for a repository in "owner/name" form.
func NewGH(repo string) *GH { return &GH{Repo: repo} }

func (g *GH) bin() string {
	if g.Bin != "" {
		return g.Bin
	}
	return "gh"
}

func (g *GH) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, g.bin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("gh %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.Bytes(), nil
}

type ghIssue struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"createdAt"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
	BlockedBy struct {
		Nodes []struct {
			Number int    `json:"number"`
			State  string `json:"state"`
			URL    string `json:"url"`
		} `json:"nodes"`
	} `json:"blockedBy"`
}

func (gi ghIssue) toIssue() Issue {
	labels := make([]string, 0, len(gi.Labels))
	for _, l := range gi.Labels {
		labels = append(labels, l.Name)
	}
	var blockers []Blocker
	for _, b := range gi.BlockedBy.Nodes {
		blockers = append(blockers, Blocker{Number: b.Number, Repo: repoOfURL(b.URL), Open: b.State == "OPEN"})
	}
	return Issue{Number: gi.Number, Title: gi.Title, Labels: labels, CreatedAt: gi.CreatedAt, BlockedBy: blockers}
}

// repoOfURL returns "owner/name" from an issue's web URL, or "" if the URL is
// not one.
func repoOfURL(u string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "/")
	// host / owner / name / issues / number
	if len(parts) < 5 || parts[3] != "issues" {
		return ""
	}
	return parts[1] + "/" + parts[2]
}

// OpenIssues implements Client.
func (g *GH) OpenIssues(ctx context.Context, withLabels ...string) ([]Issue, error) {
	args := []string{"issue", "list", "--repo", g.Repo, "--state", "open",
		"--limit", "200", "--json", "number,title,labels,createdAt,blockedBy"}
	for _, l := range withLabels {
		args = append(args, "--label", l)
	}
	raw, err := g.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	return decodeIssues(raw)
}

// TouchedIssues implements Client.
func (g *GH) TouchedIssues(ctx context.Context, labelPrefix string, limit int) ([]Issue, error) {
	if limit <= 0 {
		limit = 100
	}
	raw, err := g.run(ctx, "issue", "list", "--repo", g.Repo, "--state", "all",
		"--limit", strconv.Itoa(limit), "--json", "number,title,labels,createdAt")
	if err != nil {
		return nil, err
	}
	all, err := decodeIssues(raw)
	if err != nil {
		return nil, err
	}
	var out []Issue
	for _, i := range all {
		for _, l := range i.Labels {
			if strings.HasPrefix(l, labelPrefix) {
				out = append(out, i)
				break
			}
		}
	}
	return out, nil
}

func decodeIssues(raw []byte) ([]Issue, error) {
	var gis []ghIssue
	if err := json.Unmarshal(raw, &gis); err != nil {
		return nil, fmt.Errorf("decode issues: %w", err)
	}
	out := make([]Issue, 0, len(gis))
	for _, gi := range gis {
		out = append(out, gi.toIssue())
	}
	return out, nil
}

// Labels implements Client.
func (g *GH) Labels(ctx context.Context, number int) ([]string, error) {
	raw, err := g.run(ctx, "issue", "view", strconv.Itoa(number), "--repo", g.Repo,
		"--json", "labels", "--jq", "[.labels[].name]")
	if err != nil {
		return nil, err
	}
	var labels []string
	if err := json.Unmarshal(raw, &labels); err != nil {
		return nil, fmt.Errorf("decode labels: %w", err)
	}
	return labels, nil
}

// EditLabels implements Client.
//
// Labels to remove are intersected with what the issue actually carries first:
// gh fails the whole edit when asked to remove one that is absent, which would
// leave an issue looking re-queued while still carrying a resolution label.
func (g *GH) EditLabels(ctx context.Context, number int, add, remove []string) error {
	if len(remove) > 0 {
		current, err := g.Labels(ctx, number)
		if err != nil {
			return err
		}
		remove = intersect(remove, current)
	}
	if len(add) == 0 && len(remove) == 0 {
		return nil
	}
	args := []string{"issue", "edit", strconv.Itoa(number), "--repo", g.Repo}
	if len(add) > 0 {
		args = append(args, "--add-label", strings.Join(add, ","))
	}
	if len(remove) > 0 {
		args = append(args, "--remove-label", strings.Join(remove, ","))
	}
	_, err := g.run(ctx, args...)
	return err
}

func intersect(want, have []string) []string {
	set := make(map[string]struct{}, len(have))
	for _, h := range have {
		set[h] = struct{}{}
	}
	var out []string
	for _, w := range want {
		if _, ok := set[w]; ok {
			out = append(out, w)
		}
	}
	return out
}

// Comment implements Client.
func (g *GH) Comment(ctx context.Context, number int, body string) error {
	cmd := exec.CommandContext(ctx, g.bin(), "issue", "comment", strconv.Itoa(number),
		"--repo", g.Repo, "--body-file", "-")
	cmd.Stdin = strings.NewReader(SignComment(body))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh issue comment %d: %s", number, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// LatestCommentBy implements Client.
func (g *GH) LatestCommentBy(ctx context.Context, target Target, number int, user string) (time.Time, error) {
	comments, err := g.CommentsBy(ctx, target, number, user, time.Time{})
	if err != nil {
		return time.Time{}, err
	}
	var latest time.Time
	for _, c := range comments {
		if c.At.After(latest) {
			latest = c.At
		}
	}
	return latest, nil
}

// CommentsBy implements Client.
//
// Two of the three comment streams have a gh subcommand and are read through
// it; only inline review comments have none, and that one call is the reason
// `gh api` appears in this package at all. Subcommands carry gh's own field
// resolution and stay correct across API versions, where a hand-built endpoint
// path does not.
func (g *GH) CommentsBy(ctx context.Context, target Target, number int, user string, since time.Time) ([]Comment, error) {
	var out []Comment
	keep := func(login, body string, at time.Time, c Comment) {
		// The agent posts through these same credentials, so its own comments
		// arrive authored by the configured user. Only the marker separates
		// them.
		if login != user || IsAgentComment(body) || !at.After(since) {
			return
		}
		c.At, c.Body = at, body
		out = append(out, c)
	}

	verb := "issue"
	fields := "comments"
	if target == TargetPR {
		verb, fields = "pr", "comments,reviews"
	}
	raw, err := g.run(ctx, verb, "view", strconv.Itoa(number), "--repo", g.Repo, "--json", fields)
	if err != nil {
		return nil, err
	}
	var view struct {
		Comments []ghViewComment `json:"comments"`
		Reviews  []ghViewComment `json:"reviews"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		return nil, fmt.Errorf("decode %s view: %w", verb, err)
	}
	where := fmt.Sprintf("issue #%d", number)
	if target == TargetPR {
		where = fmt.Sprintf("pull request #%d", number)
	}
	for _, c := range view.Comments {
		keep(c.Author.Login, c.Body, c.at(), Comment{Where: where, URL: c.URL})
	}
	for _, c := range view.Reviews {
		keep(c.Author.Login, c.Body, c.at(), Comment{Where: "a review on " + where})
	}

	if target != TargetPR {
		return sortComments(out), nil
	}

	// Inline review comments: no subcommand exposes these, so the raw endpoint
	// is the escape hatch rather than a shortcut.
	rawInline, err := g.run(ctx, "api", "--paginate",
		fmt.Sprintf("repos/%s/pulls/%d/comments", g.Repo, number))
	if err != nil {
		return nil, err
	}
	inline, err := decodePages(rawInline)
	if err != nil {
		return nil, fmt.Errorf("inline review comments: %w", err)
	}
	for _, c := range inline {
		w := fmt.Sprintf("%s, on %s", where, c.Path)
		if c.Line != nil {
			w += ":" + strconv.Itoa(*c.Line)
		}
		keep(c.User.Login, c.Body, c.at(), Comment{Where: w, URL: c.HTMLURL})
	}
	return sortComments(out), nil
}

func sortComments(cs []Comment) []Comment {
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].At.Before(cs[j].At) })
	return cs
}

// ghViewComment is the shape gh's own subcommands return, which differs from
// the REST shape: the author is nested under "author" rather than "user", and
// a review carries submittedAt where a comment carries createdAt.
//
// gh also normalises bot logins, reporting "vercel" where the REST API reports
// "vercel[bot]". That does not affect matching a human's login, but it means
// the two code paths below cannot share a filter.
type ghViewComment struct {
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
	Body        string     `json:"body"`
	URL         string     `json:"url"`
	CreatedAt   *time.Time `json:"createdAt"`
	SubmittedAt *time.Time `json:"submittedAt"`
}

func (c ghViewComment) at() time.Time {
	if c.CreatedAt != nil && !c.CreatedAt.IsZero() {
		return *c.CreatedAt
	}
	if c.SubmittedAt != nil {
		return *c.SubmittedAt
	}
	return time.Time{}
}

type ghComment struct {
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      string     `json:"body"`
	HTMLURL   string     `json:"html_url"`
	Path      string     `json:"path"`
	Line      *int       `json:"line"`
	CreatedAt *time.Time `json:"created_at"`
	// A review carries submitted_at and a null created_at, so reading only
	// created_at silently misses every review the user left.
	SubmittedAt *time.Time `json:"submitted_at"`
}

func (c ghComment) at() time.Time {
	if c.CreatedAt != nil && !c.CreatedAt.IsZero() {
		return *c.CreatedAt
	}
	if c.SubmittedAt != nil {
		return *c.SubmittedAt
	}
	return time.Time{}
}

// latestBy returns when user last commented in a page of REST comments.
func latestBy(raw []byte, user string) (time.Time, error) {
	comments, err := decodePages(raw)
	if err != nil {
		return time.Time{}, err
	}
	var latest time.Time
	for _, c := range comments {
		if c.User.Login != user || IsAgentComment(c.Body) {
			continue
		}
		if at := c.at(); at.After(latest) {
			latest = at
		}
	}
	return latest, nil
}

// decodePages reads the output of `gh api --paginate`, which concatenates one
// JSON array per page.
func decodePages(raw []byte) ([]ghComment, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var all []ghComment
	for {
		var page []ghComment
		if err := dec.Decode(&page); err != nil {
			if strings.Contains(err.Error(), "EOF") {
				break
			}
			return nil, fmt.Errorf("decode comments: %w", err)
		}
		all = append(all, page...)
	}
	return all, nil
}

// StandingPR implements Client.
func (g *GH) StandingPR(ctx context.Context, base, head string) (int, error) {
	raw, err := g.run(ctx, "pr", "list", "--repo", g.Repo, "--state", "open",
		"--base", base, "--head", head, "--json", "number", "--jq", "[.[].number]")
	if err != nil {
		return 0, err
	}
	var nums []int
	if err := json.Unmarshal(raw, &nums); err != nil {
		return 0, fmt.Errorf("decode standing pr: %w", err)
	}
	switch len(nums) {
	case 0:
		return 0, ErrNoStandingPR
	case 1:
		return nums[0], nil
	default:
		return 0, fmt.Errorf("%w: %v", ErrManyStandingPRs, nums)
	}
}

// EnsureLabel implements Client.
func (g *GH) EnsureLabel(ctx context.Context, name, color, description string) error {
	_, err := g.run(ctx, "label", "create", name, "--repo", g.Repo,
		"--color", color, "--description", description, "--force")
	return err
}

type ghCheck struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Bucket string `json:"bucket"`
}

// Checks implements Client.
func (g *GH) Checks(ctx context.Context, number int) ([]Check, error) {
	raw, err := g.run(ctx, "pr", "checks", strconv.Itoa(number), "--repo", g.Repo,
		"--json", "name,state,bucket")
	if err != nil {
		// Right after a push or a branch update GitHub has scheduled nothing
		// yet, and gh says so with an error and no output. That is an empty
		// set, which callers already read as "not green, not red": failing
		// here instead sent a landing to the operator as blocked.
		if noChecksYet(err) {
			return []Check{}, nil
		}
		// gh exits non-zero when checks are failing or still running, which is
		// information rather than an error. Fall through on parseable output.
		if len(raw) == 0 {
			return nil, err
		}
	}
	var gcs []ghCheck
	if err := json.Unmarshal(raw, &gcs); err != nil {
		return nil, fmt.Errorf("decode checks: %w", err)
	}
	out := make([]Check, 0, len(gcs))
	for _, c := range gcs {
		done := c.Bucket != "pending"
		out = append(out, Check{
			Name: c.Name, Passed: c.Bucket == "pass" || c.Bucket == "skipping", Done: done,
			Cancelled: c.Bucket == "cancel",
		})
	}
	return out, nil
}

// noChecksYet reports whether gh failed only because the pull request's head
// has no checks yet: "no checks reported on the '<branch>' branch".
func noChecksYet(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no checks reported")
}

// PRHeadSHA implements Client.
func (g *GH) PRHeadSHA(ctx context.Context, number int) (string, error) {
	raw, err := g.run(ctx, "pr", "view", strconv.Itoa(number), "--repo", g.Repo,
		"--json", "headRefOid", "--jq", ".headRefOid")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// PRCommits implements Client.
//
// The REST endpoint rather than `gh pr view --json commits`, so the paging is
// explicit. GitHub lists at most 250 commits on a pull request.
func (g *GH) PRCommits(ctx context.Context, number int) ([]string, error) {
	raw, err := g.run(ctx, "api", "--paginate",
		fmt.Sprintf("repos/%s/pulls/%d/commits?per_page=100", g.Repo, number), "--jq", ".[].sha")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(raw)), nil
}

// MergedInto implements Client.
func (g *GH) MergedInto(ctx context.Context, base string, limit int) ([]MergedPR, error) {
	raw, err := g.run(ctx, "pr", "list", "--repo", g.Repo, "--state", "merged",
		"--base", base, "--limit", strconv.Itoa(limit), "--json", "number,title,body,mergeCommit")
	if err != nil {
		return nil, err
	}
	var prs []struct {
		Number      int    `json:"number"`
		Title       string `json:"title"`
		Body        string `json:"body"`
		MergeCommit *struct {
			OID string `json:"oid"`
		} `json:"mergeCommit"`
	}
	if err := json.Unmarshal(raw, &prs); err != nil {
		return nil, fmt.Errorf("decode merged pull requests: %w", err)
	}
	out := make([]MergedPR, 0, len(prs))
	for _, p := range prs {
		m := MergedPR{Number: p.Number, Title: p.Title, Body: p.Body}
		if p.MergeCommit != nil {
			m.MergeCommit = p.MergeCommit.OID
		}
		out = append(out, m)
	}
	return out, nil
}

// BehindBy implements Client.
//
// The compare endpoint has no gh subcommand, so this is the raw API. It counts
// from the merge base, which is exactly "what has landed on base since this
// branch last caught up".
func (g *GH) BehindBy(ctx context.Context, base, head string) (int, error) {
	raw, err := g.run(ctx, "api", fmt.Sprintf("repos/%s/compare/%s...%s", g.Repo, base, head), "--jq", ".behind_by")
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("decode compare of %s...%s: %w", base, head, err)
	}
	return n, nil
}

// PRState implements Client.
func (g *GH) PRState(ctx context.Context, number int) (PRState, error) {
	raw, err := g.run(ctx, "pr", "view", strconv.Itoa(number), "--repo", g.Repo,
		"--json", "state", "--jq", ".state")
	if err != nil {
		return "", err
	}
	return PRState(strings.TrimSpace(string(raw))), nil
}

// Merge implements Client.
//
// --merge only: squash and rebase availability is a repository setting, and a
// merge commit is the one mode that is always allowed where it is enabled.
// --match-head-commit makes the tool answer "did the checks run on what I am
// merging" instead of the caller answering it by eye.
//
// --delete-branch is deliberately absent. It fails when the branch is checked
// out in a worktree, and it fails *after* the merge has already succeeded on
// the server, which reads like the merge itself failed.
func (g *GH) Merge(ctx context.Context, number int, wantSHA string) error {
	args := []string{"pr", "merge", strconv.Itoa(number), "--repo", g.Repo, "--merge"}
	if wantSHA != "" {
		args = append(args, "--match-head-commit", wantSHA)
	}
	_, err := g.run(ctx, args...)
	return err
}

// DeleteBranch implements Client.
func (g *GH) DeleteBranch(ctx context.Context, branch string) error {
	_, err := g.run(ctx, "api", "--method", "DELETE", "repos/"+g.Repo+"/git/refs/heads/"+branch)
	if err != nil && strings.Contains(err.Error(), "Reference does not exist") {
		return nil
	}
	return err
}

// CreatePR implements Client.
func (g *GH) CreatePR(ctx context.Context, base, head, title, body string) (int, error) {
	cmd := exec.CommandContext(ctx, g.bin(), "pr", "create", "--repo", g.Repo,
		"--base", base, "--head", head, "--title", title, "--body-file", "-")
	cmd.Stdin = strings.NewReader(body)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("gh pr create: %s", strings.TrimSpace(stderr.String()))
	}
	return prNumberFromURL(strings.TrimSpace(stdout.String()))
}

func prNumberFromURL(url string) (int, error) {
	idx := strings.LastIndex(url, "/")
	if idx < 0 {
		return 0, fmt.Errorf("no pull request number in %q", url)
	}
	n, err := strconv.Atoi(strings.TrimSpace(url[idx+1:]))
	if err != nil {
		return 0, fmt.Errorf("no pull request number in %q", url)
	}
	return n, nil
}

var _ Client = (*GH)(nil)

// PRBody implements Client.
func (g *GH) PRBody(ctx context.Context, number int) (string, error) {
	raw, err := g.run(ctx, "pr", "view", strconv.Itoa(number), "--repo", g.Repo,
		"--json", "body", "--jq", ".body")
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// UpdatePRBody implements Client.
//
// `gh pr edit` rather than the raw endpoint: it carries gh's own validation and
// resolution. A failed edit has not happened — this returns the error rather
// than assuming the body changed, because gh has been known to fail on an
// unrelated GraphQL deprecation notice *before* mutating, which reads like
// routine noise.
func (g *GH) UpdatePRBody(ctx context.Context, number int, body string) error {
	cmd := exec.CommandContext(ctx, g.bin(), "pr", "edit", strconv.Itoa(number),
		"--repo", g.Repo, "--body-file", "-")
	cmd.Stdin = strings.NewReader(body)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh pr edit %d: %s", number, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// LastApplied implements Client.
//
// The issue's event stream is chronological, so the last matching "labeled"
// event is the answer. --jq runs once per page, and each page prints one name
// per line, so the concatenated output is still in order.
func (g *GH) LastApplied(ctx context.Context, number int, names []string) (string, error) {
	raw, err := g.run(ctx, "api", "--paginate",
		fmt.Sprintf("repos/%s/issues/%d/events", g.Repo, number),
		"--jq", `.[] | select(.event == "labeled") | .label.name`)
	if err != nil {
		return "", err
	}
	return lastOf(strings.Split(string(raw), "\n"), names), nil
}

// lastOf returns the last entry of applied that is one of names.
func lastOf(applied, names []string) string {
	for i := len(applied) - 1; i >= 0; i-- {
		name := strings.TrimSpace(applied[i])
		for _, n := range names {
			if name == n {
				return name
			}
		}
	}
	return ""
}

// PRForBranch implements Client.
func (g *GH) PRForBranch(ctx context.Context, branch string) (int, error) {
	raw, err := g.run(ctx, "pr", "list", "--repo", g.Repo, "--state", "open",
		"--head", branch, "--json", "number", "--jq", "[.[].number]")
	if err != nil {
		return 0, err
	}
	var nums []int
	if err := json.Unmarshal(raw, &nums); err != nil {
		return 0, fmt.Errorf("decode pull requests for %s: %w", branch, err)
	}
	if len(nums) == 0 {
		return 0, nil
	}
	return nums[0], nil
}

// UpdateBranch implements Client.
//
// This is the API behind GitHub's Update branch button: the merge happens on
// the server, as a merge commit, so it needs no checkout and rewrites nothing
// already pushed. expected_head_sha makes it refuse rather than merge into a
// head an agent has just moved.
func (g *GH) UpdateBranch(ctx context.Context, number int, wantSHA string) error {
	args := []string{"api", "--method", "PUT",
		fmt.Sprintf("repos/%s/pulls/%d/update-branch", g.Repo, number)}
	if wantSHA != "" {
		args = append(args, "-f", "expected_head_sha="+wantSHA)
	}
	_, err := g.run(ctx, args...)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "conflict") {
		return fmt.Errorf("%w: %w", ErrUpdateConflict, err)
	}
	return err
}

// MergeableState implements Client.
func (g *GH) MergeableState(ctx context.Context, number int) (Mergeable, error) {
	raw, err := g.run(ctx, "pr", "view", strconv.Itoa(number), "--repo", g.Repo,
		"--json", "mergeable", "--jq", ".mergeable")
	if err != nil {
		return "", err
	}
	return Mergeable(strings.TrimSpace(string(raw))), nil
}

// rerunnable selects the finished workflow runs on a commit that did not
// succeed: the ones whose failed jobs can be re-run.
const rerunnable = `.workflow_runs[] | select(.status == "completed" and ` +
	`(.conclusion == "failure" or .conclusion == "cancelled" or .conclusion == "timed_out" or .conclusion == "startup_failure")) | .id`

func (g *GH) failedRuns(ctx context.Context, sha string) ([]string, error) {
	raw, err := g.run(ctx, "api", fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&per_page=100", g.Repo, sha),
		"--jq", rerunnable)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(raw)), nil
}

// RerunFailed implements Client.
func (g *GH) RerunFailed(ctx context.Context, sha string) (int, error) {
	ids, err := g.failedRuns(ctx, sha)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, id := range ids {
		if _, err := g.run(ctx, "api", "--method", "POST",
			fmt.Sprintf("repos/%s/actions/runs/%s/rerun-failed-jobs", g.Repo, id)); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// FailedLogs implements Client.
func (g *GH) FailedLogs(ctx context.Context, sha string, maxBytes int) (string, error) {
	ids, err := g.failedRuns(ctx, sha)
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", nil
	}
	per := maxBytes / len(ids)
	var b strings.Builder
	for _, id := range ids {
		raw, err := g.run(ctx, "run", "view", id, "--repo", g.Repo, "--log-failed")
		if err != nil {
			continue
		}
		b.WriteString(excerpt(cleanLog(string(raw)), per))
	}
	return b.String(), nil
}

// ansi matches colour codes, raw or as the caret notation gh prints them in.
var ansi = regexp.MustCompile(`(\x1b|\^\[)\[[0-9;]*[A-Za-z]`)

// timestamp matches the ISO time Actions puts at the start of each log line.
var timestamp = regexp.MustCompile(`(?m)\t\d{4}-\d\d-\d\dT[\d:.]+Z `)

// unknownStep is what gh prints for the step of a job whose step names it
// could not match, which is most of them.
var unknownStep = regexp.MustCompile(`(?m)\tUNKNOWN STEP\t`)

// cleanLog strips colour codes, per-line timestamps and gh's placeholder step
// names, which a reader does not need and which cost a third of every line.
func cleanLog(s string) string {
	s = ansi.ReplaceAllString(s, "")
	s = timestamp.ReplaceAllString(s, "\t")
	return unknownStep.ReplaceAllString(s, "\t")
}

// excerpt keeps at most n bytes of a failed job's log: the lines leading up to
// its last error, where the failure is, rather than the end, which is the
// runner tidying up after it.
func excerpt(s string, n int) string {
	lines := strings.Split(s, "\n")
	last := -1
	for i, l := range lines {
		if strings.Contains(l, "##[error]") {
			last = i
		}
	}
	if last >= 0 {
		s = strings.Join(lines[:last+1], "\n") + "\n"
	}
	return tailBytes(s, n)
}

// tailBytes keeps the last n bytes of s, starting at a line boundary.
func tailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return s
}
