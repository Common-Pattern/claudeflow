package verify

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const (
	maxFailures = 40
	tailLines   = 40
	maxLine     = 300
)

var (
	ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	// failure is kept narrow. A passing test suite prints plenty of errors it
	// provoked on purpose; what matters is what a tool reports as failed.
	failure = regexp.MustCompile(`\bFAIL(ED|URE)?\b|[✗×✘]|\berror TS\d+|\berror(\[\w+\])?: |\bERROR\b|^panic: |\bFailed: `)
)

// summarise prints what an agent needs from a failed check's output: the
// lines that name a failure, numbered so it can read around them, and the end.
func summarise(out io.Writer, path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(ansi.ReplaceAllString(string(raw), ""), "\n"), "\n")
	tail := max(0, len(lines)-tailLines)

	seen := map[string]bool{}
	var found []string
	more := 0
	for i, l := range lines[:tail] {
		l = strings.TrimSpace(l)
		if !failure.MatchString(l) || seen[l] {
			continue
		}
		seen[l] = true
		if len(found) == maxFailures {
			more++
			continue
		}
		found = append(found, fmt.Sprintf("%d: %s", i+1, clip(l)))
	}
	if len(found) > 0 {
		fmt.Fprintf(out, "\nLines that report a failure, by line number:\n%s\n", strings.Join(found, "\n"))
		if more > 0 {
			fmt.Fprintf(out, "(%d more)\n", more)
		}
	}
	fmt.Fprintf(out, "\nLast %d lines:\n", len(lines)-tail)
	for _, l := range lines[tail:] {
		fmt.Fprintln(out, clip(strings.TrimRight(l, "\r ")))
	}
	fmt.Fprintln(out)
}

func clip(l string) string {
	if r := []rune(l); len(r) > maxLine {
		return string(r[:maxLine]) + "…"
	}
	return l
}
