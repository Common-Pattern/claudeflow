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

func TestActionsPodman(t *testing.T) {
	cfg, err := Parse([]byte(minimal+"actions:\n  runner: podman\n  max: 2\n  limits: {cpus: 6, ramGB: 10}\n"), "/checkout")
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Actions; !a.Enabled() || a.Limits.CPUs != 6 || a.Limits.RAM != 10 {
		t.Errorf("actions = %+v", a)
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
		"podman and org":    "runner: podman\n  sprites: {org: x}",
		"podman and bake":   "runner: podman\n  bake: {script: ci/bake.sh}",
		"podman negative":   "runner: podman\n  limits: {ramGB: -1}",
		"sprites and size":  "runner: sprites\n  sprites: {org: x}\n  limits: {cpus: 2}",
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

// Containers on this host are limited unless the configuration says 0.
func TestSandboxLimits(t *testing.T) {
	const box = "sandbox:\n  kind: container\n  image: localhost/x\n"
	for extra, want := range map[string]ContainerLimits{
		"":                       defaultLimits,
		"  limits: {ramGB: 6}\n": {CPUs: 8, CPUShares: 512, RAM: 6},
		"  limits: {cpus: 0, cpuShares: 0, ramGB: 0}\n": {},
	} {
		cfg, err := Parse([]byte(minimal+box+extra), "/checkout")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Sandbox.Limits != want {
			t.Errorf("%q: limits = %+v, want %+v", extra, cfg.Sandbox.Limits, want)
		}
	}
	if _, err := Parse([]byte(minimal+"sandbox:\n  limits: {ramGB: 6}\n"), "/checkout"); !errors.Is(err, ErrInvalid) {
		t.Errorf("limits on a sandbox that cannot apply them: err = %v", err)
	}
	if _, err := Parse([]byte(minimal+box+"  limits: {cpuShares: 1}\n"), "/checkout"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a weight the kernel refuses: err = %v", err)
	}
	if got := strings.Join(ContainerLimits{CPUs: 4, CPUShares: 512, RAM: 6}.Args(), " "); got != "--cpu-period=100000 --cpu-quota=400000 --cpu-shares=512 --memory=6g --memory-swap=6g" {
		t.Errorf("args = %s", got)
	}
}
