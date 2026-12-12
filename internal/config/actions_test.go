package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestActionsOffByDefault(t *testing.T) {
	cfg, err := Parse([]byte(minimal), "/checkout")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Actions.Enabled() {
		t.Error("actions are on without actions.runner")
	}
}

func TestActionsSpritesDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal+`
actions:
  runner: sprites
  parallelism: 8
  sprites:
    org: acme-sprites
  bake:
    script: ci/bake.sh
`), "/checkout")
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Actions
	if !a.Enabled() || a.Sprites.Org != "acme-sprites" || a.Parallelism != 8 {
		t.Errorf("actions = %+v", a)
	}
	if strings.Join(a.Labels, " ") != "self-hosted Linux X64" || a.Max != 4 || a.Idle != 5*time.Minute {
		t.Errorf("defaults not applied: %+v", a)
	}
	if a.Bake.Every != 7*24*time.Hour {
		t.Errorf("bake.every = %s", a.Bake.Every)
	}
}

func TestActionsRejects(t *testing.T) {
	for name, block := range map[string]string{
		"unknown runner":    "runner: lambda\n  sprites: {org: x}",
		"no org":            "runner: sprites",
		"no self-hosted":    "runner: sprites\n  sprites: {org: x}\n  labels: [linux]",
		"script outside":    "runner: sprites\n  sprites: {org: x}\n  bake: {script: ../bake.sh}",
		"watch alone":       "runner: sprites\n  sprites: {org: x}\n  bake: {watch: [go.sum]}",
		"negative parallel": "runner: sprites\n  sprites: {org: x}\n  parallelism: -1",
		"zero cpus":         "runner: sprites\n  sprites: {org: x, cpus: 0}",
	} {
		_, err := Parse([]byte(minimal+"actions:\n  "+block+"\n"), "/checkout")
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want invalid", name, err)
		}
	}
}

// A repository whose issues claudeflow does not work can still have it run
// its Actions jobs: no Compose file, no user.
func TestActionsOnlyConfig(t *testing.T) {
	cfg, err := Parse([]byte("repo: acme/tools\nactions:\n  runner: sprites\n  sprites:\n    org: x\n"), "/checkout")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorksIssues() || !cfg.Actions.Enabled() {
		t.Errorf("WorksIssues = %v, Actions = %v", cfg.WorksIssues(), cfg.Actions.Enabled())
	}
}
