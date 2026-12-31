// Package config loads and validates a project's claudeflow configuration.
//
// Everything a project needs to say about itself lives in one YAML file:
// which repository, whose comments count as instructions, what the labels and
// branches are called, how much may run at once, and the hooks that bring a
// working environment up and tear it down. The orchestration itself is fixed;
// only these knobs move between projects.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is a project's complete claudeflow configuration.
type Config struct {
	// Repo is the GitHub repository in "owner/name" form.
	Repo string `yaml:"repo"`
	// User is the single account whose issue and PR comments are treated as
	// instructions. The agent comments on the same threads, so without this
	// filter it would answer itself indefinitely.
	User string `yaml:"user"`

	Labels   Labels   `yaml:"labels"`
	Branches Branches `yaml:"branches"`
	Limits   Limits   `yaml:"limits"`
	Slots    Slots    `yaml:"slots"`
	Compose  Compose  `yaml:"compose"`
	Hooks    Hooks    `yaml:"hooks"`
	Agent    Agent    `yaml:"agent"`
	Paths    Paths    `yaml:"paths"`
	Sandbox  Sandbox  `yaml:"sandbox"`
	Data     Data     `yaml:"data"`
	Actions  Actions  `yaml:"actions"`

	// Transcripts optionally serves run logs over HTTP, so that a comment can
	// link to one instead of naming a path on a machine the reader is not on.
	Transcripts Transcripts `yaml:"transcripts"`

	// RequiredChecks must be present and green before a pull request is
	// merged. An absent check counts as not passed, which is what stops a
	// merge landing before CI was scheduled at all.
	//
	// Empty means "every check the pull request reports, and at least one".
	RequiredChecks []string `yaml:"requiredChecks"`

	// Merge says who merges an issue's pull request once its checks are green:
	// MergeAuto for claudeflow, MergeHuman for the operator.
	Merge string `yaml:"merge"`
}

// Merge modes.
const (
	// MergeAuto lands a green pull request on the integration branch without
	// waiting for anyone.
	MergeAuto = "auto"
	// MergeHuman leaves a green pull request open for the operator. Their
	// comments and reviews on it start a revision run on the same branch, and
	// the issue is finished when they merge it.
	MergeHuman = "human"
)

// WorksIssues reports whether claudeflow works the repository's issues. A
// configuration without a Compose file only runs the repository's Actions
// jobs (actions:), and works no issues: every run needs the environment the
// Compose file describes.
func (c Config) WorksIssues() bool { return c.Compose.File != "" }

// HumanMerges reports whether a human merges each pull request.
func (c Config) HumanMerges() bool { return c.Merge == MergeHuman }

// Compose describes the environment stack a run gets.
//
// Every project must ship a Compose file. That is the environment contract:
// claudeflow brings the stack up before a run and takes it down afterwards,
// and each slot is its own Compose project, so isolation is namespacing rather
// than convention. It replaced a pair of shell hooks, which could name any
// command and so could also reach resources belonging to another run — the way
// a teardown script once destroyed a different checkout's database.
type Compose struct {
	// File is the Compose file, relative to Paths.Root.
	File string `yaml:"file"`
	// Profiles are Compose profiles to enable for every run.
	Profiles []string `yaml:"profiles"`
	// ProjectPrefix names the per-slot Compose projects: "<prefix>-<slot>".
	ProjectPrefix string `yaml:"projectPrefix"`
	// Bin overrides the compose command, already split, for a host where
	// detection picks the wrong one.
	//
	// Naming an implementation here is preferable to configuring the container
	// engine's default provider, which is a host-level setting shared by
	// everything else on the machine — CI included. A tool should change its
	// own behaviour, not the host's.
	Bin []string `yaml:"bin"`
	// Env is set on every compose invocation, for whatever the chosen
	// implementation needs to find the engine.
	Env map[string]string `yaml:"env"`
	// ReadyTimeout bounds the wait for every service to become healthy.
	ReadyTimeout time.Duration `yaml:"readyTimeout"`
	// Expose maps a service name to the container port the agent should reach
	// it on. After the stack is ready, claudeflow asks Compose which host port
	// each landed on and passes it as CLAUDEFLOW_URL_<SERVICE>.
	//
	// This is what lets a Compose file publish ephemeral ports. Nothing then
	// does port arithmetic, and a run cannot collide with another run, with a
	// developer's own stack, or with anything else on the host.
	Expose map[string]int `yaml:"expose"`
	// Host is what the agent should dial. Defaults to localhost; set it to a
	// reachable hostname where a browser runs elsewhere.
	Host string `yaml:"host"`
}

// URLHost returns the hostname to build service URLs from.
func (c Compose) URLHost() string {
	if c.Host == "" {
		return "localhost"
	}
	return c.Host
}

// Project returns the Compose project name for a slot.
func (c Compose) Project(slot int) string {
	prefix := c.ProjectPrefix
	if prefix == "" {
		prefix = "cf"
	}
	return fmt.Sprintf("%s-%d", prefix, slot)
}

// Labels names the labels that carry the state machine. They are configurable
// because label vocabulary is a house style, not a mechanism.
type Labels struct {
	// Queued is applied by a human and means "this issue is the agent's".
	//
	// It is never removed. It marks membership, not state: the other labels
	// carry what is happening. Swapping it for Working on every claim and back
	// on every resolution produced constant churn on the issue's timeline for
	// no information, and left an issue looking un-owned the moment a run
	// started.
	Queued string `yaml:"queued"`
	// Working is the claim. Swapping Queued for Working is the lock.
	Working string `yaml:"working"`
	// Landed means the work is merged into the integration branch.
	Landed string `yaml:"landed"`
	// Question means the agent asked something and is waiting on a reply.
	Question string `yaml:"question"`
	// Blocked means something broke, as distinct from Question.
	Blocked string `yaml:"blocked"`
	// Review means the pull request is green and waiting for the operator to
	// merge it or ask for changes. Used only when a human merges.
	Review string `yaml:"review"`
	// Planning, alongside Queued, inverts the run into conversation only.
	Planning string `yaml:"planning"`
}

// All returns every configured label, in a stable order.
func (l Labels) All() []string {
	return []string{l.Queued, l.Working, l.Landed, l.Question, l.Blocked, l.Review, l.Planning}
}

// Resolution returns the labels that end a run, which a re-queue must clear.
func (l Labels) Resolution() []string {
	return []string{l.Landed, l.Question, l.Blocked, l.Review}
}

// IsQueued reports whether an issue is waiting to be worked: it belongs to the
// agent, nothing is running on it, and it carries no outcome.
func (l Labels) IsQueued(labels []string) bool {
	has := func(name string) bool {
		for _, x := range labels {
			if x == name {
				return true
			}
		}
		return false
	}
	if !has(l.Queued) || has(l.Working) {
		return false
	}
	for _, r := range l.Resolution() {
		if has(r) {
			return false
		}
	}
	return true
}

// Branches names the two branches the workflow moves work between.
type Branches struct {
	// Base is what the integration branch eventually merges into, and is never
	// touched by the agent. Usually "main".
	Base string `yaml:"base"`
	// Integration is where the agent lands work and where a human tests it.
	// Equal to Base for projects with no staging branch.
	Integration string `yaml:"integration"`
	// Prefix is prepended to every branch the agent creates.
	Prefix string `yaml:"prefix"`
}

// SingleBranch reports whether the project lands directly on its base branch,
// in which case there is no standing integration pull request to maintain.
func (b Branches) SingleBranch() bool { return b.Base == b.Integration }

// Limits caps what may run at once and for how long.
type Limits struct {
	// MaxBuilds is how many slot-holding runs may be live at once.
	MaxBuilds int `yaml:"maxBuilds"`
	// MaxPlanning is budgeted separately: planning runs hold no slot and
	// finish in minutes, so queueing them behind builds would turn a
	// conversation into a day.
	MaxPlanning int `yaml:"maxPlanning"`

	BuildTimeout time.Duration `yaml:"buildTimeout"`
	PlanTimeout  time.Duration `yaml:"planTimeout"`

	// RateLimitBackoff is how long dispatch pauses after the agent CLI reports
	// a usage limit. Plan capacity is shared with the operator's own sessions,
	// so a run that retries into a limit takes capacity from the person it is
	// working for.
	RateLimitBackoff time.Duration `yaml:"rateLimitBackoff"`

	// FixAttempts is how many times a run may push a fix at failing CI, or a
	// resolution of a conflict with the integration branch, before giving up.
	FixAttempts int `yaml:"fixAttempts"`
}

// Slots describes the pool of isolated environments runs are allocated from.
//
// A slot is whatever the project needs it to be: a port block and a database,
// a container set, a cloud namespace. claudeflow only allocates the number and
// hands it to the hooks.
type Slots struct {
	// Min and Max bound the allocatable range, inclusive. A project that
	// reserves slot 0 for a stack of its own sets Min to 1.
	//
	// A slot is now only a number handed to the Compose file, which typically
	// uses it to offset published ports. Whether a slot is free is answered by
	// asking Compose whether that project has containers, so there is nothing
	// to configure.
	Min int `yaml:"min"`
	Max int `yaml:"max"`
}

// Hooks are the project-owned commands that remain. Each runs in the
// worktree with CLAUDEFLOW_SLOT, CLAUDEFLOW_WORKTREE, CLAUDEFLOW_BRANCH and
// CLAUDEFLOW_ISSUE in the environment.
//
// Environment setup is not here: that is the Compose file's job. These two are
// what runs against the checkout itself rather than against the stack.
type Hooks struct {
	// Install prepares a fresh worktree, typically a dependency install. It
	// runs before the stack comes up, because a Compose file that bind-mounts
	// the worktree needs its dependencies already in place.
	Install string `yaml:"install"`
	// Verify is the project's full check suite, named here so the skills can
	// refer to it without knowing the project.
	Verify string `yaml:"verify"`
	// Warm runs in a bake after Install, and only there, to fill the caches a
	// run would otherwise fill from cold: a build tool's cache, compiled
	// artifacts. It runs without the stack, so it can warm only what does not
	// need one. Its failure is logged and the bake kept, since a bake only
	// ever saves a run time.
	Warm string `yaml:"warm"`
}

// Agent describes how to invoke the coding agent.
type Agent struct {
	// Command is the agent CLI binary.
	Command string `yaml:"command"`
	// Model is passed through to it.
	Model string `yaml:"model"`
	// ExtraArgs are appended to every invocation.
	ExtraArgs []string `yaml:"extraArgs"`
	// SkillsDir overrides the skills shipped with claudeflow.
	SkillsDir string `yaml:"skillsDir"`
	// PromptNote is project context appended to every run's instructions, of
	// every kind. It is for what the agent cannot work out from the repository
	// and that holds only under claudeflow — the environment it was given, and
	// which of the project's own interactive tooling not to touch. It adds to
	// the shipped skills rather than replacing one, so it does not drift from
	// them the way a copied skill in SkillsDir would.
	PromptNote string `yaml:"promptNote"`
	// Env is extra environment for the run, expanded against the stack's
	// resolved addresses — CLAUDEFLOW_PORT_<SERVICE>, CLAUDEFLOW_HOST_<SERVICE>
	// and CLAUDEFLOW_URL_<SERVICE>.
	//
	// This is how a project points its own tooling at the run's containers.
	// Without it a test suite that refuses to guess its database — the correct
	// behaviour — has nothing to be told, and the run cannot verify anything.
	Env map[string]string `yaml:"env"`
}

// Paths locates the checkout and claudeflow's own state.
type Paths struct {
	// Root is the repository checkout runs are created from, and the one that
	// is fast-forwarded after a merge.
	Root string `yaml:"root"`
	// State holds run records, seen-markers and logs. Defaults to
	// <Root>/.claudeflow.
	State string `yaml:"state"`
	// Worktrees is where run worktrees are created. Defaults to
	// <State>/worktrees.
	Worktrees string `yaml:"worktrees"`
}

// Sandbox says where runs happen.
//
// "local", the default, runs every agent on this host: a worktree of
// Paths.Root, a Compose project per slot on the host's engine, and the agent as
// a host process with the operator's own credentials.
//
// "container" gives every run a fresh container instead. The run clones its
// branch inside it, brings the project's stack up on a podman nested inside
// it, and runs the agent inside it. Nothing the run does reaches the
// host except its log, its comment inbox and the GitHub branch it pushes; a
// run's leftovers cannot reach the next run, because the next run is a new
// container.
type Sandbox struct {
	// Kind is SandboxLocal, SandboxContainer or SandboxSprites.
	Kind string `yaml:"kind"`
	// Image is the image every run's container starts from. It must carry git,
	// podman with a compose provider, and the agent CLI; sandbox/Containerfile
	// is the reference, and a project adds its own toolchain on top.
	Image string `yaml:"image"`
	// Bin is the container engine on the host. Only podman is supported:
	// podman nested inside rootless podman is what gives a run its own stack
	// without root on the host.
	Bin string `yaml:"bin"`
	// Env names variables passed from claudeflow's own environment into every
	// run, by name only: the values never appear in a command line or a file.
	// Without a credential here, runs share this host's own Claude login.
	// Naming CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY gives runs that
	// instead. GitHub's token is passed without being listed: see the
	// README.
	Env []string `yaml:"env"`
	// Mounts is no longer supported, and is kept only to say so: it shared
	// caches with the host, which a baked image now holds instead.
	Mounts []string `yaml:"mounts"`
	// Remote is what a run clones and pushes. Defaults to the repository on
	// github.com over HTTPS.
	Remote string `yaml:"remote"`
	// Limits caps each run's container, its nested stack included, and each
	// bake, for SandboxContainer.
	Limits ContainerLimits `yaml:"limits"`
	// Bake keeps an image of the project ready to start runs from.
	Bake Bake `yaml:"bake"`
	// Sprites says which Fly Sprites runs happen on, for SandboxSprites.
	Sprites Sprites `yaml:"sprites"`
	// Containerfile builds Image, at a path in the repository, for
	// SandboxSprites: there is no host to build it on, so each repository's
	// sprite image builds it from the integration branch, FROM claudeflow's
	// own sandbox image. Empty means Image is that image.
	Containerfile string `yaml:"containerfile"`
}

// Bake keeps a baked image: Image with the integration branch checked out
// where a run works and the install hook already run, so that a run starts
// with its dependencies in place.
//
// A run still fetches, checks out its branch and runs the install hook. On a
// recent bake those find nothing to do; on a stale one they do the
// difference. Baking changes how long a run takes to start, never what it
// starts from.
//
// serve rebakes every Every, and sooner when the integration branch changes
// a path in Watch. A run uses the baked image only while it was baked from
// the current Image: a rebuilt sandbox image is used as it is until the next
// bake catches up with it.
type Bake struct {
	// Every is the longest a bake is kept. Zero turns baking off.
	Every time.Duration `yaml:"every"`
	// Watch lists git pathspecs whose change on the integration branch
	// triggers a rebake ahead of Every: the files an install reads. Empty
	// means the Compose file and the lockfiles of common package managers.
	Watch []string `yaml:"watch"`
}

// DefaultBakeWatch is what Bake.Watch means when it is empty, beside the
// Compose file.
var DefaultBakeWatch = []string{
	":(glob)**/package.json", ":(glob)**/pnpm-lock.yaml", ":(glob)**/package-lock.json",
	":(glob)**/yarn.lock", ":(glob)**/bun.lock", ":(glob)**/go.sum", ":(glob)**/Gemfile.lock",
	":(glob)**/poetry.lock", ":(glob)**/uv.lock", ":(glob)**/requirements*.txt", ":(glob)**/Cargo.lock",
	":(glob)**/.tool-versions", ":(glob)**/mise.toml",
}

// Baking reports whether runs are started from a baked image.
func (s Sandbox) Baking() bool { return s.Containerised() && s.Bake.Every > 0 }

// RemoteURL is what a sandboxed run clones and pushes for repo.
func (s Sandbox) RemoteURL(repo string) string {
	if s.Remote != "" {
		return s.Remote
	}
	return "https://github.com/" + repo + ".git"
}

// Data is a directory of data every run is given, read-only, made by a
// script the project owns. What the data is, how it is made and how a run
// should use it are the project's business: claudeflow only runs the script,
// publishes what it wrote, and hands each run the result. The project tells
// the agent about it in Agent.PromptNote.
//
// `claudeflow serve` runs Script on the host, in Paths.Root, often enough
// that the data a run is given is never older than MaxAge, and `claudeflow
// data prepare` runs it now. It is handed an empty directory in
// CLAUDEFLOW_DATA_OUT to fill. Only when it exits zero does what it wrote
// become the current generation: a failed or interrupted script leaves the
// previous one in place, and a run never sees a half-written directory.
//
// A generation is never changed once published. Each run is given the one
// that was current when it started, as CLAUDEFLOW_DATA — in the agent's
// environment, the hooks', and the Compose file's interpolation — and a
// container sandbox mounts it read-only at the same path. The old generation
// is removed once no recorded run refers to it.
//
// Before anything has been prepared, CLAUDEFLOW_DATA names an empty
// directory.
type Data struct {
	// Dir holds the generations. A leading ~ is the operator's home
	// directory; a relative path is relative to Paths.Root.
	Dir string `yaml:"dir"`
	// Script is the shell command that fills CLAUDEFLOW_DATA_OUT.
	Script string `yaml:"script"`
	// MaxAge is how old the data a run is given may be. serve starts the
	// script ahead of that deadline, by twice as long as its last run took,
	// so the new generation is published before the current one expires. A
	// run of the script is stopped once it has taken MaxAge, and a failure is
	// retried after a quarter of MaxAge or half an hour, whichever is sooner.
	MaxAge time.Duration `yaml:"maxAge"`
}

// Enabled reports whether runs are given prepared data.
func (d Data) Enabled() bool { return d.Script != "" || d.Dir != "" }

// Actions runs the repository's own GitHub Actions jobs on runners that
// claudeflow starts for them, one fresh runner per job.
//
// It is per repository, like everything else here: the runners are registered
// on this repository alone, through gh's own login, so they take this
// repository's jobs and no other's, and the machines they run on are this
// repository's own. A workflow says only `runs-on: self-hosted`; which machine
// that is, and what is already installed on it, is decided here and never in
// the workflow.
type Actions struct {
	// Runner is where jobs run: ActionsSprites, ActionsPodman, or empty for nowhere, in
	// which case claudeflow leaves the repository's jobs alone.
	Runner string `yaml:"runner"`
	// Labels are what each runner registers with. A queued job is taken only
	// when every label it asks for is among these.
	Labels []string `yaml:"labels"`
	// Max is how many runners may be live at once.
	Max int `yaml:"max"`
	// Parallelism, when set, reaches every job as CI_PARALLELISM, for the
	// project's own scripts to size their concurrency by. It belongs here
	// rather than in the workflow because the right number is a property of
	// the machine the job lands on.
	Parallelism int `yaml:"parallelism"`
	// Idle is how long a runner may wait for a job before it is retired:
	// another runner took the job it was started for.
	Idle time.Duration `yaml:"idle"`
	// Sprites says which Fly Sprites to run on.
	Sprites Sprites `yaml:"sprites"`
	// Limits caps each container a job runs in on this host, for
	// ActionsPodman.
	Limits ContainerLimits `yaml:"limits"`
	// Bake keeps a runner image with the project's dependencies in place.
	Bake ActionsBake `yaml:"bake"`
}

// Runners for Actions.
const (
	// ActionsSprites runs every job on a fresh Fly Sprite, forked from a
	// checkpoint of the repository's own runner base, or of its bake.
	ActionsSprites = "sprites"
	// ActionsPodman runs every job in a fresh container on this host, with an
	// engine of its own nested in it for the job's containers.
	ActionsPodman = "podman"
)

// ContainerLimits is the most a container on this host may use, whether it holds an
// agent's run or an Actions job, everything nested in it included. They have
// defaults, so that no configuration leaves the host unprotected by omission;
// 0 is no limit.
type ContainerLimits struct {
	// CPUs is the most CPUs' worth of time it gets, as a cgroup quota, however
	// idle the host is. Tools in it size themselves by this number.
	CPUs int `yaml:"cpus"`
	// CPUShares is its weight when the host's CPUs are all busy, as podman's
	// --cpu-shares: against 1024 for a container that sets none. It costs
	// nothing on an idle host, which is what lets CPUs be generous.
	CPUShares int `yaml:"cpuShares"`
	// RAM is in GB. Going over it kills something in the container, not the
	// host's other work.
	RAM int `yaml:"ramGB"`
}

// defaultLimits is what a container gets when its configuration says nothing.
var defaultLimits = ContainerLimits{CPUs: 8, CPUShares: 512, RAM: 8}

// Args is the limits as podman run and podman build take them.
func (l ContainerLimits) Args() []string {
	var args []string
	if l.CPUs > 0 {
		// A quota, not a CPU list: containers nested in this one lose a list,
		// but Node and Go size themselves by a quota they inherit.
		args = append(args, "--cpu-period=100000", "--cpu-quota="+strconv.Itoa(l.CPUs*100000))
	}
	if l.CPUShares > 0 {
		args = append(args, "--cpu-shares="+strconv.Itoa(l.CPUShares))
	}
	if l.RAM > 0 {
		// No swap on top: what goes over its share fails, rather than
		// slowing everything on the host.
		mem := strconv.Itoa(l.RAM) + "g"
		args = append(args, "--memory="+mem, "--memory-swap="+mem)
	}
	return args
}

func (l ContainerLimits) validate(key string) error {
	if l.CPUs < 0 || l.RAM < 0 {
		return fmt.Errorf("%w: %s.cpus and %s.ramGB must not be negative; 0 is no limit", ErrInvalid, key, key)
	}
	// The kernel takes no weight below 2, and none above 262144.
	if s := l.CPUShares; s != 0 && (s < 2 || s > 262144) {
		return fmt.Errorf("%w: %s.cpuShares must be from 2 to 262144; 0 leaves it at podman's own", ErrInvalid, key)
	}
	return nil
}

// Enabled reports whether claudeflow runs the repository's Actions jobs.
func (a Actions) Enabled() bool { return a.Runner != "" }

// Sprites names the Fly organization runners are made in, and their size.
type Sprites struct {
	// Org is the Fly organization. It must issue Sprites 2: Sprites 1 cannot
	// exec into a container running as another user, which Compose
	// healthchecks need.
	Org string `yaml:"org"`
	// CPUs and RAM (in GB) are each sprite's ceiling. CPU is billed on use,
	// and so is memory up to 16 GB. Above that, Fly bills the whole size asked
	// for, for as long as the sprite runs.
	CPUs int `yaml:"cpus"`
	RAM  int `yaml:"ramGB"`
	// Fly is the flyctl binary. Empty means fly on PATH, or ~/.fly/bin/fly.
	Fly string `yaml:"fly"`
}

// ActionsBake keeps a checkpoint of the runner base with the integration
// branch's dependencies installed, for jobs to fork from.
//
// Only the integration branch is ever baked, never a pull request's code:
// everything a bake leaves behind is shared by every later job.
type ActionsBake struct {
	// Script is the shell script, at a path in the repository, that installs
	// what jobs need. It runs as root in a fresh runner, in $SRC, the
	// integration branch where actions/checkout will put it, with
	// $RUNNER_WORKSPACE the runner's workspace for the repository. Empty
	// means no bake: jobs fork the base as it is.
	Script string `yaml:"script"`
	// Every is the longest a bake is kept.
	Every time.Duration `yaml:"every"`
	// Watch lists git pathspecs whose change on the integration branch
	// rebakes ahead of Every. The script itself is always watched.
	Watch []string `yaml:"watch"`
}

// Sandbox kinds.
const (
	SandboxLocal     = "local"
	SandboxContainer = "container"
	// SandboxSprites runs every run's container on a Fly Sprite of its own,
	// forked from the repository's sprite image and destroyed afterwards.
	SandboxSprites = "sprites"
)

// Containerised reports whether runs happen in containers.
func (s Sandbox) Containerised() bool { return s.Kind == SandboxContainer }

// Transcripts configures the read-only HTTP server that publishes run logs.
//
// A failed run used to be reported as a path — "Transcript:
// /home/sj/.../build-252.log" — which is only actionable to someone already
// logged in to the host that produced it. Serving the same file over a private
// network turns that into a link, and the transcript stays where it already is
// rather than being copied anywhere.
//
// It is off unless Port is set, because publishing a transcript is a decision:
// they carry whatever the agent printed, which is the project's code, its test
// output and sometimes production-derived data.
type Transcripts struct {
	// Host is the address to bind and the hostname links are built from.
	//
	// One field for both on purpose: a separate bind address and link host
	// drift, and the failure — a link to a host nothing is listening on — looks
	// like the server being down. Use a name that resolves to the same address
	// everywhere, which for a Tailscale host means the full MagicDNS name and
	// not the short hostname: /etc/hosts usually maps the short one to
	// 127.0.1.1, so binding to it would listen on loopback while the link sent
	// readers to the tailnet address.
	//
	// Required whenever Port is set. An empty host binds every interface, and
	// the difference between "reachable on one private network" and "reachable
	// on every network this machine is attached to" is too large to be the
	// consequence of omitting a line. Bind the interface you mean: a host that
	// should only answer over a tailnet binds its tailnet address, and the
	// allow list is then the second line rather than the only one.
	Host string `yaml:"host"`
	// Port is the TCP port. Zero disables serving entirely.
	Port int `yaml:"port"`
	// Allow lists the CIDR blocks permitted to read. A request from anywhere
	// else is refused without touching the disk.
	//
	// Required whenever Port is set. There is no default, and in particular no
	// permissive one: a default that served the transcript of every run to
	// whoever asked would be a poor thing to arrive at by leaving a field out.
	Allow []string `yaml:"allow"`
}

// Enabled reports whether transcripts should be served.
func (t Transcripts) Enabled() bool { return t.Port > 0 }

// Addr is the listen address.
func (t Transcripts) Addr() string {
	return net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
}

// URL returns where a transcript can be read, or "" when serving is off.
//
// Only the base name goes into the URL: the server resolves it against its own
// log directory, so the path on disk is never something a reader supplies.
func (t Transcripts) URL(logPath string) string {
	if !t.Enabled() || logPath == "" {
		return ""
	}
	return "http://" + net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) + "/" + url.PathEscape(filepath.Base(logPath))
}

// Prefixes parses Allow.
func (t Transcripts) Prefixes() ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(t.Allow))
	for _, raw := range t.Allow {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("transcripts.allow: %q is not a CIDR block: %w", raw, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// Default returns a configuration with every optional field populated. Only
// Repo, User and Paths.Root have no sensible default.
func Default() Config {
	return Config{
		Labels: Labels{
			Queued:   "claude",
			Working:  "claude:working",
			Landed:   "claude:landed",
			Question: "claude:question",
			Blocked:  "claude:blocked",
			Review:   "claude:review",
			Planning: "claude:planning",
		},
		// Integration is deliberately left empty: it is derived from Base after
		// decoding, so that a config setting only `base` gets an integration
		// branch that follows it. Pre-filling it here would make it non-empty,
		// the derive step would skip it, and overriding `base` alone would
		// silently leave work landing on "main".
		Branches: Branches{Base: "main", Prefix: "claude/"},
		Limits: Limits{
			MaxBuilds:        2,
			MaxPlanning:      2,
			BuildTimeout:     150 * time.Minute,
			PlanTimeout:      30 * time.Minute,
			RateLimitBackoff: time.Hour,
			FixAttempts:      3,
		},
		Slots:   Slots{Min: 1, Max: 4},
		Compose: Compose{ProjectPrefix: "cf", ReadyTimeout: 5 * time.Minute},
		Agent:   Agent{Command: "claude", Model: "opus"},
		Sandbox: Sandbox{Kind: SandboxLocal, Bin: "podman", Bake: Bake{Every: 24 * time.Hour}, Sprites: Sprites{CPUs: 8, RAM: 16}, Limits: defaultLimits},
		Data:    Data{MaxAge: 24 * time.Hour},
		Actions: Actions{
			Labels:  []string{"self-hosted", "Linux", "X64"},
			Max:     4,
			Idle:    5 * time.Minute,
			Sprites: Sprites{CPUs: 8, RAM: 16},
			Limits:  defaultLimits,
			Bake:    ActionsBake{Every: 7 * 24 * time.Hour},
		},
		Merge: MergeAuto,
	}
}

// Load reads and validates a configuration file, applying defaults for every
// field the file leaves out.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	return Parse(raw, filepath.Dir(path))
}

// Parse decodes a configuration from YAML. Relative paths resolve against
// baseDir, so a config file can sit inside the checkout it describes.
func Parse(raw []byte, baseDir string) (Config, error) {
	cfg := Default()
	// Unknown keys are an error, not something to skip past. A lenient parser
	// accepts `autoupdate:` for `autoUpdate:`, a key indented under the wrong
	// block, and a setting left behind by a version that no longer reads it —
	// and in every case the operator has written down an intention the tool
	// silently does not hold. That is only discovered from behaviour, usually
	// during a run.
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDerivedDefaults(baseDir)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) applyDerivedDefaults(baseDir string) {
	if c.Branches.Integration == "" {
		c.Branches.Integration = c.Branches.Base
	}
	if c.Paths.Root == "" {
		c.Paths.Root = baseDir
	}
	if !filepath.IsAbs(c.Paths.Root) && baseDir != "" {
		c.Paths.Root = filepath.Join(baseDir, c.Paths.Root)
	}
	// Absolute, always.
	//
	// A relative root propagates into every derived path, and a relative path
	// is meaningless to anything that does not share this process's working
	// directory. A Compose bind mount refuses one outright — "invalid container
	// path, must be an absolute path" — which surfaces as a run that cannot
	// start, several layers from the `paths.root: .` that caused it.
	if abs, err := filepath.Abs(c.Paths.Root); err == nil {
		c.Paths.Root = abs
	}
	if c.Paths.State == "" {
		c.Paths.State = filepath.Join(c.Paths.Root, ".claudeflow")
	}
	if c.Paths.Worktrees == "" {
		c.Paths.Worktrees = filepath.Join(c.Paths.State, "worktrees")
	}
	// Relative to the checkout, NOT to whatever directory the process happens
	// to be in. filepath.Abs resolves against the working directory, so
	// `state: .claudeflow` meant one thing to the daemon, whose working
	// directory is the checkout, and another to `claudeflow -c
	// ../other/claudeflow.yaml status`, which then read an empty state
	// directory — no runs, every issue free to dispatch again — and created a
	// stray .claudeflow where it stood.
	for _, p := range []*string{&c.Paths.State, &c.Paths.Worktrees} {
		if !filepath.IsAbs(*p) {
			*p = filepath.Join(c.Paths.Root, *p)
		}
	}
	if c.Data.Enabled() {
		switch {
		case strings.HasPrefix(c.Data.Dir, "~/"):
			if home, err := os.UserHomeDir(); err == nil {
				c.Data.Dir = filepath.Join(home, c.Data.Dir[2:])
			}
		}
		if c.Data.Dir != "" && !filepath.IsAbs(c.Data.Dir) {
			c.Data.Dir = filepath.Join(c.Paths.Root, c.Data.Dir)
		}
	}
}

// ErrInvalid is the sentinel every validation failure wraps.
var ErrInvalid = errors.New("invalid config")

// Validate reports the first thing wrong with the configuration.
func (c Config) Validate() error {
	if c.Repo == "" {
		return fmt.Errorf("%w: repo is required", ErrInvalid)
	}
	if owner, name, ok := strings.Cut(c.Repo, "/"); !ok || owner == "" || name == "" {
		return fmt.Errorf("%w: repo %q must be owner/name", ErrInvalid, c.Repo)
	}
	if !c.WorksIssues() && !c.Actions.Enabled() {
		return fmt.Errorf("%w: compose.file is required — every project must ship a Compose file describing its environment", ErrInvalid)
	}
	if c.User == "" && c.WorksIssues() {
		return fmt.Errorf("%w: user is required — without it the agent would treat its own comments as instructions", ErrInvalid)
	}
	for name, label := range map[string]string{
		"queued": c.Labels.Queued, "working": c.Labels.Working,
		"landed": c.Labels.Landed, "question": c.Labels.Question,
		"blocked": c.Labels.Blocked, "review": c.Labels.Review,
		"planning": c.Labels.Planning,
	} {
		if label == "" {
			return fmt.Errorf("%w: labels.%s must not be empty", ErrInvalid, name)
		}
	}
	if dup := firstDuplicate(c.Labels.All()); dup != "" {
		return fmt.Errorf("%w: label %q is used for more than one state", ErrInvalid, dup)
	}
	if c.Branches.Base == "" {
		return fmt.Errorf("%w: branches.base is required", ErrInvalid)
	}
	if c.Merge != MergeAuto && c.Merge != MergeHuman {
		return fmt.Errorf("%w: merge must be %q or %q, not %q", ErrInvalid, MergeAuto, MergeHuman, c.Merge)
	}
	if c.Slots.Min > c.Slots.Max {
		return fmt.Errorf("%w: slots.min (%d) exceeds slots.max (%d)", ErrInvalid, c.Slots.Min, c.Slots.Max)
	}
	if c.Slots.Min < 0 {
		return fmt.Errorf("%w: slots.min must not be negative", ErrInvalid)
	}
	if c.Limits.MaxBuilds < 0 || c.Limits.MaxPlanning < 0 {
		return fmt.Errorf("%w: limits must not be negative", ErrInvalid)
	}
	if n := c.Slots.Max - c.Slots.Min + 1; c.Limits.MaxBuilds > n {
		return fmt.Errorf("%w: limits.maxBuilds (%d) exceeds the %d available slots", ErrInvalid, c.Limits.MaxBuilds, n)
	}
	if c.Limits.BuildTimeout <= 0 || c.Limits.PlanTimeout <= 0 {
		return fmt.Errorf("%w: timeouts must be positive", ErrInvalid)
	}
	if c.Compose.ReadyTimeout <= 0 {
		return fmt.Errorf("%w: compose.readyTimeout must be positive", ErrInvalid)
	}
	if c.Paths.Root == "" {
		return fmt.Errorf("%w: paths.root is required", ErrInvalid)
	}
	if len(c.Sandbox.Mounts) > 0 {
		return fmt.Errorf("%w: sandbox.mounts has been removed: a run no longer shares caches with this host, it starts from a baked image with its dependencies installed (sandbox.bake); delete sandbox.mounts and put whatever it carried in the install hook", ErrInvalid)
	}
	switch c.Sandbox.Kind {
	case SandboxLocal:
	case SandboxContainer:
		if c.Sandbox.Image == "" {
			return fmt.Errorf("%w: sandbox.image is required for a container sandbox", ErrInvalid)
		}
		if c.Sandbox.Bin != "podman" {
			return fmt.Errorf("%w: sandbox.bin must be podman — a run's own stack needs podman nested inside rootless podman", ErrInvalid)
		}
		if err := c.Sandbox.Limits.validate("sandbox.limits"); err != nil {
			return err
		}
		if c.Sandbox.Bake.Every < 0 {
			return fmt.Errorf("%w: sandbox.bake.every must not be negative; 0 turns baking off", ErrInvalid)
		}

	case SandboxSprites:
		if c.Sandbox.Image == "" {
			return fmt.Errorf("%w: sandbox.image is required: the image every run's container starts from", ErrInvalid)
		}
		if c.Sandbox.Sprites.Org == "" {
			return fmt.Errorf("%w: sandbox.sprites.org is required: the Fly organization runs happen in", ErrInvalid)
		}
		if c.Sandbox.Sprites.CPUs <= 0 || c.Sandbox.Sprites.RAM <= 0 {
			return fmt.Errorf("%w: sandbox.sprites.cpus and sandbox.sprites.ramGB must be positive", ErrInvalid)
		}
		if f := c.Sandbox.Containerfile; f != "" && (filepath.IsAbs(f) || strings.HasPrefix(filepath.Clean(f), "..")) {
			return fmt.Errorf("%w: sandbox.containerfile must be a path inside the repository, not %q", ErrInvalid, f)
		}
	default:
		return fmt.Errorf("%w: sandbox.kind must be %q, %q or %q, not %q", ErrInvalid, SandboxLocal, SandboxContainer, SandboxSprites, c.Sandbox.Kind)
	}
	if c.Sandbox.Kind != SandboxContainer && c.Sandbox.Limits != defaultLimits {
		return fmt.Errorf("%w: sandbox.limits needs sandbox.kind %q, not %q", ErrInvalid, SandboxContainer, c.Sandbox.Kind)
	}
	if c.Data.Enabled() {
		if c.Data.Dir == "" || c.Data.Script == "" {
			return fmt.Errorf("%w: data needs both dir and script", ErrInvalid)
		}
		if c.Data.MaxAge <= 0 {
			return fmt.Errorf("%w: data.maxAge must be positive", ErrInvalid)
		}
	}
	if err := c.Actions.validate(); err != nil {
		return err
	}
	if c.Transcripts.Enabled() {
		if c.Transcripts.Host == "" {
			return fmt.Errorf("%w: transcripts.host is required — an empty host binds every interface, "+
				"which is not something to arrive at by leaving a field out", ErrInvalid)
		}
		if len(c.Transcripts.Allow) == 0 {
			return fmt.Errorf("%w: transcripts.allow must name at least one CIDR block — "+
				"transcripts carry whatever a run printed, so there is no default that serves them to everyone", ErrInvalid)
		}
		if _, err := c.Transcripts.Prefixes(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	} else if len(c.Transcripts.Allow) > 0 || c.Transcripts.Host != "" {
		// Configured but for nothing: the operator wrote down an intention the
		// tool does not hold, which is the failure strict parsing exists to
		// prevent and which an unset port would otherwise reintroduce.
		return fmt.Errorf("%w: transcripts.host and transcripts.allow have no effect without transcripts.port", ErrInvalid)
	}
	return nil
}

func (a Actions) validate() error {
	switch a.Runner {
	case "":
		return nil
	case ActionsSprites:
		if a.Sprites.Org == "" {
			return fmt.Errorf("%w: actions.sprites.org is required: the Fly organization runners are made in", ErrInvalid)
		}
		if a.Sprites.CPUs <= 0 || a.Sprites.RAM <= 0 {
			return fmt.Errorf("%w: actions.sprites.cpus and actions.sprites.ramGB must be positive", ErrInvalid)
		}
		if a.Limits != defaultLimits {
			return fmt.Errorf("%w: actions.limits has no effect with actions.runner %q; actions.sprites sizes a sprite", ErrInvalid, ActionsSprites)
		}
	case ActionsPodman:
		if err := a.Limits.validate("actions.limits"); err != nil {
			return err
		}
		if a.Sprites.Org != "" {
			return fmt.Errorf("%w: actions.sprites has no effect with actions.runner %q", ErrInvalid, ActionsPodman)
		}
		if a.Bake.Script != "" {
			return fmt.Errorf("%w: actions.bake has no effect with actions.runner %q, whose runners keep their caches between jobs", ErrInvalid, ActionsPodman)
		}
	default:
		return fmt.Errorf("%w: actions.runner must be %q or %q, or left out, not %q", ErrInvalid, ActionsSprites, ActionsPodman, a.Runner)
	}
	if a.Max <= 0 {
		return fmt.Errorf("%w: actions.max must be positive", ErrInvalid)
	}
	if a.Parallelism < 0 {
		return fmt.Errorf("%w: actions.parallelism must not be negative; 0 leaves CI_PARALLELISM unset", ErrInvalid)
	}
	if a.Idle <= 0 {
		return fmt.Errorf("%w: actions.idle must be positive", ErrInvalid)
	}
	selfHosted := false
	for _, l := range a.Labels {
		if strings.EqualFold(l, "self-hosted") {
			selfHosted = true
		}
	}
	if !selfHosted {
		return fmt.Errorf("%w: actions.labels must include self-hosted, which every self-hosted runner carries", ErrInvalid)
	}
	if s := a.Bake.Script; s != "" {
		if filepath.IsAbs(s) || strings.HasPrefix(filepath.Clean(s), "..") {
			return fmt.Errorf("%w: actions.bake.script must be a path inside the repository, not %q", ErrInvalid, s)
		}
		if a.Bake.Every <= 0 {
			return fmt.Errorf("%w: actions.bake.every must be positive", ErrInvalid)
		}
	} else if len(a.Bake.Watch) > 0 {
		return fmt.Errorf("%w: actions.bake.watch has no effect without actions.bake.script", ErrInvalid)
	}
	return nil
}

// Owner returns the repository owner.
func (c Config) Owner() string { owner, _, _ := strings.Cut(c.Repo, "/"); return owner }

// Name returns the repository name.
func (c Config) Name() string { _, name, _ := strings.Cut(c.Repo, "/"); return name }

// SlotCount returns how many slots the pool holds.
func (c Config) SlotCount() int { return c.Slots.Max - c.Slots.Min + 1 }

func firstDuplicate(values []string) string {
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if _, dup := seen[v]; dup {
			return v
		}
		seen[v] = struct{}{}
	}
	return ""
}
