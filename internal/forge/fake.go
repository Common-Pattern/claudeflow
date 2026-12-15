package forge

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Fake is an in-memory Client for tests. It records mutations so a test can
// assert on what claudeflow tried to do, not only on what it returned.
type Fake struct {
	mu sync.Mutex

	Issues   map[int]*Issue
	Comments map[int][]string
	// LastSpoke keys a target and number to when the watched user last posted.
	LastSpoke map[string]time.Time
	// Said holds the watched user's comments by target and number, for
	// CommentsBy. Say adds to it and keeps LastSpoke in step.
	Said     map[string][]Comment
	Standing []int
	// StandingErr, when set, is returned by StandingPR instead of Standing.
	StandingErr error
	ChecksBy    map[int][]Check
	// ChecksSeq, when it holds anything for a pull request, answers Checks
	// in order before ChecksBy does: the checks GitHub reports changing
	// between one read and the next.
	ChecksSeq map[int][][]Check
	HeadSHA   map[int]string
	// HeadSeq answers PRHeadSHA in order before HeadSHA does.
	HeadSeq map[int][]string
	Created map[string]string
	// Bodies holds pull request bodies by number.
	Bodies map[int]string
	// PRByBranch maps a head branch to its open pull request.
	PRByBranch map[string]int
	// States holds pull request states by number. Absent means open.
	States map[int]PRState
	// Behind holds how far the base is ahead of a head commit. Absent means 0.
	Behind map[string]int
	// Applied is each issue's label history, oldest first: every label
	// AddIssue registered or EditLabels added.
	Applied map[int][]string

	// Commits holds each pull request's commits, for PRCommits.
	Commits map[int][]string
	// MergedPRs holds merged pull requests by base branch, newest first.
	MergedPRs map[string][]MergedPR

	// Merged records pull requests merged, in order.
	Merged []int
	// MergeErr, when set, fails every Merge.
	MergeErr error
	// Conflicting holds pull requests whose base does not merge cleanly:
	// UpdateBranch refuses them and MergeableState reports the conflict.
	Conflicting map[int]bool
	// Updated records every pull request UpdateBranch brought up to date.
	Updated []int
	// Reran records every commit RerunFailed was asked about.
	Reran []string
	// NothingToRerun makes RerunFailed find no workflow run to re-run.
	NothingToRerun bool
	// Logs is what FailedLogs returns.
	Logs string
	// DeletedBranches records every DeleteBranch, in order.
	DeletedBranches []string
	// Err, when set, fails every call. Used to assert error propagation.
	Err error
}

// NewFake returns an empty Fake.
func NewFake() *Fake {
	return &Fake{
		Issues: map[int]*Issue{}, Comments: map[int][]string{},
		LastSpoke: map[string]time.Time{}, Said: map[string][]Comment{}, ChecksBy: map[int][]Check{}, ChecksSeq: map[int][][]Check{}, HeadSeq: map[int][]string{},
		HeadSHA: map[int]string{}, Created: map[string]string{}, Bodies: map[int]string{},
		PRByBranch: map[string]int{}, States: map[int]PRState{}, Behind: map[string]int{},
		Applied: map[int][]string{}, Commits: map[int][]string{}, MergedPRs: map[string][]MergedPR{},
		Conflicting: map[int]bool{},
	}
}

// AddIssue registers an issue.
func (f *Fake) AddIssue(number int, created time.Time, labels ...string) *Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := &Issue{Number: number, Title: fmt.Sprintf("issue %d", number), Labels: labels, CreatedAt: created}
	f.Issues[number] = i
	f.Applied[number] = append(f.Applied[number], labels...)
	return i
}

// SetLastSpoke records when the watched user last posted on a thread.
func (f *Fake) SetLastSpoke(target Target, number int, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastSpoke[fmt.Sprintf("%s-%d", target, number)] = at
}

// OpenIssues implements Client.
func (f *Fake) OpenIssues(_ context.Context, withLabels ...string) ([]Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	var out []Issue
	for _, i := range f.Issues {
		match := true
		for _, l := range withLabels {
			if !i.HasLabel(l) {
				match = false
				break
			}
		}
		if match {
			out = append(out, *i)
		}
	}
	slices.SortFunc(out, func(a, b Issue) int { return a.Number - b.Number })
	return out, nil
}

// TouchedIssues implements Client.
func (f *Fake) TouchedIssues(_ context.Context, prefix string, _ int) ([]Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	var out []Issue
	for _, i := range f.Issues {
		for _, l := range i.Labels {
			if len(l) >= len(prefix) && l[:len(prefix)] == prefix {
				out = append(out, *i)
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b Issue) int { return a.Number - b.Number })
	return out, nil
}

// Labels implements Client.
func (f *Fake) Labels(_ context.Context, number int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	i, ok := f.Issues[number]
	if !ok {
		return nil, fmt.Errorf("no issue %d", number)
	}
	return slices.Clone(i.Labels), nil
}

// EditLabels implements Client.
func (f *Fake) EditLabels(_ context.Context, number int, add, remove []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	i, ok := f.Issues[number]
	if !ok {
		return fmt.Errorf("no issue %d", number)
	}
	for _, r := range remove {
		i.Labels = slices.DeleteFunc(i.Labels, func(l string) bool { return l == r })
	}
	for _, a := range add {
		if !i.HasLabel(a) {
			i.Labels = append(i.Labels, a)
			f.Applied[number] = append(f.Applied[number], a)
		}
	}
	return nil
}

// LastApplied implements Client.
func (f *Fake) LastApplied(_ context.Context, number int, names []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	return lastOf(f.Applied[number], names), nil
}

// Comment implements Client.
func (f *Fake) Comment(_ context.Context, number int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	f.Comments[number] = append(f.Comments[number], body)
	return nil
}

// LatestCommentBy implements Client.
func (f *Fake) LatestCommentBy(_ context.Context, target Target, number int, _ string) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return time.Time{}, f.Err
	}
	return f.LastSpoke[fmt.Sprintf("%s-%d", target, number)], nil
}

// Say records a comment from the watched user on a thread.
func (f *Fake) Say(target Target, number int, at time.Time, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s-%d", target, number)
	f.Said[key] = append(f.Said[key], Comment{At: at, Where: key, Body: body})
	if at.After(f.LastSpoke[key]) {
		f.LastSpoke[key] = at
	}
}

// CommentsBy implements Client.
func (f *Fake) CommentsBy(_ context.Context, target Target, number int, _ string, since time.Time) ([]Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	var out []Comment
	for _, c := range f.Said[fmt.Sprintf("%s-%d", target, number)] {
		if c.At.After(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

// StandingPR implements Client.
func (f *Fake) StandingPR(_ context.Context, _, _ string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.StandingErr != nil {
		return 0, f.StandingErr
	}
	switch len(f.Standing) {
	case 0:
		return 0, ErrNoStandingPR
	case 1:
		return f.Standing[0], nil
	default:
		return 0, fmt.Errorf("%w: %v", ErrManyStandingPRs, f.Standing)
	}
}

// EnsureLabel implements Client.
func (f *Fake) EnsureLabel(_ context.Context, name, _, description string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	f.Created[name] = description
	return nil
}

// Checks implements Client.
func (f *Fake) Checks(_ context.Context, number int) ([]Check, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	if seq := f.ChecksSeq[number]; len(seq) > 0 {
		f.ChecksSeq[number] = seq[1:]
		return seq[0], nil
	}
	return f.ChecksBy[number], nil
}

// PRCommits implements Client.
func (f *Fake) PRCommits(_ context.Context, number int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	return f.Commits[number], nil
}

// MergedInto implements Client.
func (f *Fake) MergedInto(_ context.Context, base string, limit int) ([]MergedPR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	prs := f.MergedPRs[base]
	if len(prs) > limit {
		prs = prs[:limit]
	}
	return prs, nil
}

// PRHeadSHA implements Client.
func (f *Fake) PRHeadSHA(_ context.Context, number int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	if seq := f.HeadSeq[number]; len(seq) > 0 {
		f.HeadSeq[number] = seq[1:]
		return seq[0], nil
	}
	return f.HeadSHA[number], nil
}

// BehindBy implements Client.
func (f *Fake) BehindBy(_ context.Context, _, head string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return 0, f.Err
	}
	return f.Behind[head], nil
}

// PRState implements Client.
func (f *Fake) PRState(_ context.Context, number int) (PRState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	if s, ok := f.States[number]; ok {
		return s, nil
	}
	return PROpen, nil
}

// Merge implements Client.
func (f *Fake) Merge(_ context.Context, number int, wantSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.MergeErr != nil {
		return f.MergeErr
	}
	if want, ok := f.HeadSHA[number]; ok && wantSHA != "" && want != wantSHA {
		return fmt.Errorf("head moved: have %s, want %s", want, wantSHA)
	}
	f.Merged = append(f.Merged, number)
	return nil
}

// DeleteBranch implements Client.
func (f *Fake) DeleteBranch(_ context.Context, branch string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	f.DeletedBranches = append(f.DeletedBranches, branch)
	return nil
}

// CreatePR implements Client.
func (f *Fake) CreatePR(_ context.Context, _, _, title, body string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return 0, f.Err
	}
	n := 1000 + len(f.Issues)
	f.Issues[n] = &Issue{Number: n, Title: title}
	f.Bodies[n] = body
	f.Standing = append(f.Standing, n)
	return n, nil
}

var _ Client = (*Fake)(nil)

// PRBody implements Client.
func (f *Fake) PRBody(_ context.Context, number int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	return f.Bodies[number], nil
}

// UpdatePRBody implements Client.
func (f *Fake) UpdatePRBody(_ context.Context, number int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.Bodies == nil {
		f.Bodies = map[int]string{}
	}
	f.Bodies[number] = body
	return nil
}

// PRForBranch implements Client.
func (f *Fake) PRForBranch(_ context.Context, branch string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return 0, f.Err
	}
	return f.PRByBranch[branch], nil
}

// UpdateBranch implements Client. A successful update moves the head to a new
// commit that is no longer behind, as GitHub's merge commit would.
func (f *Fake) UpdateBranch(_ context.Context, number int, wantSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.Conflicting[number] {
		return ErrUpdateConflict
	}
	if have := f.HeadSHA[number]; wantSHA != "" && have != "" && have != wantSHA {
		return fmt.Errorf("head moved: have %s, want %s", have, wantSHA)
	}
	f.Updated = append(f.Updated, number)
	f.HeadSHA[number] = fmt.Sprintf("%s+%d", f.HeadSHA[number], len(f.Updated))
	return nil
}

// MergeableState implements Client.
func (f *Fake) MergeableState(_ context.Context, number int) (Mergeable, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	if f.Conflicting[number] {
		return MergeableConflict, nil
	}
	return MergeableClean, nil
}

// RerunFailed implements Client.
func (f *Fake) RerunFailed(_ context.Context, sha string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return 0, f.Err
	}
	f.Reran = append(f.Reran, sha)
	if f.NothingToRerun {
		return 0, nil
	}
	return 1, nil
}

// FailedLogs implements Client.
func (f *Fake) FailedLogs(_ context.Context, _ string, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Logs, f.Err
}
