package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Common-Pattern/claudeflow/internal/config"
)

// configSource says where a configuration was read from.
//
// A project's claudeflow.yaml is read as it is committed on the integration
// branch, not as it stands in the checkout claudeflow runs in. The checkout
// is wherever its operator last left it — a feature branch, an edit in
// progress — and the branch is what every run and every bake starts from. A
// change to the configuration then reaches the supervisor the way a change
// to the code reaches a run: by landing.
//
// The checkout's file is still what finds the project: it says where the
// repository is and which branch integrates, and nothing else of it is used
// while the branch has a copy.
type configSource struct {
	// File is the configuration file found in, or given to, this directory.
	File string
	// Root, Rel and Ref locate the committed copy: the repository, the
	// file's path in it, and the remote-tracking branch. Empty when the
	// working file was used.
	Root, Rel, Ref string
	// Raw is what the configuration was parsed from.
	Raw []byte
	// Note says why the working file was used when there was a committed
	// copy to use instead.
	Note string
}

// String names the source for doctor and the log.
func (s configSource) String() string {
	if s.Ref != "" {
		return fmt.Sprintf("%s as committed on %s", s.Rel, s.Ref)
	}
	return s.File
}

// loadConfig returns the configuration and where it came from.
//
// The source is part of the answer: `doctor` names it, so that a config
// edited in one place and read from another — the usual shape of "but I
// changed that" — is visible rather than inferred.
//
// A file given with -c is read as it is: naming one is asking for exactly
// that file.
// fetchBeforeLoad makes loadConfig fetch the integration branch before
// reading the committed configuration. serve sets it: a service started from
// a checkout nobody has fetched lately would otherwise run a configuration
// that is out of date, until its first check a minute later.
var fetchBeforeLoad bool

func loadConfig(path string) (config.Config, configSource, error) {
	if path != "" {
		cfg, err := config.Load(path)
		return cfg, configSource{File: path}, err
	}
	for _, candidate := range []string{"claudeflow.yaml", "claudeflow.yml", ".claudeflow.yaml"} {
		if _, err := os.Stat(candidate); err == nil {
			return loadCommitted(context.Background(), candidate)
		}
	}
	// Wraps fs.ErrNotExist so callers can tell "there is none" from "there is
	// one and it is wrong" — a distinction doctor reports differently.
	return config.Config{}, configSource{}, fmt.Errorf("no config file found; run claudeflow init, or pass -c: %w", fs.ErrNotExist)
}

// loadCommitted reads file's committed copy on the integration branch, and
// the file itself when there is none or it is unusable.
func loadCommitted(ctx context.Context, file string) (config.Config, configSource, error) {
	src := configSource{File: file}
	raw, err := os.ReadFile(file)
	if err != nil {
		return config.Config{}, src, fmt.Errorf("read config: %w", err)
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return config.Config{}, src, err
	}
	dir := filepath.Dir(abs)
	working := func(note string) (config.Config, configSource, error) {
		src.Root, src.Rel, src.Ref, src.Raw, src.Note = "", "", "", raw, note
		cfg, err := config.Parse(raw, dir)
		return cfg, src, err
	}

	root, branch := locate(raw, dir)
	rel, err := relativeTo(ctx, root, abs)
	if err != nil {
		return working("")
	}
	ref := "origin/" + branch
	if fetchBeforeLoad {
		// A long-running command reads the branch as it is now, not as this
		// checkout last happened to fetch it. Failing to fetch leaves the
		// copy already fetched, which is what there would be without this.
		_, _ = gitOut(ctx, root, "fetch", "--prune", "--quiet")
	}
	committed, err := gitShow(ctx, root, ref+":"+rel)
	if err != nil {
		// Not committed there yet, or the branch is not fetched: the file in
		// the checkout is all there is.
		return working("")
	}
	cfg, perr := config.Parse(committed, dir)
	if perr != nil {
		cfg, wsrc, werr := working(fmt.Sprintf("%s on %s is unusable (%v); using the checkout's copy", rel, ref, perr))
		if werr != nil {
			// Neither works; the committed copy's error is the one that will
			// matter once the checkout catches up.
			return cfg, wsrc, fmt.Errorf("%s on %s: %w", rel, ref, perr)
		}
		return cfg, wsrc, nil
	}
	src.Root, src.Rel, src.Ref, src.Raw = root, rel, ref, committed
	return cfg, src, nil
}

// locate reads only what is needed to find the committed copy from a working
// file: the repository root and the integration branch. It is lenient on
// purpose: the working file may be one the current claudeflow no longer
// accepts, and it is the committed one that has to be right.
func locate(raw []byte, dir string) (root, branch string) {
	var c struct {
		Branches struct {
			Base        string `yaml:"base"`
			Integration string `yaml:"integration"`
		} `yaml:"branches"`
		Paths struct {
			Root string `yaml:"root"`
		} `yaml:"paths"`
	}
	_ = yaml.Unmarshal(raw, &c)
	branch = c.Branches.Integration
	if branch == "" {
		branch = c.Branches.Base
	}
	if branch == "" {
		branch = config.Default().Branches.Base
	}
	root = c.Paths.Root
	if root == "" {
		root = dir
	} else if !filepath.IsAbs(root) {
		root = filepath.Join(dir, root)
	}
	return root, branch
}

// relativeTo is file's path inside the repository at root, as git names it.
func relativeTo(ctx context.Context, root, file string) (string, error) {
	top, err := gitOut(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top, err = filepath.EvalSymlinks(top)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(file)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(top, resolved)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", errors.New("the config file is outside the repository")
	}
	return filepath.ToSlash(rel), nil
}

// changed fetches and returns the committed copy when it now differs from
// what s was parsed from, with the error parsing it gives: nil when the copy
// is usable. A source that is not a committed copy never changes.
func (s configSource) changed(ctx context.Context) (raw []byte, parseErr, err error) {
	if s.Ref == "" {
		return nil, nil, nil
	}
	if _, err := gitOut(ctx, s.Root, "fetch", "--prune", "--quiet"); err != nil {
		return nil, nil, err
	}
	raw, err = gitShow(ctx, s.Root, s.Ref+":"+s.Rel)
	if err != nil || bytes.Equal(raw, s.Raw) {
		return nil, nil, err
	}
	_, parseErr = config.Parse(raw, filepath.Dir(mustAbs(s.File)))
	return raw, parseErr, nil
}

func mustAbs(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func gitShow(ctx context.Context, root, object string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", root, "show", object)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git show %s: %w: %s", object, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func gitOut(ctx context.Context, root string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
