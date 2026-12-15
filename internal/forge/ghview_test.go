package forge

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// gh's subcommands return a different shape from the REST API: the author is
// nested under "author", not "user", and a review carries submittedAt where a
// comment carries createdAt.
func TestGhViewCommentShape(t *testing.T) {
	raw := []byte(`{
	  "comments": [{"author": {"login": "alice"}, "createdAt": "2026-08-25T10:14:12Z"}],
	  "reviews":  [{"author": {"login": "alice"}, "submittedAt": "2026-09-05T09:12:18Z"}]
	}`)
	var view struct {
		Comments []ghViewComment `json:"comments"`
		Reviews  []ghViewComment `json:"reviews"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(view.Comments) != 1 || len(view.Reviews) != 1 {
		t.Fatalf("decoded %d comments and %d reviews, want 1 each", len(view.Comments), len(view.Reviews))
	}
	if view.Comments[0].Author.Login != "alice" {
		t.Errorf("comment author = %q, want alice", view.Comments[0].Author.Login)
	}
	wantComment := time.Date(2026, 8, 25, 10, 14, 12, 0, time.UTC)
	if got := view.Comments[0].at(); !got.Equal(wantComment) {
		t.Errorf("comment at() = %v, want %v", got, wantComment)
	}
	// A review has a null createdAt; reading only that field would miss it.
	wantReview := time.Date(2026, 9, 5, 9, 12, 18, 0, time.UTC)
	if got := view.Reviews[0].at(); !got.Equal(wantReview) {
		t.Errorf("review at() = %v, want %v — submittedAt is the review's timestamp", got, wantReview)
	}
}

func TestGhViewCommentMissingTimestamps(t *testing.T) {
	var c ghViewComment
	if got := c.at(); !got.IsZero() {
		t.Errorf("at() = %v on an empty comment, want zero", got)
	}
}

// gh normalises bot logins, reporting "vercel" where REST reports "vercel[bot]".
// Both spellings must fail to match a human's login.
func TestGhViewBotLoginsDoNotMatchAUser(t *testing.T) {
	raw := []byte(`{"comments": [
	  {"author": {"login": "vercel"}, "createdAt": "2026-09-10T00:00:00Z"},
	  {"author": {"login": "copilot-pull-request-reviewer"}, "createdAt": "2026-09-11T00:00:00Z"}
	]}`)
	var view struct {
		Comments []ghViewComment `json:"comments"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, c := range view.Comments {
		if c.Author.Login == "alice" {
			t.Errorf("bot login %q matched the configured user", c.Author.Login)
		}
	}
}

// The shape is what gh 2.103 returns for `issue list --json blockedBy`: the
// blocker's repository only appears in its URL.
func TestDecodeIssuesReadsBlockers(t *testing.T) {
	raw := []byte(`[{"number": 9, "title": "t", "createdAt": "2026-11-01T00:00:00Z", "labels": [],
	  "blockedBy": {"nodes": [
	    {"id": "I_1", "number": 4, "state": "OPEN", "title": "x", "url": "https://github.com/o/n/issues/4"},
	    {"id": "I_2", "number": 7, "state": "CLOSED", "title": "y", "url": "https://github.com/other/repo/issues/7"}
	  ], "totalCount": 2}}]`)
	issues, err := decodeIssues(raw)
	if err != nil {
		t.Fatalf("decodeIssues: %v", err)
	}
	want := []Blocker{{Number: 4, Repo: "o/n", Open: true}, {Number: 7, Repo: "other/repo", Open: false}}
	got := issues[0].BlockedBy
	if len(got) != len(want) {
		t.Fatalf("BlockedBy = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("BlockedBy[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// gh reports a head GitHub has scheduled nothing on yet as a failure. That is
// an empty set of checks, not an error: right after a push or a branch update
// it is the normal state, and slotbooks #646 was labelled blocked over it.
func TestNoChecksYet(t *testing.T) {
	err := errors.New("gh pr checks 646 --repo Common-Pattern/slotbooks --json name,state,bucket: no checks reported on the 'claude/build-643' branch")
	if !noChecksYet(err) {
		t.Errorf("noChecksYet(%q) = false, want true", err)
	}
	for _, other := range []error{nil, errors.New("gh pr checks 646: HTTP 502: Bad Gateway")} {
		if noChecksYet(other) {
			t.Errorf("noChecksYet(%v) = true, want false", other)
		}
	}
}
