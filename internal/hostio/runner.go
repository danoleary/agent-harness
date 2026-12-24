package hostio

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/config"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/session"
)

// Runner is the sandbox half of [Real]: it owns {cfg, log, runID, prefix} and is
// the single place a container is named. Because it mints the `--name` AND builds
// the argv that carries it AND the session.Options the watchdog kills through,
// the "Options.ContainerName must equal the --name in the argv" invariant — which
// used to be restated in four separate comments across the stages because nothing
// enforced it — is now structural: there is no way to pass one without the other.
//
// It also owns the per-attempt naming of transient-failure retries, which was
// open-coded at five call sites with three different suffix conventions.
type Runner struct {
	cfg    config.Config
	log    *runlog.Logger
	runID  string
	prefix string
	// pid disambiguates two runs started in the same (second-resolution) runID, so
	// their containers get distinct names and distinct `docker kill` targets.
	pid     string
	verbose bool
	// run and sleep are the injected effects, so the naming and retry logic above
	// is unit-testable without a Docker daemon or a real wait.
	run   func(dockerArgs []string, opts session.Options) session.Outcome
	sleep func(time.Duration)
	// ensureImage makes the checkout image, or a branch-scoped one, launchable
	// (sandbox.Preflight in production); branchImages remembers each branch
	// image's verdict for this run, so the prep and every gate share one build —
	// or one failed build (#61).
	ensureImage  func(sandbox.PreflightConfig) error
	branchImages map[string]error
	// skillDrift lists the checkout's `.claude/` paths that differ from
	// origin/main (git.Checkout.ClaudeDrift in production), for a session that
	// starts in the checkout (#245).
	skillDrift func() ([]string, error)
}

// NewRunner binds a Runner to one run of one ticket.
func NewRunner(cfg config.Config, log *runlog.Logger, runID string, verbose bool) *Runner {
	return &Runner{
		cfg:     cfg,
		log:     log,
		runID:   runID,
		prefix:  sandbox.ContainerPrefix(cfg.ProjectPath),
		pid:     strconv.Itoa(os.Getpid()),
		verbose: verbose,
		run:     session.Run,
		sleep:   time.Sleep,

		ensureImage:  sandbox.Preflight,
		branchImages: map[string]error{},
		skillDrift: func() ([]string, error) {
			return gitpkg.Open(cfg.ProjectPath, cfg.BranchPrefix).ClaudeDrift(gitpkg.BaseRef)
		},
	}
}

// Placeholders a preview stamps where a launch would stamp the run id and pid: a
// dry-run has no run yet, and a deterministic plan is both honest about that and
// trivially testable.
const (
	previewRunID = "<run-id>"
	previewPID   = "<pid>"
)

// NewPreview is the host a dry-run plan renders through when no run exists: the
// same Runner naming and argv building, stamped with placeholders instead of a
// run id and pid, for the ticket whose slug it is given. It is a [Planner], not a
// [Host], so nothing can launch through it.
func NewPreview(cfg config.Config, slug string) Planner {
	r := NewRunner(cfg, nil, previewRunID, false)
	r.pid = previewPID
	return &Real{Runner: r, cfg: cfg, slug: slug}
}

// RunID is the run this Runner stamps into every name it mints.
func (r *Runner) RunID() string { return r.runID }

// name is the container name for one labelled run: the Consumer-derived prefix
// (so one host running several projects never kills another's containers), the
// run id, the pid, and the role label.
func (r *Runner) name(label string) string {
	return fmt.Sprintf("%s%s-%s-%s", r.prefix, r.runID, r.pid, label)
}

// Agent launches one sandboxed claude session and returns its outcome together
// with the names it was given, narrating the run's Warnings first — and, for a
// session that starts in the host checkout, any skill drift there (#245). Each
// attempt keeps the prompt it launched with beside its transcript, which never
// records it, so a later ticket can replay the ticket text (#341).
func (r *Runner) Agent(a AgentRun) Result {
	a = r.settleWorkDir(a)
	for _, w := range a.Warnings {
		r.log.Event("⚠ " + a.Label + ": " + w)
	}
	return r.attempts(a.Label, a.Retry, func(label string) Result {
		name := r.name(label)
		transcript := runlog.TranscriptName(label, r.runID)
		r.log.Keep(runlog.PromptName(label, r.runID), a.Prompt)
		out := r.run(r.agentArgs(name, a), session.Options{
			ContainerName:  name,
			TranscriptFile: transcript,
			StderrFile:     runlog.StderrLogName(label, r.runID),
			Timeout:        a.Cap,
			IdleTimeout:    r.cfg.SessionIdleTimeout,
			Verbose:        r.verbose,
			Log:            r.log,
		})
		return Result{Outcome: out, Container: name, Transcript: transcript}
	})
}

// Shell launches one secret-free throwaway container running a command in a
// worktree. Its log is piped tool stdout, not a stream-json transcript, so it is
// stamped with a StepFooter — without it an OOM-kill's mid-line truncation is
// indistinguishable from a clean finish (BEH-537).
//
// A branch that changes the Consumer's sandbox Dockerfile runs in an image built
// from the worktree's Dockerfile (#61); if that image cannot be built, nothing
// launches and the Result says why.
func (r *Runner) Shell(s ShellRun) Result {
	if err := r.ensureWorktreeImage(s.WorktreePath); err != nil {
		reason := err.Error()
		return Result{Outcome: session.Outcome{ExitCode: sandbox.ExitCannotStart, DockerReason: reason, StderrTail: reason, ImageFailed: true}, Attempts: 1}
	}
	createIsolatedPaths(s)
	if s.Delay > 0 {
		r.sleep(s.Delay)
	}
	return r.attempts(s.Label, s.Retry, func(label string) Result {
		name := r.name(label)
		transcript := runlog.StepLogName(label, r.runID)
		out := r.run(r.shellArgs(name, s), session.Options{
			ContainerName:  name,
			TranscriptFile: transcript,
			Timeout:        s.Cap,
			IdleTimeout:    r.cfg.SessionIdleTimeout,
			Verbose:        r.verbose,
			Log:            r.log,
		})
		r.log.TeeLine(transcript, runlog.StepFooter(out.ExitCode))
		return Result{Outcome: out, Container: name, Transcript: transcript}
	})
}

// createIsolatedPaths makes each of the run's isolated paths in the worktree, as
// the operator, before docker mounts a tmpfs over it. docker would otherwise
// create a missing mountpoint through the checkout bind as root, and the sandbox
// session could not then write its own cache there (#314). A worktree that is
// gone is left gone, and a path that cannot be made is left to docker.
func createIsolatedPaths(s ShellRun) {
	if info, err := os.Stat(s.WorktreePath); err != nil || !info.IsDir() {
		return
	}
	for _, p := range s.Isolate {
		_ = os.MkdirAll(filepath.Join(s.WorktreePath, filepath.FromSlash(p)), 0o755)
	}
}

// settleWorkDir decides where a session starts at launch. A worktree that has
// gone from disk is dropped rather than handed to `docker run -w`, which would
// create it as an empty directory inside the mounted checkout. A session left in
// the checkout loads the checkout's `.claude/` tree, so a drift from origin/main
// is added to its Warnings: nothing else would show that its skills are not the
// ones main carries (#245). A drift that cannot be read is not reported.
func (r *Runner) settleWorkDir(a AgentRun) AgentRun {
	if a.WorkDir != "" {
		if info, err := os.Stat(a.WorkDir); err == nil && info.IsDir() {
			return a
		}
		a.Warnings = append(slices.Clone(a.Warnings), "worktree "+a.WorkDir+" is not on disk — starting the session in the host checkout instead")
		a.WorkDir = ""
	}
	if drift, err := r.skillDrift(); err == nil && len(drift) > 0 {
		a.Warnings = append(slices.Clone(a.Warnings), fmt.Sprintf(
			"the session starts in the host checkout, whose .claude/ differs from %s in %s — it loads those skills and settings, not main's; update the checkout (#245)",
			gitpkg.BaseRef, strings.Join(drift, ", ")))
	}
	return a
}

// AgentPreview is the argv Agent would launch, for `--dry-run`. It goes through
// the same builder, so a printed plan can never drift from the real command.
func (r *Runner) AgentPreview(a AgentRun) []string {
	return r.agentArgs(r.name(a.Label), a)
}

// ShellPreview is the argv Shell would launch, for `--dry-run`.
func (r *Runner) ShellPreview(s ShellRun) []string {
	return r.shellArgs(r.name(s.Label), s)
}

// Preflight verifies the harness can actually launch a sandbox for this Consumer
// before a stage commits to a run (claiming the ticket, mutating tracker state).
// A refusal is a setup error, so it ends by pointing at `agent-harness doctor`.
func (r *Runner) Preflight() error {
	return config.WithDoctorHint(r.ensureImage(r.narrated(sandbox.PreflightFor(r.cfg.Image, r.cfg.ProjectPath, r.cfg.Dockerfile), imageBuildStep)))
}

// The steps the two images a run may build save their docker output under, as
// step logs in the run's log dir (#507).
const (
	imageBuildStep       = "image-build"
	branchImageBuildStep = "branch-image-build"
)

// narrated points pc's build/pull narration at this run's log, so a
// multi-minute image build shows in run.jsonl with its reason and duration
// rather than only on stderr (#464), and saves a build's docker output as the
// step log step, so a failed build's cause is on disk and its tail in run.jsonl
// (#507).
func (r *Runner) narrated(pc sandbox.PreflightConfig, step string) sandbox.PreflightConfig {
	if r.log != nil {
		pc.Narrate = r.log.Event
		pc.BuildLog = filepath.Join(r.log.Dir, runlog.StepLogName(step, r.runID))
	}
	return pc
}

// ensureWorktreeImage builds (or reuses) the branch-scoped image a worktree's
// commands run in when its branch changes the sandbox Dockerfile. It goes through
// the same Preflight as the checkout image — disk, daemon, build on a miss,
// rebuild on a stale fingerprint — pointed at the worktree's Dockerfile and build
// context. A worktree on the checkout's Dockerfile needs nothing.
func (r *Runner) ensureWorktreeImage(worktreePath string) error {
	image, branch := sandbox.WorktreeImage(r.cfg.Image, r.cfg.ProjectPath, worktreePath, r.cfg.Dockerfile)
	if !branch {
		return nil
	}
	if err, done := r.branchImages[image]; done {
		return err
	}
	if r.log != nil {
		r.log.Event(fmt.Sprintf("branch modifies the sandbox Dockerfile (%s) — running its worktree commands in %s, built from the branch (#61)", r.cfg.Dockerfile, image))
	}
	err := r.ensureImage(r.narrated(sandbox.PreflightFor(image, worktreePath, r.cfg.Dockerfile), branchImageBuildStep))
	if err != nil {
		err = fmt.Errorf("branch modifies the sandbox Dockerfile (%s) and its image %s could not be prepared, so its prep and gates cannot run in the image they would ship: %w", r.cfg.Dockerfile, image, err)
	}
	r.branchImages[image] = err
	return err
}

func (r *Runner) agentArgs(name string, a AgentRun) []string {
	return sandbox.BuildDockerRunArgs(sandbox.Config{
		Image:          r.cfg.Image,
		ProjectPath:    r.cfg.ProjectPath,
		WorkDir:        a.WorkDir,
		FindingsDir:    a.FindingsDir,
		CacheVolume:    r.cfg.CacheVolume,
		CacheMountPath: r.cfg.CacheMountPath,
		Prompt:         a.Prompt,
		Model:          a.Model,
		ContainerName:  name,
		NoMCP:          a.NoMCP,
		ShmSize:        r.cfg.ShmSize,
		Role:           a.Role,
	})
}

func (r *Runner) shellArgs(name string, s ShellRun) []string {
	image, _ := sandbox.WorktreeImage(r.cfg.Image, r.cfg.ProjectPath, s.WorktreePath, r.cfg.Dockerfile)
	return sandbox.BuildWorktreeCommandArgs(sandbox.GateConfig{
		Image:          image,
		ProjectPath:    r.cfg.ProjectPath,
		WorktreePath:   s.WorktreePath,
		CacheVolume:    r.cfg.CacheVolume,
		CacheMountPath: r.cfg.CacheMountPath,
		ContainerName:  name,
		ShmSize:        r.cfg.ShmSize,
		IsolatePaths:   s.Isolate,
	}, s.Command)
}

// attempts runs launch under the retry schedule, suffixing the label per attempt
// so every retry gets a fresh container name (a wedged container's `--rm`
// teardown may have failed, leaving the old name taken) and its own transcript.
// It stops at the first non-transient outcome — a success, or a real failure the
// process itself returned — exactly as session.RetryTransient did at each of the
// call sites this replaces.
func (r *Runner) attempts(baseLabel string, retry Retry, launch func(label string) Result) Result {
	maxAttempts := retry.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	suffix := retry.Suffix
	if suffix == "" {
		suffix = "retry"
	}

	var res Result
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		label := baseLabel
		if attempt > 1 {
			label = fmt.Sprintf("%s-%s%d", baseLabel, suffix, attempt)
		}
		res = launch(label)
		res.Attempts = attempt
		if !res.Retryable() || attempt == maxAttempts {
			return res
		}
		var waited time.Duration
		if retry.Backoff != nil {
			waited = retry.Backoff(attempt)
		}
		r.sleep(waited)
		if retry.Notify != nil {
			retry.Notify(attempt+1, waited)
		}
	}
	return res
}
