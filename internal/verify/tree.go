package verify

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// snapshot names the worktree's present contents, new files included and
// ignored ones not, as a git tree. A commit does not change it. It works in a
// copy of the index, so what the agent has staged is left alone. Empty when
// git cannot say.
func snapshot(ctx context.Context, dir string) string {
	index, err := git(ctx, dir, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(index) {
		index = filepath.Join(dir, index)
	}
	tmp, err := os.MkdirTemp("", "claudeflow-index-*")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(tmp)
	own := filepath.Join(tmp, "index")
	// The copy carries git's record of unchanged files, which spares it
	// reading them all again. Without an index yet, git starts an empty one.
	if raw, err := os.ReadFile(index); err == nil {
		if err := os.WriteFile(own, raw, 0o600); err != nil {
			return ""
		}
	}
	env := []string{"GIT_INDEX_FILE=" + own}
	if _, err := git(ctx, dir, env, "add", "-A", "."); err != nil {
		return ""
	}
	tree, err := git(ctx, dir, env, "write-tree")
	if err != nil {
		return ""
	}
	return tree
}

// changes lists the files that differ between two snapshots. Two that cannot
// be compared are taken as the same.
func changes(ctx context.Context, dir, from, to string) []string {
	if from == "" || to == "" || from == to {
		return nil
	}
	out, err := git(ctx, dir, nil, "diff", "--name-only", "--no-renames", from, to)
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func some(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:n], ", "), len(names)-n)
}
