package forge

import (
	"slices"
	"strings"
	"testing"
)

func TestWithLandedGoesAboveTheClosingBlock(t *testing.T) {
	body := WithClosingRefs("Opened by claudeflow.\n\n- #718 reworks the nav bar.", []int{728}) + "\ntrailing note\n"
	got := WithLanded(body, []MergedPR{
		{Number: 729, Title: "Assign a plan version", Body: "Closes #728"},
		{Number: 718, Title: "Nav bar"},
		{Number: 702, Title: "No issue"},
	})
	want := "Opened by claudeflow.\n\n- #718 reworks the nav bar.\n\n" +
		LandedMarker + "\n## Landed\n\n- #702 No issue\n- #729 Assign a plan version (#728)\n\n" +
		ClosesMarker + "\nFixes #728\n\ntrailing note\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestWithLandedIsStableAndAccumulates(t *testing.T) {
	for _, base := range []string{"", "intro", WithClosingRefs("intro", []int{1})} {
		body := WithLanded(base, []MergedPR{{Number: 5, Title: "five"}})
		if again := WithLanded(body, []MergedPR{{Number: 5, Title: "five"}}); again != body {
			t.Errorf("a second pass changed the body:\n%q\n%q", body, again)
		}
		body = WithLanded(body, []MergedPR{{Number: 7, Title: "seven"}})
		if !strings.Contains(body, "- #5 five\n- #7 seven\n") {
			t.Errorf("lines did not accumulate:\n%s", body)
		}
		// Landing adds to the closing block of a body that has the list.
		body = WithClosingRefs(body, []int{9})
		if again := WithLanded(body, []MergedPR{{Number: 7, Title: "seven"}}); again != body {
			t.Errorf("unstable after a closing reference:\n%q\n%q", body, again)
		}
	}
}

func TestWithLandedYieldsToHandwriting(t *testing.T) {
	prs := []MergedPR{{Number: 5, Title: "five"}}
	body := WithLanded("intro", prs)

	// Text typed straight under the list survives.
	if got := WithLanded(body+"a note\n", prs); !strings.Contains(got, "- #5 five\n\na note\n") {
		t.Errorf("lost the text after the list:\n%s", got)
	}
	// Describing a pull request by hand takes it off the list.
	if got := WithLanded("- #5 described properly\n\n"+body, prs); strings.Contains(got, "five") {
		t.Errorf("listed a pull request twice:\n%s", got)
	}
	// So does renaming the heading, which makes the whole list theirs.
	renamed := strings.Replace(body, "## Landed", "## Changes", 1)
	if got := WithLanded(renamed, prs); strings.Count(got, "- #5") != 1 || !strings.Contains(got, "## Changes") {
		t.Errorf("did not leave a renamed list alone:\n%s", got)
	}
}

func TestWithLandedNothingIsANoOp(t *testing.T) {
	if got := WithLanded("unchanged", nil); got != "unchanged" {
		t.Errorf("got %q", got)
	}
}

func TestLandedLineNamesEachIssueOnce(t *testing.T) {
	got := landedLine(MergedPR{Number: 702, Title: "Add recipes (#490)", Body: "Closes #490\nCloses #49"})
	if want := "- #702 Add recipes (#490) (#49)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLandedTitlesAreInert(t *testing.T) {
	for title, want := range map[string]string{
		"Fix #12: crash":             "Fix issue 12: crash",
		"closes: other/repo#3":       "closes: other/repo issue 3",
		"Pre-bundle Drizzle (#730)":  "Pre-bundle Drizzle (#730)",
		"Update @org/lint":           "Update @\u200borg/lint",
		"Permit <form> and `<form>`": "Permit &lt;form> and `<form>`",
		"stray ` then <b>":           "stray ` then &lt;b>",
	} {
		if got := inertTitle(title); got != want {
			t.Errorf("inertTitle(%q) = %q, want %q", title, got, want)
		}
	}
	body := WithLanded("intro", []MergedPR{{Number: 5, Title: "Fix #12", Body: "Closes #4"}})
	if refs := ClosingRefs(body); !slices.Equal(refs, nil) {
		t.Errorf("the list closes %v", refs)
	}
}
