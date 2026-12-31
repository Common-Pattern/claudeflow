package forge

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// LandedMarker heads the list of merged pull requests claudeflow maintains on
// the standing pull request.
const LandedMarker = "<!-- claudeflow:landed -->"

const landedHeading = "## Landed"

var (
	// landedBlock matches exactly what WithLanded writes, so the block ends at
	// the first line that is not one of its own. A block someone has reworked
	// no longer matches past its marker, and what they wrote is left alone.
	landedBlock = regexp.MustCompile(regexp.QuoteMeta(LandedMarker) + `\n(?:` + landedHeading + `\n\n(?:- #\d+ .*(?:\n|$))*)?`)
	// prBullet matches a list item about a pull request, by its number.
	prBullet = regexp.MustCompile(`(?m)^[ \t]*[-*+][ \t]+#(\d+)\b.*$`)
	// titleCloses matches every form of closing reference GitHub reads in a
	// body, including the ones closingRef does not look for.
	titleCloses = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+[\w./-]*#\d+`)
)

// WithLanded returns body with its landed section listing prs, one line each.
//
// Lines already in the section stay, even for pull requests not in prs: the
// caller can only look back so far. A pull request that has a list item of its
// own elsewhere in the body is left out, because someone has described it
// better than its title does.
func WithLanded(body string, prs []MergedPR) string {
	lines := map[int]string{}
	at := landedBlock.FindStringIndex(body)
	before, after := body, ""
	if at != nil {
		for n, line := range prBullets(body[at[0]:at[1]]) {
			lines[n] = line
		}
		before, after = body[:at[0]], body[at[1]:]
	} else if i := strings.Index(body, ClosesMarker); i >= 0 {
		before, after = body[:i], body[i:]
	}

	for _, pr := range prs {
		lines[pr.Number] = landedLine(pr)
	}
	for _, part := range []string{before, after} {
		for n := range prBullets(part) {
			delete(lines, n)
		}
	}
	if len(lines) == 0 && at == nil {
		return body
	}

	var parts []string
	if before = strings.TrimRight(before, "\n"); before != "" {
		parts = append(parts, before)
	}
	if len(lines) > 0 {
		numbers := make([]int, 0, len(lines))
		for n := range lines {
			numbers = append(numbers, n)
		}
		slices.Sort(numbers)
		block := LandedMarker + "\n" + landedHeading + "\n"
		for _, n := range numbers {
			block += "\n" + lines[n]
		}
		parts = append(parts, block)
	}
	if after = strings.TrimLeft(after, "\n"); after != "" {
		return strings.Join(append(parts, after), "\n\n")
	}
	return strings.Join(parts, "\n\n") + "\n"
}

// prBullets returns the list items about pull requests in text, by number.
func prBullets(text string) map[int]string {
	out := map[int]string{}
	for _, m := range prBullet.FindAllStringSubmatch(text, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			out[n] = m[0]
		}
	}
	return out
}

// landedLine describes one merged pull request, with the issues it closes.
func landedLine(pr MergedPR) string {
	line := fmt.Sprintf("- #%d %s", pr.Number, inertTitle(pr.Title))
	var refs []string
	for _, n := range ClosingRefs(pr.Body) {
		ref := fmt.Sprintf("#%d", n)
		// Titles often end in "(#12)" already.
		if !regexp.MustCompile(ref + `\b`).MatchString(line) {
			refs = append(refs, ref)
		}
	}
	if len(refs) > 0 {
		line += " (" + strings.Join(refs, ", ") + ")"
	}
	return line
}

// inertTitle makes a pull request's title safe to repeat in a body.
//
// GitHub acts on text in a body that it leaves alone in a title: "fix #12"
// would close issue 12 when the standing pull request merges, "@org/team"
// would notify a team, and "<form>" would vanish as HTML.
func inertTitle(title string) string {
	title = titleCloses.ReplaceAllStringFunc(title, func(ref string) string {
		return strings.Join(strings.Fields(strings.Replace(ref, "#", " issue ", 1)), " ")
	})
	// Code spans are already inert, and would show an escape literally.
	parts := strings.Split(title, "`")
	for i := range parts {
		if i%2 == 0 || i == len(parts)-1 {
			parts[i] = strings.NewReplacer("<", "&lt;", "@", "@\u200b").Replace(parts[i])
		}
	}
	return strings.Join(strings.Fields(strings.Join(parts, "`")), " ")
}
