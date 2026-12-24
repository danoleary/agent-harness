// Package fix is the host-side machinery that repairs a branch which already
// exists: re-running the Consumer's Gates over its worktree, the sandboxed CIFix
// session the CI watch hands a red check to, and the sandboxed conflict
// resolution that brings a branch back onto origin/main. Each ends in a
// ground-truth check the host makes for itself (ADR-0016) — a green Gate exit, a
// committed fix, a branch actually on its base — never the agent's report.
//
// Its callers share it, so none copies it (ADR-0019): the review stage, on the
// branch it has just reviewed; the PR loop, on an open PR that went red or
// conflicting after its review finished; and the security-alerts loop, which
// provisions and gates the branch it cuts for a package and fixes the red CI of
// the PR it opens (ADR-0040).
package fix

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/basegate"
	"github.com/danoleary/agent-harness/internal/ci"
	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/depcheck"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/hostlock"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ship"
	"github.com/danoleary/agent-harness/internal/ticket"
	"github.com/danoleary/agent-harness/internal/verify"
)

// gateOOM* bound the OOM-kill retry of the heavier host-side gate (install + check
// + build) separately (BEH-530). A full build's footprint is far larger than an
// install's, so the install's short fixed beat doesn't transfer: on BEH-501 three
// back-to-back retries 10s apart died progressively EARLIER (memory pressure
// compounding, not recovering). An exponential backoff (30s → 60s → 120s) over one
// more attempt gives the starved Docker VM real time to reclaim before each retry.
const (
	gateOOMMaxAttempts = 4
	gateOOMBackoffBase = 30 * time.Second
	gateOOMBackoffCap  = 120 * time.Second
)

// gateKilledWait is how long [Env.RegateKilled] waits before it re-runs a gate
// killed on its run and its re-run (#504): the OOM schedule's longest beat, since
// the 30s before the re-run was not enough.
const gateKilledWait = gateOOMBackoffCap

// Env is what every fix acts through: the run's Host, the Consumer's config, the
// run log, and the name the narration speaks in ("review", "pr-fix").
type Env struct {
	Host hostio.Host
	Cfg  config.Config
	Log  *runlog.Logger
	Who  string
	// SkipWhenOnly makes the gates honour each Gate's skip_when_only: a gate whose
	// list matches every path of the diff against origin/main is skipped, and CI is
	// left to check it before merge (#221, ADR-0049). Only the PR loop sets it; the
	// stages and the security-alerts loop run every gate.
	SkipWhenOnly bool
	// delay is how long the first gate run waits before it launches: a re-gate
	// after a kill gives the host time to reclaim memory first (#504).
	delay time.Duration
}

// Target is the branch a fix session works on: the slug the prompt names it by,
// and the ticket (or PR) whose intent the prompt carries. The worktree itself is
// the Host's, which is bound to the same ticket.
type Target struct {
	Slug   string
	Ticket ticket.Ticket
	// Branch, when set, is what the prompt calls the branch, in place of
	// `<branch_prefix>/<slug>`. The PR loop sets it: it works a branch it did not
	// name.
	Branch string
	// Checkpoint, when set, is the recovery checkpoint the worktree starts from: an
	// earlier attempt's saved, unverified work (#246), which the prompt names.
	Checkpoint *prompt.Checkpoint
	// PostCreateFailed is the exit post_create failed with when it provisioned the
	// worktree ([Provisioned.Failed]); 0 when it passed or there is none. The
	// prompt then says the dependencies are not installed (#507).
	PostCreateFailed int
}

func (e Env) promptContext(t Target) prompt.Context {
	return prompt.Context{
		Ticket: t.Ticket, Slug: t.Slug, BranchPrefix: e.Cfg.BranchPrefix, Branch: t.Branch,
		Tracker: e.Cfg.Tracker.Kind, WorktreePath: e.Host.Worktree().Path(),
		Body: e.Cfg.Prompts.Fix, Checkpoint: t.Checkpoint,
		PostCreateFailed: t.PostCreateFailed, PostCreate: e.Cfg.PostCreate,
	}
}

// --- provisioning ------------------------------------------------------------

// Provisioned is what provisioning a worktree found. OK is false when the run
// must stop before any session, and Err then says why when the caller should
// carry it. Failed is post_create's exit when it ran and failed, which only
// warns: the session is told and installs in-session.
type Provisioned struct {
	OK     bool
	Err    error
	Failed int
}

// Provision runs the Consumer's post_create in the fresh worktree, so the sessions
// and the gates open onto installed dependencies. A failed install only warns (a
// session can install in-session, and Failed tells its prompt so, #507), unless
// the shell could not run the command at all, which no session can fix (#46). A
// branch whose own sandbox image failed to build stops here too: its gates have
// no image to run in, so a session would work in the checkout's image for gates
// that could never start (#507). Both loops that work a worktree the ticket
// pipeline did not create share it.
func (e Env) Provision() Provisioned { return e.provisionIn(e.Host.Worktree().Path(), "prep") }

// provisionIn is [Env.Provision] over the worktree at path, under label.
func (e Env) provisionIn(path, label string) Provisioned {
	if e.Cfg.PostCreate == "" {
		return Provisioned{OK: true}
	}
	res := e.Host.Shell(hostio.ShellRun{Label: label, Command: e.Cfg.PostCreate, WorktreePath: path, Cap: e.Cfg.ReviewTimeout})
	if res.ImageFailed {
		e.Log.Event(fmt.Sprintf("%s ✗ branch sandbox image build failed: %s — no session launched, nothing pushed (#507)", e.Who, res.DockerReason))
		return Provisioned{Err: errors.New("branch sandbox image build failed: " + res.DockerReason)}
	}
	if missing, ok := verify.CommandUnrunnable(res.Outcome); ok {
		e.Log.Event(fmt.Sprintf("%s ✗ post_create could not run (%q, exit %d) — fix the sandbox image's PATH; nothing pushed", e.Who, missing, res.ExitCode))
		return Provisioned{}
	}
	if res.ExitCode != 0 {
		e.Log.Event(fmt.Sprintf("%s … warning: post_create exited %d — sessions will provision in-session if needed, and are told so (#507)", e.Who, res.ExitCode))
		return Provisioned{OK: true, Failed: res.ExitCode}
	}
	return Provisioned{OK: true}
}

// reinstallStep labels the post_create run over a resolution that changed a
// lockfile (#514).
const reinstallStep = "prep-resolution"

// Reinstall runs post_create again over a resolution whose conflicted paths hold
// a lockfile, or whose commits since before, the tip the worktree was provisioned
// at, changed one: a conflict resolution or a replay onto a moved origin/main
// (#514). The dependencies installed at before, or left half-updated by an
// offline install in the session, are not the ones the committed lockfile names,
// and a gate over them checks a tree that will not ship. The conflict-resolution session cannot reach
// the registry, so this run is also the one check a resolved lockfile gets: a
// frozen install refuses a lockfile its manifests do not match, and one that
// regenerates rewrites it. It returns why the branch must not be pushed, or ""
// when nothing changed a lockfile, there is no post_create, or the install left
// the committed tree as it was.
func (e Env) Reinstall(before string, conflicted []string) string {
	if e.Cfg.PostCreate == "" {
		return ""
	}
	wt := e.Host.Worktree()
	locks := depcheck.Lockfiles(conflicted)
	if before != "" {
		changed, err := wt.ChangedSince(before)
		if err != nil {
			e.Log.Event(fmt.Sprintf("%s ⚠ could not tell whether the resolution changed a lockfile (%v) — gating it on the dependencies installed before it unless git left a lockfile unmerged (#514)", e.Who, err))
		}
		for _, l := range depcheck.Lockfiles(changed) {
			if !slices.Contains(locks, l) {
				locks = append(locks, l)
			}
		}
	}
	if len(locks) == 0 {
		return ""
	}
	names := strings.Join(locks, ", ")
	e.Log.Event(fmt.Sprintf("%s · re-running post_create over the resolution, which changed %s, so the gates run on the dependencies it locks (#514)", e.Who, names))
	res := e.Host.Shell(hostio.ShellRun{Label: reinstallStep, Command: e.Cfg.PostCreate, WorktreePath: wt.Path(), Cap: e.Cfg.ReviewTimeout})
	if res.ExitCode != 0 {
		reason := fmt.Sprintf("post_create exited %d over the resolved %s: the lockfile does not install as committed", res.ExitCode, names)
		e.Log.Event(fmt.Sprintf("%s ✗ %s — nothing pushed; regenerate the lockfile with a registry and push it (#514)", e.Who, reason))
		return reason
	}
	if !wt.Clean() {
		reason := fmt.Sprintf("post_create rewrote the worktree over the resolved %s: what it installs is not the lockfile that was committed", names)
		e.Log.Event(fmt.Sprintf("%s ✗ %s — nothing pushed; regenerate the lockfile with a registry and push it (#514)", e.Who, reason))
		return reason
	}
	return ""
}

// --- gates -------------------------------------------------------------------

// GateResult is the outcome of re-running the config-declared named gate list
// host-side (BEH-634). Outcome is the failing gate's session outcome, or — when
// every gate is green — the last gate's. FailedGate names the first gate that
// exited non-zero (empty when all passed); it is what the log surfaces and what
// flows into the CI-fix diagnosis, matching how internal/ci names a failing check.
type GateResult struct {
	Outcome    session.Outcome
	FailedGate string
	// Log is the failing gate's step log, a filename under the ticket's log dir
	// (`gate-<name>-<run>.log`); empty when every gate passed. For a gate re-run
	// over an infra signature and red again, it is the first run's log (#450). The
	// review hands its tail to the session it re-launches over a red gate (#111).
	Log string
	// Logs is every gate run's step log by gate name, green ones included: the
	// red-base check reads whether the base run of a gate selected anything (#448).
	Logs map[string]string
	// Bootstrap is set when the failing gate never reached the project's tool:
	// Corepack could not download the package manager on its run and on its
	// re-run (#470). Its red says nothing about the tree, but nothing was checked,
	// so it is still red.
	Bootstrap bool
	// Infra is the environment cause the failing gate's re-run was red with too,
	// such as "a SIGKILL" (#472): both runs died of the environment, so the red
	// says nothing of the diff. Empty for a real red, and when every gate passed.
	Infra string
}

// Green reports whether every gate passed.
func (g GateResult) Green() bool { return g.Outcome.ExitCode == 0 }

// Environmental reports whether a red gate failed for its environment, not its
// tree, so its red says nothing about the tree: an OOM-kill or a failed launch
// through its retries, its cap, a package manager Corepack could not download
// on the run and its re-run (#470), or a gate that never ran (#507, #509).
func (g GateResult) Environmental() bool {
	return !g.Green() && (g.Outcome.Retryable() || g.Outcome.CapKilled || g.Bootstrap || g.NeverRan())
}

// NeverRan reports whether the failing gate's command never ran (#507, #509):
// docker could not start its container (exit 125), its branch image could not be
// built, or the shell could not find (127) or execute (126) the command. Its red
// is no verdict on the tree, and Infra says which.
func (g GateResult) NeverRan() bool { return !g.Green() && neverRan(g.Outcome) != "" }

// neverRan is why a gate that ended in out never ran its command, or "" when it
// did. Exit 125 is docker's own: the container never started, so it can never be
// the gate's verdict. 127 and 126 are the shell's: the command it was handed was
// not found, or found and not executable, which a gate config that names a
// command the tree no longer has does too.
func neverRan(out session.Outcome) string {
	switch {
	case out.ImageFailed:
		return "the branch sandbox image build failed, so its container never started"
	case out.ExitCode == sandbox.ExitCannotStart:
		why := out.DockerReason
		if why == "" {
			why = "see its stderr"
		}
		return "the gate could not start: docker could not start its container (" + why + ")"
	case out.ExitCode == 127:
		if missing, _ := verify.CommandUnrunnable(out); missing != "" {
			return fmt.Sprintf("gate command not found (%s)", missing)
		}
		return "gate command not found"
	case out.ExitCode == 126:
		if missing, _ := verify.CommandUnrunnable(out); missing != "" {
			return fmt.Sprintf("gate command could not be executed (%s)", missing)
		}
		return "gate command could not be executed"
	}
	return ""
}

// KilledTwice reports whether the failing gate was killed on its run and on its
// re-run, likely for memory (#472).
func (g GateResult) KilledTwice() bool { return isKill(g.Infra) }

// RunGates runs each configured named gate in order via runOne, stopping at the
// first non-zero exit. runOne launches one gate's throwaway container (with its
// own OOM retry) and returns its outcome; RunGates is the pure orchestration over
// it, so it is unit-testable with an injected runner. An empty gate list — a
// Consumer misconfiguration guarded upstream by config.validate — yields a green
// zero result. The first red gate's name is surfaced so it can flow into the log
// + CI-fix diagnosis; the gates after it are skipped (the push gate only needs the
// first red to withhold the push).
func RunGates(gates []config.Gate, runOne func(config.Gate) session.Outcome) GateResult {
	var last session.Outcome
	for _, g := range gates {
		last = runOne(g)
		if last.ExitCode != 0 {
			return GateResult{Outcome: last, FailedGate: g.Name}
		}
	}
	return GateResult{Outcome: last}
}

// GateRun is the container one Gate runs in. labelPrefix distinguishes a re-gate
// (after a review re-launch or a resolved conflict) from the first gate run.
func GateRun(cfg config.Config, worktreePath, labelPrefix string, g config.Gate) hostio.ShellRun {
	return hostio.ShellRun{Label: labelPrefix + "-" + g.Name, Command: g.Command, WorktreePath: worktreePath, Cap: cfg.ReviewTimeout, Isolate: g.CacheIsolate}
}

// Gates re-runs the config-declared named gate list host-side in throwaway
// containers — one per gate, in order, stopping at the first red (BEH-634) — and
// reports the first failing gate by name. Each gate runs under its own OOM-retry
// (BEH-530). labelPrefix keys the run so it can happen more than once per stage
// (a resolved conflict re-gates the rewritten tree — BEH-581).
//
// The gate's exit code is the ONLY thing that authorises a push — never the
// agent's report. A 137 OOM-kill is environmental, never the diff: the gate's own
// install (and even a typecheck) can be SIGKILLed under memory pressure, which
// would flip a genuinely green branch red and push nothing. A real gate failure
// returns a non-137 code and is final unless its log carries an infrastructure
// signature, which earns it one re-run (#167).
func (e Env) Gates(labelPrefix string) GateResult { return e.gates(labelPrefix, nil) }

// GatesOver is [Env.Gates] over a fix whose commits changed fixed: a red gate whose
// failures name only files outside fixed is re-run once too, since a fix cannot
// have broken a file it never touched (#167). A failure in a file the fix changed
// stays final. Pass a non-nil fixed, empty for a fix that changed nothing.
func (e Env) GatesOver(labelPrefix string, fixed []string) GateResult {
	if fixed == nil {
		fixed = []string{}
	}
	return e.gates(labelPrefix, fixed)
}

// RegateKilled re-runs host-side, once, the gate res says was killed on its run
// and its re-run (likely OOM), and the gates after it, waiting gateKilledWait
// first for the host to free memory (#504). The gates before it passed over the
// same tree, so they are not run again. A res whose red is not a double kill is
// returned as it is.
func (e Env) RegateKilled(labelPrefix string, res GateResult) GateResult {
	if res.Green() || !res.KilledTwice() {
		return res
	}
	gates := e.toRun(e.Host.Worktree(), false)
	i := slices.IndexFunc(gates, func(g config.Gate) bool { return g.Name == res.FailedGate })
	if i < 0 {
		return res
	}
	e.delay = gateKilledWait
	return e.gatesIn(e.Host.Worktree().Path(), gates[i:], labelPrefix, nil)
}

// gates is Gates, with the files the fix changed when there is a fix to compare
// against (nil when there is none).
func (e Env) gates(labelPrefix string, fixed []string) GateResult {
	res, _ := e.gatesThrough(labelPrefix, fixed, false)
	return res
}

// ResolutionGates is [Env.Gates] for the re-gate over a resolved conflict
// (#501): a gate killed on its run and its re-run still holds the push (#472,
// ADR-0084), but the gates after it run, as [Env.gatesPastKills] runs them, so a
// kill in the first gate does not leave the resolved tree's tests unrun. A red
// of a later gate is the result, the branch's red; with none, the result is the
// first gate killed twice, which the caller holds over as infra.
func (e Env) ResolutionGates(labelPrefix string) GateResult {
	res, killed := e.gatesThrough(labelPrefix, nil, true)
	if !res.Green() || len(killed) == 0 {
		return res
	}
	return killed[0]
}

// gatesThrough is gates; pastKills runs it as [Env.gatesPastKills] does, and
// returns the gates it passed over as inconclusive.
func (e Env) gatesThrough(labelPrefix string, fixed []string, pastKills bool) (GateResult, []GateResult) {
	// A docs-only diff (root markdown / docs/**) feeds none of the gates, so the heavy
	// host re-run validates nothing a prose edit could break — skip it and treat the
	// gate as green (BEH-687). Read fresh here, not once up front: an earlier
	// session may have committed a code edit, and DocsOnly over the current tree
	// (which `git diff origin/main` reads including uncommitted work) reflects that —
	// fail-safe to running the full gate on any doubt.
	wt := e.Host.Worktree()
	if wt.DocsOnly(e.Cfg.DocsOnlyExcludedRoots) {
		e.Log.Event(e.Who + " · host gate skipped — diff touches only docs/prose paths no gate depends on (BEH-687)")
		return GateResult{}, nil
	}
	gates := e.toRun(wt, true)
	if len(gates) == 0 {
		return GateResult{}, nil
	}
	if pastKills {
		return e.gatesPastKills(wt.Path(), gates, labelPrefix, fixed)
	}
	return e.gatesIn(wt.Path(), gates, labelPrefix, fixed), nil
}

// gatesPastKills is [Env.gatesIn], except that a gate killed on its run and on
// its re-run is inconclusive, not red (#499): the kill says the host is short of
// memory, not that the tree is wrong, so the gates after it still run, and only
// a red of theirs is the result. It returns the results of the gates killed twice.
func (e Env) gatesPastKills(worktreePath string, gates []config.Gate, labelPrefix string, fixed []string) (GateResult, []GateResult) {
	var killed []GateResult
	for {
		res := e.gatesIn(worktreePath, gates, labelPrefix, fixed)
		if res.Green() || !res.KilledTwice() {
			return res, killed
		}
		killed = append(killed, res)
		e.Log.Event(fmt.Sprintf("%s ⚠ gate %q is inconclusive: it was killed twice (likely OOM), so it neither passed nor failed the tree — running the gates after it (#499)", e.Who, res.FailedGate))
		i := slices.IndexFunc(gates, func(g config.Gate) bool { return g.Name == res.FailedGate })
		gates = gates[i+1:]
		if len(gates) == 0 {
			return GateResult{Logs: res.Logs}, killed
		}
	}
}

// toRun is the gates to run over wt: all of them, less, when the Env honours
// skip_when_only, each gate whose list matches every path wt's diff against
// origin/main touches (#221). A diff that cannot be read, or is empty, skips
// nothing. narrate logs each skip and why.
func (e Env) toRun(wt gitpkg.Worktree, narrate bool) []config.Gate {
	if !e.SkipWhenOnly {
		return e.Cfg.Gates
	}
	paths, err := wt.DiffPaths()
	if err != nil {
		return e.Cfg.Gates
	}
	var run []config.Gate
	for _, g := range e.Cfg.Gates {
		if !g.SkipsOver(paths) {
			run = append(run, g)
			continue
		}
		if narrate {
			e.Log.Event(fmt.Sprintf("%s · gate %q skipped — every path the fix changes against %s matches its skip_when_only (%s); CI checks it before merge (#221)", e.Who, g.Name, gitpkg.BaseRef, strings.Join(g.SkipWhenOnly, ", ")))
		}
	}
	return run
}

// gatesIn runs gates over the worktree at worktreePath: the ticket's own, or a
// trial merge of it (#259).
func (e Env) gatesIn(worktreePath string, gates []config.Gate, labelPrefix string, fixed []string) GateResult {
	// Only so many runs gate at once across the loop instances sharing the lock
	// dir (#89). The wait is for the gate step alone: a run implements and reviews
	// while another gates, and queues here.
	slots := hostlock.Slots{Dir: e.Cfg.GateSlotsDir(), Limit: e.Cfg.GateConcurrency}
	release, err := slots.Acquire(func() {
		e.Log.Event(fmt.Sprintf("%s · waiting for a gate slot — %d run(s) may gate at once (GATE_CONCURRENCY) and another run is gating", e.Who, e.Cfg.GateConcurrency))
	})
	if err != nil {
		// A lock dir the harness cannot write is a broken host, not a reason to gate
		// unbounded or to fail the branch: say so, and gate.
		e.Log.Event(fmt.Sprintf("%s · gate slot unavailable (%v) — gating without the concurrency limit", e.Who, err))
		release = func() {}
	}
	defer release()
	// RunGates stops at the first red, so the last gate run is the failing one.
	var lastLog string
	logs, infra := map[string]string{}, map[string]string{}
	delay := e.delay
	res := RunGates(gates, func(g config.Gate) session.Outcome {
		e.Log.Event(fmt.Sprintf("%s · gate %q: %s", e.Who, g.Name, g.Command))
		run := GateRun(e.Cfg, worktreePath, labelPrefix, g)
		run.Delay, delay = delay, 0
		run.Retry = hostio.Retry{
			MaxAttempts: gateOOMMaxAttempts,
			Backoff:     session.ExponentialBackoff(gateOOMBackoffBase, gateOOMBackoffCap),
			Notify: func(attempt int, waited time.Duration) {
				e.Log.Event(fmt.Sprintf(
					"%s ↻ host-side gate %q OOM-killed (exit 137) — retry %d/%d after %s (BEH-530)",
					e.Who, g.Name, attempt-1, gateOOMMaxAttempts-1, waited,
				))
			},
		}
		r := e.Host.Shell(run)
		run.Delay = 0
		// A gate that never ran is no red at all: re-running it starts nothing, and
		// it is named for what it is, never a test failure (#507, #509).
		if cause := neverRan(r.Outcome); cause != "" {
			e.Log.Event(fmt.Sprintf("%s ✗ gate %q never ran (exit %d): %s — infra, not a test failure; it says nothing of the tree (#507)", e.Who, g.Name, r.ExitCode, cause))
			infra[g.Name] = cause
			lastLog = r.Transcript
			logs[g.Name] = r.Transcript
			return r.Outcome
		}
		// Each red is narrated with its class (#312): infra, re-run once, or a test
		// failure, which is final. An infra red that is red again is final too, and
		// the re-run's log is classified as the first run's was, so a gate killed
		// twice reads as the environment's red, not the diff's (#472).
		again, first := "", r.Transcript
		why := rerunReason(r.Outcome, e.gateLog(r.Transcript), fixed)
		if why != "" {
			wait := ""
			if isKill(why) {
				// Memory pressure compounds when a killed run is retried at once
				// (BEH-530): give the host the OOM schedule's first beat to reclaim.
				run.Delay = gateOOMBackoffBase
				wait = fmt.Sprintf(" after %s for memory to free", run.Delay)
			}
			e.Log.Event(fmt.Sprintf("%s ↻ gate %q is red (exit %d) with %s: infra — re-running it once%s before it counts as red (#167)", e.Who, g.Name, r.ExitCode, why, wait))
			run.Label += "-rerun"
			r = e.Host.Shell(run)
			again = " again on its re-run"
		}
		// Only a re-run is classified again, and over the infra signatures alone: a
		// re-run red again in files the fix did not touch is a real red. A re-run
		// that could not download the package manager either never ran the
		// project's tool, so it is no test failure (#470).
		cause := ""
		if why != "" && r.ExitCode != 0 {
			cause = rerunReason(r.Outcome, e.gateLog(r.Transcript), nil)
		}
		infra[g.Name] = cause
		switch {
		case r.ExitCode == 0 || r.Retryable():
		case cause == bootstrapFailure:
			e.Log.Event(fmt.Sprintf("%s ✗ gate %q is red again on its re-run (exit %d): infra — Corepack could not download the package manager, so the project's tool never ran (#470)", e.Who, g.Name, r.ExitCode))
		case cause == "":
			e.Log.Event(fmt.Sprintf("%s ✗ gate %q is red%s (exit %d): test failure (#312)", e.Who, g.Name, again, r.ExitCode))
		case isKill(cause):
			e.Log.Event(fmt.Sprintf("%s ✗ gate %q is red%s (exit %d) with %s: infra: gate killed twice (likely OOM), not a test failure — the host is short of memory, not the diff wrong (#472)", e.Who, g.Name, again, r.ExitCode, cause))
		default:
			e.Log.Event(fmt.Sprintf("%s ✗ gate %q is red%s (exit %d) with %s: infra, not a test failure — the environment failed it twice (#472)", e.Who, g.Name, again, r.ExitCode, cause))
		}
		// A red re-run hands on the first run's log: the classifier read that one,
		// and it carries the root cause, which the re-run's secondary failures
		// (timeouts after a broken import) can bury (#450).
		lastLog = first
		logs[g.Name] = r.Transcript
		return r.Outcome
	})
	if !res.Green() {
		res.Log, res.Infra = lastLog, infra[res.FailedGate]
		res.Bootstrap = res.Infra == bootstrapFailure
	}
	res.Logs = logs
	return res
}

// --- CI ----------------------------------------------------------------------

// CI returns the CI watch's fix callback: it launches a sandboxed Claude session
// over the existing worktree, steered by the CIFix prompt with the fetched failing
// logs, then enforces ground truth — a non-zero session exit or a worktree left
// dirty (the agent didn't commit) is a failure, so the harness never pushes an
// unverified or self-reported-only fix. Each attempt gets a unique label, from
// which the Runner mints the container name and transcript.
func (e Env) CI(t Target) func(ci.FixInput) error {
	attempt := 0
	return func(in ci.FixInput) error {
		attempt++
		// Capture the tip before the session so we can tell afterwards whether the
		// agent actually committed a fix or correctly concluded there was nothing to
		// fix (BEH-561). A read failure leaves headBefore empty, which degrades to
		// "treat any HEAD as a real commit" — never a spurious empty commit.
		wt := e.Host.Worktree()
		headBefore, _ := wt.HeadSHA()
		e.Log.Event(fmt.Sprintf("CI red — launching auto-fix session %d (cap %d min active)", attempt, int(e.Cfg.ReviewTimeout.Minutes())))
		pctx := e.promptContext(t)
		pctx.CILogs, pctx.CILogAvailable, pctx.CIRedOnRerun = in.Logs, in.LogAvailable, in.RedOnRerun
		res := e.Host.Agent(hostio.AgentRun{
			Label:    fmt.Sprintf("cifix-%d", attempt),
			Role:     sandbox.RoleCIFix,
			Model:    e.Cfg.ReviewModel,
			Prompt:   prompt.For(prompt.CIFix, pctx),
			Warnings: prompt.BodyWarnings(pctx),
			Cap:      e.Cfg.ReviewTimeout,
			// A CI fix reproduces a gate; it drives no browser by hand (#248).
			NoMCP:   true,
			WorkDir: wt.Path(),
		})
		if err := sessionError(res.Outcome, attempt); err != nil {
			return err
		}
		// Ground truth, never the agent's say-so: the fix must be committed (clean
		// worktree) or the harness has nothing trustworthy to push.
		if !wt.Clean() {
			return fmt.Errorf("auto-fix session %d left uncommitted changes — not pushing", attempt)
		}
		// The agent may have correctly concluded the red is not a code defect (a
		// cancelled/superseded/flaky run) and committed nothing. Don't force a
		// speculative diff: add an empty commit so the re-push gives CI a fresh HEAD
		// to re-run against; a no-op if a real fix moved HEAD (BEH-561).
		if err := wt.EnsureCIRerunCommit(headBefore); err != nil {
			return fmt.Errorf("auto-fix session %d: re-trigger commit failed: %w", attempt, err)
		}
		return nil
	}
}

// GatedCI is the CI watch's fix callback both loops that watch an open PR hand
// [hostio.CIWatch]: a [Env.CI] session over the failing logs, whose committed fix
// must then pass every gate before the watch may push it — over the branch, and
// over the branch merged with origin/main, which is what CI checks (#259). It
// counts what it did, so its caller can tell a run that launched a session (whose
// transcripts a retrospective mines) or had a fix pushed from one that did
// neither.
type GatedCI struct {
	env   Env
	ciFix func(ci.FixInput) error
	// Attempts is how many CIFix sessions the watch launched.
	Attempts int
	// Accepted is how many fixes passed the gates; the watch pushes each one.
	Accepted int
	// refusal is why the last fix was refused before the push: the red merge
	// gate's output, which the next attempt works from in place of the CI log the
	// watch hands it. That log is the red the refused fix already answered.
	refusal string
	// merged is the branch tree and origin/main the last green merge gate passed
	// together, so a fix that changed nothing over an unmoved origin/main is not
	// gated merged again (#396).
	merged mergedPair
	// Inconclusive is each gate killed on its run and its re-run over a fix the
	// watch accepted, in the order they ran (#499, ADR-0084). The fix was pushed without
	// that gate's verdict, for the PR's own CI to judge; the loop says so on the
	// PR.
	Inconclusive []Inconclusive
	// Held is set when the last fix was held back by a gate the environment
	// failed on its run and its re-run, a download failure or the like (#500): its
	// red says nothing of the fix, which is still committed in the worktree. The
	// caller saves it for the next run to re-gate. Nil otherwise. A gate killed
	// twice is not one: it is Inconclusive, and the gates after it judge the fix
	// (#499).
	Held *InfraHold
}

// Inconclusive is one gate that was killed twice (likely OOM) over an accepted
// auto-fix, so it neither passed nor failed it (#499).
type Inconclusive struct {
	// Attempt is the auto-fix the gate ran over.
	Attempt int
	// Gate is the gate's name.
	Gate string
	// Merged is set when it was the gate over the fix merged with origin/main.
	Merged bool
}

// String is the gate as the run log and the PR comment name it.
func (i Inconclusive) String() string {
	if i.Merged {
		return fmt.Sprintf("gate %q over %s merged with %s", i.Gate, i.fix(), gitpkg.BaseRef)
	}
	return fmt.Sprintf("gate %q over %s", i.Gate, i.fix())
}

// fix names the auto-fix the gate ran over: a re-gated saved fix has no attempt
// of this run (#500).
func (i Inconclusive) fix() string {
	if i.Attempt == 0 {
		return "the saved auto-fix"
	}
	return fmt.Sprintf("auto-fix %d", i.Attempt)
}

// InfraHold is a committed fix a gate the environment failed held back (#500):
// Gate failed twice with Infra, the last time exiting Exit, or, when NeverRan,
// could not start for it (#507).
type InfraHold struct {
	Gate     string
	Infra    string
	Exit     int
	NeverRan bool
}

// holdOn records gate's infra red as the hold on the fix, and returns the error
// that ends the watch: another attempt would launch a session over a fix that is
// already made, for the same host to kill its gate again. what names the fix.
func (g *GatedCI) holdOn(gate GateResult, what, over string) error {
	g.Held = &InfraHold{Gate: gate.FailedGate, Infra: gate.Infra, Exit: gate.Outcome.ExitCode}
	return fmt.Errorf("gate %q is red twice with %s over %s%s (exit %d): infra, not a test failure — not pushing (#500)", gate.FailedGate, gate.Infra, what, over, gate.Outcome.ExitCode)
}

// mergedPair is one tree gated merged with one origin/main commit.
type mergedPair struct{ tree, main string }

// GatedCI returns the gated CI fix over t, for one CI watch.
func (e Env) GatedCI(t Target) *GatedCI { return &GatedCI{env: e, ciFix: e.CI(t)} }

// Fix runs one CIFix session and gates its commit. A gate red only in files the
// fix left alone is re-run once before it refuses the fix (#167); not knowing what
// the fix changed leaves the plain gates. A red gate refuses the fix, so the watch
// pushes nothing. A fix green on the branch is then gated merged with origin/main
// ([GatedCI.mergeGate]); a red there is refused with [ci.ErrFixRefused], and the
// next attempt gets its output as its logs.
//
// A session that changed nothing — it committed nothing, so only the empty
// re-trigger commit was added, or its commits cancel out — leaves the tree the
// branch was pushed with, so the branch is not gated again (#396). Only the merge
// gate can see something new, and only when origin/main has moved.
//
// Before any gate, the fix's merge with origin/main is tested with merge-tree
// ([GatedCI.conflictCheck], #508, ADR-0089): a conflict the fix causes refuses it
// at once, and one the PR head already had is no reason to drop it, so it is
// gated on the branch alone and returned wrapping [ci.ErrPushUnwatched]. A
// session that exited non-zero after committing over a clean tree has its
// commits gated all the same (#518).
func (g *GatedCI) Fix(in ci.FixInput) error {
	g.Attempts++
	if g.refusal != "" {
		in.Logs, in.LogAvailable, g.refusal = g.refusal, true, ""
	}
	wt := g.env.Host.Worktree()
	before, _ := wt.HeadSHA()
	if err := g.ciFix(in); err != nil && !g.committedBeforeExit(err, before) {
		return err
	}
	err := g.gate(before, fmt.Sprintf("gate-cifix%d", g.Attempts), fmt.Sprintf("auto-fix %d", g.Attempts))
	if err != nil && !errors.Is(err, ci.ErrPushUnwatched) {
		return err
	}
	g.Accepted++
	return err
}

// Regate gates a CI fix an earlier run at the branch head before committed and
// saved, now checked out, as [GatedCI.Fix] gates a session's fix, with no session
// (#500). A gate the environment fails twice again sets Held. An error wrapping
// [ci.ErrPushUnwatched] accepts the fix, as it does from Fix (#508).
func (g *GatedCI) Regate(before string) error {
	return g.gate(before, "gate-pending", "the saved auto-fix")
}

// gate gates the fix committed over before, what, on the branch and then merged
// with origin/main, under label. A red the environment caused, twice, sets Held.
// A fix green on a branch whose head already conflicted with origin/main is
// accepted with an error wrapping [ci.ErrPushUnwatched] (#508).
func (g *GatedCI) gate(before, label, what string) error {
	g.Held = nil
	wt := g.env.Host.Worktree()
	var gate GateResult
	var killed []GateResult
	fixed, err := wt.ChangedSince(before)
	if before == "" || err != nil {
		fixed = nil
	}
	// The merge-tree test takes a second and the gates can take most of an hour:
	// run it first (#508).
	unwatched, err := g.conflictCheck(before, what, fixed)
	if err != nil {
		return err
	}
	switch {
	case fixed == nil:
		gate, killed = g.env.gatesThrough(label, nil, true)
	case len(fixed) == 0:
		g.env.Log.Event(fmt.Sprintf("%s · no code change from %s — skipping the host re-gate of the branch (#396)", g.env.Who, what))
	default:
		gate, killed = g.env.gatesThrough(label, fixed, true)
	}
	if gate.NeverRan() {
		return g.neverRanError(gate, what, false)
	}
	if !gate.Green() {
		if gate.Infra != "" {
			return g.holdOn(gate, what, "")
		}
		return fmt.Errorf("gate %q is red over %s (exit %d) — not pushing", gate.FailedGate, what, gate.Outcome.ExitCode)
	}
	if unwatched != nil {
		g.accept(gateNames(killed), what, false)
		return unwatched
	}
	killedMerged, err := g.mergeGate(label, what, fixed)
	if err != nil {
		return err
	}
	g.accept(gateNames(killed), what, false)
	g.accept(killedMerged, what, true)
	return nil
}

// gateNames is the failing gate of each of rs.
func gateNames(rs []GateResult) []string {
	var names []string
	for _, r := range rs {
		names = append(names, r.FailedGate)
	}
	return names
}

// committedBeforeExit reports whether an auto-fix session that exited non-zero,
// on its cap or otherwise, left commits past before over a clean worktree (#518).
// Those are gated as a finished session's would be: the gates, not the exit
// code, are the verdict. A spending-cap abort ran no session, and one that
// committed nothing, or left work uncommitted, has nothing whole to gate.
func (g *GatedCI) committedBeforeExit(err error, before string) bool {
	var exit *sessionExitError
	if !errors.As(err, &exit) || before == "" {
		return false
	}
	wt := g.env.Host.Worktree()
	head, herr := wt.HeadSHA()
	if herr != nil || head == before || !wt.Clean() {
		return false
	}
	how := fmt.Sprintf("exited %d after committing", exit.outcome.ExitCode)
	if exit.outcome.CapKilled {
		how = fmt.Sprintf("hit its cap after committing (exit %d)", exit.outcome.ExitCode)
	}
	g.env.Log.Event(fmt.Sprintf("%s ↻ auto-fix session %d %s up to %s — gating its commits as a finished session's: the exit code is not the verdict (#518)", g.env.Who, exit.attempt, how, shortSHA(head)))
	return true
}

// conflictCheck is the merge-tree test of the fix's HEAD with origin/main, run
// before any gate (#508): a fix that cannot merge is refused at once, with no
// gate spent on it. When the PR head before the fix already conflicted, the fix
// did not cause it: unwatched, wrapping [ci.ErrPushUnwatched], says the fix is
// to be gated on the branch alone and pushed, and the conflict left to the next
// run's resolution, which re-gates the fix with it. Its merge cannot be built, so
// it is not merge-gated. A session that changed no code has nothing to push over
// such a conflict, and is refused. A test git cannot run leaves the verdict to
// the merge gate's trial merge. fixed is what the fix changed, nil when unknown.
func (g *GatedCI) conflictCheck(before, what string, fixed []string) (unwatched, err error) {
	e := g.env
	if ferr := e.Host.FetchMain(); ferr != nil {
		e.Log.Event(e.Who + " … warning: could not refresh origin/main before testing the fix's merge with it: " + ferr.Error())
	}
	wt := e.Host.Worktree()
	conflicts, cerr := wt.MergeConflicts("HEAD", gitpkg.BaseRef)
	if cerr != nil || len(conflicts) == 0 {
		return nil, nil
	}
	in := strings.Join(conflicts, ", ")
	var pre []string
	if before != "" {
		pre, _ = wt.MergeConflicts(before, gitpkg.BaseRef)
	}
	if len(pre) == 0 {
		e.Log.Event(fmt.Sprintf("%s ✗ %s conflicts with %s in %s%s — not pushing, and no gate run over it (#508)", e.Who, what, gitpkg.BaseRef, in, touched(conflicts, fixed, what)))
		return nil, fmt.Errorf("%s conflicts with %s in %s%s — not pushing", what, gitpkg.BaseRef, in, touched(conflicts, fixed, what))
	}
	base := fmt.Sprintf("the PR head %s already conflicts with %s in %s, before %s%s", shortSHA(before), gitpkg.BaseRef, strings.Join(pre, ", "), what, touched(pre, fixed, what))
	if fixed != nil && len(fixed) == 0 {
		e.Log.Event(fmt.Sprintf("%s ✗ %s, and the fix changed no code — nothing to push: CI runs on no commit of a conflicting PR; the next run resolves the conflict (#508)", e.Who, base))
		return nil, fmt.Errorf("%s, and %s changed no code — not pushing", base, what)
	}
	e.Log.Event(fmt.Sprintf("%s ⚠ %s — the fix is not the cause: gating it on the branch alone and pushing it on its own; GitHub runs no CI on a conflicting PR, and the next run resolves the conflict and re-gates the fix with it (#508)", e.Who, base))
	return fmt.Errorf("%s: %w", base, ci.ErrPushUnwatched), nil
}

// touched says which of conflicts the fix changed, for a conflict's narration
// (#508): the operator reads from it whether the fix or the PR head is the
// cause. Empty when what the fix changed is unknown.
func touched(conflicts, fixed []string, what string) string {
	if fixed == nil {
		return ""
	}
	var mine []string
	for _, c := range conflicts {
		if slices.Contains(fixed, c) {
			mine = append(mine, c)
		}
	}
	if len(mine) == 0 {
		return fmt.Sprintf(", none of them a file %s touched", what)
	}
	return fmt.Sprintf(" (files %s touched: %s)", what, strings.Join(mine, ", "))
}

// neverRanError refuses a fix whose gate never ran (#507): the push needs a gate
// verdict and there is none, but nothing failed either, so the fix is kept
// committed on the branch and the reason says the gate could not run, never that
// a test failed. It is a plain error, not [ci.ErrFixRefused]: another session
// would meet the same gate that cannot start. It sets Held, so a loop that saves a
// held fix keeps this one too and re-gates it next run (#500). what names the fix.
func (g *GatedCI) neverRanError(gate GateResult, what string, merged bool) error {
	g.Held = &InfraHold{Gate: gate.FailedGate, Infra: gate.Infra, Exit: gate.Outcome.ExitCode, NeverRan: true}
	wt := g.env.Host.Worktree()
	head, _ := wt.HeadSHA()
	over := ""
	if merged {
		over = " merged with " + gitpkg.BaseRef
	}
	reason := fmt.Sprintf("gate %q could not run over %s%s (exit %d): %s — infra, not a test failure; not pushing, and the fix stays committed on %s at %s", gate.FailedGate, what, over, gate.Outcome.ExitCode, gate.Infra, wt.Branch(), shortSHA(head))
	g.env.Log.Event(g.env.Who + " ⏸ " + reason + " (#507)")
	return errors.New(reason)
}

// accept records the gates killed twice over the fix being accepted as
// inconclusive, and says in the run log that it is pushed without them.
func (g *GatedCI) accept(killed []string, what string, merged bool) {
	for _, name := range killed {
		i := Inconclusive{Attempt: g.Attempts, Gate: name, Merged: merged}
		g.Inconclusive = append(g.Inconclusive, i)
		over := ""
		if merged {
			over = " over it merged with " + gitpkg.BaseRef
		}
		g.env.Log.Event(fmt.Sprintf("%s ⚠ pushing %s without the verdict of gate %q%s, which was killed twice (likely OOM) — the PR's own CI runs the same check (#499)", g.env.Who, what, name, over))
	}
}

// mergeGateTailLines bounds the red merge gate's log the next CIFix session gets.
const mergeGateTailLines = 200

// mergeGate runs the gates over the fix merged with origin/main, in a throwaway
// [gitpkg.TrialMerge], when origin/main is not already in the branch: the red
// check the fix answers ran on the PR's merge ref, so a fix green alone and red
// merged would only send CI red again, a CI round and a fix attempt later (#259).
// origin/main is fetched first, as CI's merge ref would be. A merge that
// conflicts, or that git cannot make, refuses the fix outright; a red gate over
// it refuses with [ci.ErrFixRefused] and keeps the gate's output for the next
// attempt. A docs-only branch is not gated here, as on the branch, and nor is a
// tree this watch already gated green merged with the same origin/main (#396).
// A gate killed twice is inconclusive here too, and is returned (#499).
func (g *GatedCI) mergeGate(label, what string, fixed []string) ([]string, error) {
	e := g.env
	if err := e.Host.FetchMain(); err != nil {
		e.Log.Event(e.Who + " … warning: could not refresh origin/main before gating the fix merged with it: " + err.Error())
	}
	// The merge carries origin/main's gate config, so it runs origin/main's gates
	// (#509).
	e = e.OnBase()
	wt := e.Host.Worktree()
	if wt.IsRebasedOnto(gitpkg.BaseRef) || wt.DocsOnly(e.Cfg.DocsOnlyExcludedRoots) {
		return nil, nil
	}
	// A tree or origin/main that cannot be read records nothing, so never matches.
	var pair mergedPair
	tree, terr := wt.HeadTree()
	base, berr := wt.MainSHA()
	if terr == nil && berr == nil {
		pair = mergedPair{tree, base}
	}
	if pair != (mergedPair{}) && pair == g.merged {
		e.Log.Event(fmt.Sprintf("%s · %s is the tree already gated green merged with %s %s — not gating it again (#396)", e.Who, what, gitpkg.BaseRef, shortSHA(base)))
		return nil, nil
	}
	// The gates the branch skipped are skipped merged too, without saying so again.
	gates := e.toRun(wt, false)
	if len(gates) == 0 {
		return nil, nil
	}
	m, err := wt.TrialMerge(gitpkg.BaseRef)
	if err != nil {
		return nil, fmt.Errorf("could not merge %s with %s to gate it as CI will (%v) — not pushing", what, gitpkg.BaseRef, err)
	}
	defer func() {
		if err := m.Remove(); err != nil {
			e.Log.Event(fmt.Sprintf("%s … warning: could not remove the trial merge at %s: %v", e.Who, m.Path(), err))
		}
	}()
	if len(m.Conflicts) > 0 {
		return nil, fmt.Errorf("%s conflicts with %s in %s%s — not pushing", what, gitpkg.BaseRef, strings.Join(m.Conflicts, ", "), touched(m.Conflicts, fixed, what))
	}
	e.Log.Event(fmt.Sprintf("%s · gating %s merged with %s, as CI checks it (#259)", e.Who, what, gitpkg.BaseRef))
	if !e.provisionIn(m.Path(), "prep-"+strings.TrimPrefix(label, "gate-")+"-merge").OK {
		return nil, fmt.Errorf("post_create could not run in the trial merge of %s — not pushing", what)
	}
	gate, killed := e.gatesPastKills(m.Path(), gates, label+"-merge", nil)
	if gate.Green() {
		g.merged = pair
		return gateNames(killed), nil
	}
	if gate.NeverRan() {
		return nil, g.neverRanError(gate, what, true)
	}
	if gate.Infra != "" {
		return nil, g.holdOn(gate, what, " merged with "+gitpkg.BaseRef)
	}
	e.Log.Event(fmt.Sprintf("%s ✗ gate %q is red over %s merged with %s, though green on the branch alone — not pushing; the next attempt works from its output (#259)", e.Who, gate.FailedGate, what, gitpkg.BaseRef))
	g.refusal = mergeRefusal(what, gate, tailLines(e.gateLog(gate.Log), mergeGateTailLines))
	return nil, fmt.Errorf("gate %q is red over %s merged with %s (exit %d), though green on the branch alone — not pushing: %w", gate.FailedGate, what, gitpkg.BaseRef, gate.Outcome.ExitCode, ci.ErrFixRefused)
}

// mergeRefusal is what the attempt after a refused fix is handed as its logs: why
// the harness withheld the fix, and the red merge gate's output.
func mergeRefusal(what string, gate GateResult, log string) string {
	if strings.TrimSpace(log) == "" {
		log = gate.Outcome.StderrTail
	}
	return fmt.Sprintf("The harness did NOT push %s. Its own gate %q passed on the branch alone but went red (exit %d) over the branch merged with origin/main — and CI checks the PR's merge with origin/main, so it would go red the same way. Make the branch pass once merged: `git diff HEAD...origin/main` shows what origin/main changed since the branch left it. Do NOT merge or rebase origin/main into the branch; the harness does that itself. The merge gate's output follows.\n\n%s", what, gate.FailedGate, gate.Outcome.ExitCode, log)
}

// tailLines is the last n lines of s.
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// sessionError maps a finished auto-fix session's outcome to the error the
// ci.Driver.Fix callback should return — nil if the session ran cleanly and the
// caller should proceed to the ground-truth (committed-fix) checks. A spending-cap
// abort (BEH-571) is its own retry-after-reset class, so it is surfaced as
// ci.ErrSpendingCapActive and takes precedence over the exit code (a cap abort
// also exits non-zero) — letting WatchAndFix defer rather than count the 1-second
// no-op as a fix-attempt failure.
func sessionError(outcome session.Outcome, attempt int) error {
	if outcome.SpendingCapAbort {
		return ci.ErrSpendingCapActive
	}
	if outcome.ExitCode != 0 {
		return &sessionExitError{attempt: attempt, outcome: outcome}
	}
	return nil
}

// sessionExitError is an auto-fix session that exited non-zero, its cap kill
// included. [GatedCI.Fix] still gates what it committed (#518).
type sessionExitError struct {
	attempt int
	outcome session.Outcome
}

func (e *sessionExitError) Error() string {
	return fmt.Sprintf("auto-fix session %d exited %d", e.attempt, e.outcome.ExitCode)
}

// --- cleanup -----------------------------------------------------------------

// Checkpoint saves what a session left uncommitted in the worktree as a local
// recovery checkpoint commit on its branch ([gitpkg.Worktree.Checkpoint]), and
// pushes nothing (#246). The worktree is then clean, so [Env.Cleanup] removes it,
// and a later checkout can start from the checkpoint. A clean worktree, or none,
// is a no-op. It fails when the commit does, leaving the worktree dirty.
//
// A merge, rebase or cherry-pick the session left stopped is aborted first, not
// saved: a half-resolved conflict is not worth resuming from (#428). What is left
// uncommitted after the abort is saved as usual. It fails when the abort does.
func (e Env) Checkpoint(identifier string) error {
	wt := e.Host.Worktree()
	if !wt.Exists() {
		return nil
	}
	aborted, err := wt.AbortUnfinished()
	if err != nil {
		return fmt.Errorf("abort the merge, rebase or cherry-pick the session left unfinished: %w", err)
	}
	if aborted != "" {
		e.Log.Event(fmt.Sprintf("%s ⊘ aborted the unfinished %s in %s — a half-resolved conflict is not saved as a recovery checkpoint (#428)", e.Who, aborted, wt.Path()))
	}
	if wt.Clean() {
		return nil
	}
	if err := wt.Checkpoint(identifier, e.Who); err != nil {
		return err
	}
	head, _ := wt.HeadSHA()
	e.Log.Event(fmt.Sprintf("%s ⚑ saved the uncommitted work in %s as the local recovery checkpoint %s on %s — not pushed; the next attempt at this head starts from it", e.Who, wt.Path(), shortSHA(head), wt.Branch()))
	return nil
}

// shortSHA abbreviates a SHA for the run log.
func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Cleanup removes the worktree once it is clean: the branch on origin is the
// record, and the next run checks it out or cuts it afresh. A worktree left dirty
// is kept for a look, and so is one git will not remove. Both loops that work a
// worktree the ticket pipeline did not create share it.
func (e Env) Cleanup() {
	wt := e.Host.Worktree()
	if !wt.Clean() {
		e.Log.Event(fmt.Sprintf("%s — worktree %s kept: it holds uncommitted changes", e.Who, wt.Path()))
		return
	}
	if err := wt.Remove(); err != nil {
		e.Log.Event(fmt.Sprintf("%s — worktree %s kept: %v", e.Who, wt.Path(), err))
		return
	}
	e.Log.Event(fmt.Sprintf("%s — removed the clean worktree %s", e.Who, wt.Path()))
}

// --- conflicts ---------------------------------------------------------------

// Strategy is how a conflict resolution brings a branch onto origin/main.
type Strategy int

const (
	// Rebase replays the branch onto origin/main, rewriting its history; the caller
	// pushes it force-with-lease. Only for a branch the harness owns.
	Rebase Strategy = iota
	// Merge merges origin/main into the branch, keeping its history; the caller
	// pushes it normally. For a branch a human opted in, where a force-push would
	// rewrite history someone else may have checked out (ADR-0019).
	Merge
)

func (s Strategy) String() string {
	if s == Merge {
		return "merge"
	}
	return "rebase"
}

// Conflict is one conflict to resolve: the branch, how to bring it onto its base,
// and the gate re-run that must be green over the resolved tree before the caller
// may push. Regate gates through the Env it is handed, whose gate list is the one
// origin/main declares now that the branch is on it (#509).
type Conflict struct {
	Target
	Strategy Strategy
	Regate   func(Env) GateResult
	// Conflicted names the paths the harness's replay left unmerged, which the
	// session is told; none means only GitHub reported the conflict (#403).
	Conflicted []string
	// Prior, when set, is a resolution of this conflict an earlier run committed
	// onto an older origin/main, whose replay onto origin/main as it stands
	// stopped (#479). The session is told to reuse its hunks.
	Prior *prompt.PriorResolution
	// Head, when set, is the PR's head before the merge or rebase: a red re-gate
	// whose failing Gate fails there too, alone, is the PR's own red, not the
	// resolution's (#523). The review stage's own branch passed its gates, so it
	// sets none.
	Head string
}

// ConflictResult is how a conflict resolution ended. OK authorises the push.
type ConflictResult struct {
	OK bool
	// SpendingCapAbort marks a session the spending cap killed before it resolved
	// anything: retry after reset, not a conflict a human must look at.
	SpendingCapAbort bool
	// Reason says why it failed: the ground-truth verdict over the worktree, or the
	// red re-gate.
	Reason string
	// Resolved marks a resolution the ground truth accepted; when OK is still false
	// it was the re-gate over the resolved tree that failed, and Gate says how.
	Resolved bool
	// Gate is the re-gate over the resolved tree; zero when nothing was re-gated.
	Gate GateResult
	// BaseRed, when set, marks a red re-gate whose failing Gate fails on
	// origin/main alone too (#250): the base is red, not the branch, so the caller
	// holds the work until main moves rather than count the failure against it.
	BaseRed *BaseRed
	// HeadRed, when set, marks a red re-gate whose failing Gate fails at the PR's
	// pre-merge head too (#523): the PR was red before the merge, and the
	// resolution adds no red of that Gate, so OK still authorises the push and the
	// PR's CI is left to judge the red it already had.
	HeadRed *HeadRed
	// Overlaps is what a replay's session reported the branch duplicates of what
	// origin/main added underneath it and left in place (#255). It never holds the
	// push: the caller carries it into the PR body.
	Overlaps []Overlap
}

// Overlap is one entry of the overlap report a replay's conflict-resolution
// session writes to /findings/[prompt.OverlapsFile] (#255): a mechanism origin/main
// gained in a file the branch touches, which the branch reimplements.
type Overlap struct {
	File             string `json:"file"`
	MainAdded        string `json:"main_added"`
	BranchDuplicates string `json:"branch_duplicates"`
}

// ReadOverlaps reads an overlap report. No file, a blank one or an empty list is
// no overlap; an entry with no file is dropped.
func ReadOverlaps(path string) ([]Overlap, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && strings.TrimSpace(string(raw)) == "") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Overlap
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, err
	}
	var out []Overlap
	for _, o := range all {
		if o.File = strings.TrimSpace(o.File); o.File != "" {
			out = append(out, o)
		}
	}
	return out, nil
}

// overlapDropbox is the dropbox a replay's resolution session reports overlaps in.
const overlapDropbox = "rebasefix"

// BaseRed is origin/main failing, with nothing of the branch on it, the Gate a
// resolved branch's re-gate failed (#250).
type BaseRed struct {
	// SHA is the base, and Verdict the red verdict the record holds for it
	// (ADR-0036), whose expiry ends the hold.
	SHA     string
	Verdict basegate.Verdict
	// Recorded marks a verdict this run gated and recorded, rather than read; the
	// run that records a red base files its finding. Gate is that run's red gate.
	Recorded bool
	Gate     GateResult
}

// HeadRed is the PR's head before the merge failing, alone, the Gate the
// resolved branch's re-gate failed (#523).
type HeadRed struct {
	// SHA is the pre-merge head, and Gate its red run of that Gate.
	SHA  string
	Gate GateResult
}

// headGateStep labels the container that gates the PR's pre-merge head alone
// after a red re-gate (#523).
const headGateStep = "headgate"

// baseGateStep labels the containers that gate origin/main alone after a red
// re-gate, and baseConfirmStep their re-run over a red base (#189). They are the
// labels the implementation stage gates an untouched base under.
const (
	baseGateStep    = "basegate"
	baseConfirmStep = "basegate-confirm"
)

// ResolveConflict launches a bounded sandboxed conflict-resolution session over the
// existing worktree (steered by the RebaseFix prompt to bring the branch onto
// origin/main by c.Strategy, resolve, and commit), then enforces ground truth — the
// verdict is never the agent's say-so but verify.RebaseResolution over the
// worktree's git state (session exit, clean tree, origin/main an ancestor of the
// tip). On a clean resolution it re-runs the gates over the rewritten tree and
// only reports OK when they are green and the worktree still clean. A failed
// session may have left the worktree mid-replay, so it is restored to a clean,
// on-branch state for the next resume.
//
// A session can also find nothing to resolve: the branch already sat on origin/main,
// so its replay applied cleanly and left the content exactly as it was (#164). That
// is logged as such, not as a resolved conflict, so the run log does not record a
// resolution that never happened. Nor is one whose session ended on its own
// background test run, which the CLI killed (#501): it is logged unverified, and
// the re-gate is all that checks it.
//
// What becomes of the worktree is the caller's to say: the review stage keeps it,
// the PR loop removes it once clean (#252).
func (e Env) ResolveConflict(c Conflict) ConflictResult {
	wt := e.Host.Worktree()
	onBase := wt.IsRebasedOnto(gitpkg.BaseRef)
	treeBefore, _ := wt.HeadTree()
	before, _ := wt.HeadSHA()
	e.Log.Event(fmt.Sprintf("launching conflict-resolution session (%s onto origin/main, cap %d min active)", c.Strategy, int(e.Cfg.ReviewTimeout.Minutes())))
	pctx := e.promptContext(c.Target)
	pctx.Merge = c.Strategy == Merge
	pctx.Conflicted = c.Conflicted
	pctx.PostCreate = e.Cfg.PostCreate
	pctx.PriorResolution = c.Prior
	for _, g := range e.Cfg.Gates {
		pctx.Gates = append(pctx.Gates, prompt.Gate{Name: g.Name, Command: g.Command})
	}
	dropbox := e.overlapDropbox(c.Strategy)
	res := e.Host.Agent(hostio.AgentRun{
		Label:       "rebasefix",
		Role:        sandbox.RoleRebaseFix,
		Model:       e.Cfg.ReviewModel,
		Prompt:      prompt.For(prompt.RebaseFix, pctx),
		Warnings:    prompt.BodyWarnings(pctx),
		FindingsDir: dropbox,
		Cap:         e.Cfg.ReviewTimeout,
		WorkDir:     wt.Path(),
	})
	e.Log.Event(fmt.Sprintf("conflict-resolution session exited (code %d)", res.ExitCode))

	verdict := verify.RebaseResolution(wt, res.Outcome)
	if !verdict.OK {
		wt.AbortRebase()
		if verdict.SpendingCapAbort {
			e.Log.Event(e.Who + " ↻ conflict resolution deferred — spending cap reached, retry after reset (BEH-494)")
			return ConflictResult{SpendingCapAbort: true, Reason: verdict.Reason}
		}
		e.Log.Event(e.Who + " ✗ " + verdict.Reason + " — nothing pushed")
		return ConflictResult{Reason: verdict.Reason}
	}
	if verdict.Unverified {
		e.Log.Event(e.Who + " ⚠ " + verdict.Reason)
	} else if treeAfter, _ := wt.HeadTree(); onBase && treeBefore != "" && treeAfter == treeBefore {
		e.Log.Event(e.Who + " ✓ replay was clean in the sandbox — no conflict to resolve; the branch's content is unchanged on origin/main — re-gating before push (#164)")
	} else {
		e.Log.Event(e.Who + " ✓ " + verdict.Reason)
	}

	return e.regate(c, before, e.readOverlaps(dropbox))
}

// regate re-runs c's gates over a resolved branch, whose tip was before when the
// worktree was last provisioned. The resolution rewrote the tree, so any earlier
// gate result is stale: push only on a green gate over a still-clean worktree. A
// resolution that changed a lockfile is installed again first ([Env.Reinstall]).
//
// The branch now stands on origin/main, whose gate list can differ from the one
// the run loaded at its start, so the re-gate, and any gate of the base, runs the
// list origin/main declares now (#509).
func (e Env) regate(c Conflict, before string, overlaps []Overlap) ConflictResult {
	e = e.OnBase()
	wt := e.Host.Worktree()
	if reason := e.Reinstall(before, c.Conflicted); reason != "" {
		return ConflictResult{Reason: reason, Overlaps: overlaps}
	}
	gate := c.Regate(e)
	if gate.Infra != "" {
		// Both runs died of the environment: the red is neither the branch's nor,
		// gated under the same pressure, the base's (#472). A gate that never ran
		// is neither too (#507, #509).
		reason := fmt.Sprintf("post-resolution gate %q is red twice with %s (exit %d): infra, not a test failure", gate.FailedGate, gate.Infra, gate.Outcome.ExitCode)
		switch {
		case gate.NeverRan():
			reason = fmt.Sprintf("post-resolution gate %q never ran (exit %d): %s — infra, not a test failure", gate.FailedGate, gate.Outcome.ExitCode, gate.Infra)
		case gate.KilledTwice():
			reason = fmt.Sprintf("post-resolution gate %q was killed twice (likely OOM) (exit %d): infra, not a test failure", gate.FailedGate, gate.Outcome.ExitCode)
		}
		e.Log.Event(e.Who + " ⏸ " + reason + " — nothing pushed; the resolution is sound as far as the gate got (#472)")
		return ConflictResult{Resolved: true, Reason: reason, Gate: gate, Overlaps: overlaps}
	}
	if !gate.Green() {
		if base := e.redBase(gate); base != nil {
			reason := fmt.Sprintf("post-resolution gate %q is red (exit %d), and origin/main %s fails it too with nothing of the branch on it", gate.FailedGate, gate.Outcome.ExitCode, shortSHA(base.SHA))
			e.Log.Event(e.Who + " ⏸ " + reason + " — base is red, not the branch; nothing pushed (#250)")
			return ConflictResult{Resolved: true, Reason: reason, Gate: gate, BaseRed: base, Overlaps: overlaps}
		}
		// A dirty tree holds the push whatever the head says: gate no head for it.
		if wt.Clean() {
			if head := e.RedHead(gate, c.Head); head != nil {
				e.Log.Event(fmt.Sprintf("%s ⚑ PR head red before merge, resolution not at fault: post-resolution gate %q is red (exit %d), and the PR's pre-merge head %s fails it too alone — pushing the resolution; the PR's CI judges the red it already had (#523)", e.Who, gate.FailedGate, gate.Outcome.ExitCode, shortSHA(head.SHA)))
				return ConflictResult{OK: true, Resolved: true, Gate: gate, HeadRed: head, Overlaps: overlaps}
			}
		}
	}
	if !gate.Green() || !wt.Clean() {
		reason := fmt.Sprintf("post-resolution gate re-run failed (exit %d)", gate.Outcome.ExitCode)
		e.Log.Event(e.Who + " ✗ " + reason + " — nothing pushed")
		return ConflictResult{Resolved: true, Reason: reason, Gate: gate, Overlaps: overlaps}
	}
	e.Log.Event(e.Who + " ✓ post-resolution gate re-run is green — clear to push")
	return ConflictResult{OK: true, Resolved: true, Gate: gate, Overlaps: overlaps}
}

// HostReplay is what [Env.ReplayOnBase] did. Replayed marks a branch the host
// replayed onto origin/main with no session, and Result is then the verdict over
// it. Otherwise nothing changed, and Conflicted names the paths git left unmerged
// (none when the replay failed for another reason), for the session that takes
// over.
type HostReplay struct {
	Replayed   bool
	Result     ConflictResult
	Conflicted []string
}

// ReplayOnBase tries the replay a conflict-resolution session would run, host-side
// and before one is launched (#403): the cherry-pick onto origin/main that
// Landing's pre-push rebase uses ([ship.ReplayDetail]). GitHub calls a PR
// conflicting where a local replay applies clean: its merge ignores the ADR
// index's merge=union, so two ADRs under one number read as a conflict. A clean
// replay has each ADR whose number origin/main now holds renumbered, as Landing
// does (#374), and is re-gated as a resolution is. Only a rebase is replayed: a
// merge strategy's branch keeps its history, and its session merges.
func (e Env) ReplayOnBase(c Conflict) HostReplay {
	if c.Strategy != Rebase {
		return HostReplay{}
	}
	wt := e.Host.Worktree()
	before, _ := wt.HeadSHA()
	replayed, conflicted := ship.ReplayDetail(e.Host, e.Log)
	if replayed != ship.ReplayClean {
		return HostReplay{Conflicted: conflicted}
	}
	e.Log.Event(fmt.Sprintf("%s ✓ replayed %s onto origin/main host-side with no unmerged paths — the conflict was GitHub's alone, so no conflict-resolution session (#403)", e.Who, wt.Branch()))
	e.renumberADRs()
	return HostReplay{Replayed: true, Result: e.regate(c, before, nil)}
}

// ReplaySaved replays a resolution of this conflict an earlier run saved, tip,
// onto origin/main as it stands, host-side and before any session (#479): the
// saved resolution was cut from an origin/main that has since moved, and its
// resolved commits already settle the conflict the branch has. A clean replay
// has a clashing ADR renumbered on a rebase, as [Env.ReplayOnBase] does, and is
// re-gated as a resolution is. Otherwise the branch is back where it started, and
// Conflicted names the paths the saved resolution's replay stopped on.
func (e Env) ReplaySaved(c Conflict, tip string) HostReplay {
	wt := e.Host.Worktree()
	before, _ := wt.HeadSHA()
	r := wt.ReplayResolution(tip, c.Strategy == Merge)
	if r.Result != gitpkg.RebaseClean {
		return HostReplay{Conflicted: r.Conflicted}
	}
	e.Log.Event(fmt.Sprintf("%s ✓ replayed the saved resolution %s onto origin/main host-side with no unmerged paths — re-gating it instead of launching a conflict-resolution session (#479)", e.Who, shortSHA(tip)))
	if c.Strategy == Rebase {
		e.renumberADRs()
	}
	return HostReplay{Replayed: true, Result: e.regate(c, before, nil)}
}

// renumberADRs renumbers each of the branch's ADRs whose number origin/main now
// holds, after a host-side replay onto it (#374), and narrates what it did.
func (e Env) renumberADRs() {
	wt := e.Host.Worktree()
	switch moved, err := wt.RenumberCollidingADRs(); {
	case err != nil:
		e.Log.Event(fmt.Sprintf("%s ⚠ could not renumber the branch's ADRs against origin/main (%v) — pushing it as replayed; check-adr may fail in CI on a duplicate number (#374)", e.Who, err))
	case len(moved) > 0:
		var names []string
		for _, m := range moved {
			names = append(names, "ADR-"+m.From+" → ADR-"+m.To)
		}
		e.Log.Event(fmt.Sprintf("%s ✓ renumbered %s: origin/main took the number while the branch was in flight (#374)", e.Who, strings.Join(names, ", ")))
	}
}

// overlapDropbox is the dropbox a replay's resolution session writes its overlap
// report in (#255), cleared of a report an earlier resolution of this ticket left,
// so none is carried twice. The merge variant reports none, so it gets none, and
// neither does a replay whose dropbox could not be made ready: the session then
// has nowhere to report, and the PR goes out without the section.
func (e Env) overlapDropbox(s Strategy) string {
	if s != Rebase || e.Log == nil {
		return ""
	}
	dir := e.Log.FindingsDir(overlapDropbox)
	err := os.MkdirAll(dir, 0o755)
	if err == nil {
		if rerr := os.Remove(filepath.Join(dir, prompt.OverlapsFile)); !errors.Is(rerr, os.ErrNotExist) {
			err = rerr
		}
	}
	if err != nil {
		e.Log.Event(fmt.Sprintf("%s ⚠ could not prepare the conflict resolution's overlap dropbox (%v) — any overlap with origin/main goes unreported (#255)", e.Who, err))
		return ""
	}
	return dir
}

// readOverlaps reads back the overlap report the session wrote in dropbox and
// narrates it. A report it cannot parse is narrated and carries none: the push
// does not wait on it either way.
func (e Env) readOverlaps(dropbox string) []Overlap {
	if dropbox == "" {
		return nil
	}
	overlaps, err := ReadOverlaps(filepath.Join(dropbox, prompt.OverlapsFile))
	if err != nil {
		e.Log.Event(fmt.Sprintf("%s ⚠ could not read the conflict resolution's overlap report (%v) — the PR goes out without it (#255)", e.Who, err))
		return nil
	}
	if len(overlaps) > 0 {
		files := make([]string, len(overlaps))
		for i, o := range overlaps {
			files[i] = o.File
		}
		e.Log.Event(fmt.Sprintf("%s ⚑ the conflict resolution reports the branch duplicates what origin/main added in %s — left in place, not re-reviewed (#255)", e.Who, strings.Join(files, ", ")))
	}
	return overlaps
}

// redBase reports whether origin/main itself fails the Gate the re-gate over a
// resolved branch failed (#250): a base two PRs left red fails the re-gate of
// every branch resolved onto it, through no fault of the branch. The verdict
// record answers for a SHA it already holds (ADR-0036). Otherwise origin/main is
// checked out alone in a [gitpkg.Worktree.TrialBase], provisioned and gated, and a
// red is confirmed by a re-run before it is recorded, as the implementation stage
// confirms one (#189). Nil means the branch keeps the blame: the base passes that
// Gate or fails another, the re-gate's red or the base's was environmental (which
// says nothing about either), or the base could not be read or gated.
func (e Env) redBase(regate GateResult) *BaseRed {
	if regate.FailedGate == "" || regate.Environmental() {
		return nil
	}
	wt := e.Host.Worktree()
	sha, err := wt.RefSHA(gitpkg.BaseRef)
	if err != nil {
		e.Log.Event(fmt.Sprintf("%s … warning: could not read %s to check whether the base fails gate %q too: %v", e.Who, gitpkg.BaseRef, regate.FailedGate, err))
		return nil
	}
	failed := e.gateNamed(regate.FailedGate)
	verdicts := basegate.For(e.Cfg)
	if v, ok := verdicts.Read(sha); ok {
		if v.Gate == regate.FailedGate {
			e.Log.Event(fmt.Sprintf("%s · base %s failed gate %q at %s already — not gating it again (#250)", e.Who, shortSHA(sha), v.Gate, v.At.Format(time.RFC3339)))
			return &BaseRed{SHA: sha, Verdict: v}
		}
		// A green verdict says nothing of a diff-scoped gate, which selected
		// nothing on the base it was recorded for (#448): compare that one anyway.
		if !v.Green() || !diffScoped(failed) {
			return nil
		}
	}
	gates, ok := e.baseGates(wt, failed)
	if !ok {
		return nil
	}

	e.Log.Event(fmt.Sprintf("%s · gating %s %s alone, to tell a red base from a red branch (#250)", e.Who, gitpkg.BaseRef, shortSHA(sha)))
	b, err := wt.TrialBase(sha)
	if err != nil {
		e.Log.Event(fmt.Sprintf("%s … warning: could not check out %s alone to gate it (%v) — the red re-gate stays the branch's", e.Who, gitpkg.BaseRef, err))
		return nil
	}
	defer func() {
		if err := b.Remove(); err != nil {
			e.Log.Event(fmt.Sprintf("%s … warning: could not remove the trial base at %s: %v", e.Who, b.Path(), err))
		}
	}()
	if !e.provisionIn(b.Path(), "prep-"+baseGateStep).OK {
		return nil
	}
	res := e.gatesIn(b.Path(), gates, baseGateStep, nil)
	if !res.Green() && !res.Environmental() {
		e.Log.Event(fmt.Sprintf("%s ↻ base gate %q is red (exit %d) — re-running the gates once before the base counts as red (#189)", e.Who, res.FailedGate, res.Outcome.ExitCode))
		res = e.gatesIn(b.Path(), gates, baseConfirmStep, nil)
	}
	if res.Environmental() {
		e.Log.Event(fmt.Sprintf("%s ⚠ base gate %q failed environmentally (exit %d) — that says nothing about the base; the red re-gate stays the branch's", e.Who, res.FailedGate, res.Outcome.ExitCode))
		return nil
	}
	v, err := verdicts.Write(sha, basegate.Verdict{Gate: res.FailedGate})
	if err != nil {
		e.Log.Event("⚠ could not record the base verdict (" + err.Error() + ") — the next run on this base gates it again")
	}
	if v.Gate != regate.FailedGate {
		if v.Green() && selectedNothing(e.gateLog(res.Logs[regate.FailedGate])) {
			e.Log.Event(fmt.Sprintf("%s ⚠ base check inconclusive: gate %q ran no tests on origin/main alone, so its green there is no proof the base passes it — the red re-gate stays the branch's (#448)", e.Who, regate.FailedGate))
		}
		return nil
	}
	return &BaseRed{SHA: sha, Verdict: v, Recorded: true, Gate: res}
}

// RedHead reports whether head, the PR's head before the merge or rebase,
// fails alone the Gate regate, a red re-gate over its resolution, failed (#523).
// The red-base check compares origin/main only, and a PR red on its own changes
// fails every re-gate of every resolution of its conflict. Only the failed Gate
// runs, over head checked out alone and provisioned, with the same scope as the
// re-gate: as configured, which a diff-scoped gate scopes by head's own diff
// against origin/main, or, for a gate with a base_command, that command over the
// paths the resolved branch's diff touches, the targets the re-gate selected.
// The comparison is by Gate, not by test. Nil means the red stays the
// resolution's: no head, head passes that Gate, its red there was
// environmental, or head could not be checked out or provisioned.
func (e Env) RedHead(regate GateResult, head string) *HeadRed {
	if head == "" || regate.FailedGate == "" || regate.Environmental() {
		return nil
	}
	failed := e.gateNamed(regate.FailedGate)
	if failed.Name == "" {
		return nil
	}
	wt := e.Host.Worktree()
	if diffScoped(failed) && failed.BaseCommand != "" {
		if paths, err := wt.DiffPaths(); err == nil && len(paths) > 0 {
			failed.Command = expandPaths(failed.BaseCommand, paths)
		}
	}
	e.Log.Event(fmt.Sprintf("%s · gating the PR's pre-merge head %s alone on gate %q, to tell a red resolution from a PR already red before the merge (#523)", e.Who, shortSHA(head), failed.Name))
	b, err := wt.TrialBase(head)
	if err != nil {
		e.Log.Event(fmt.Sprintf("%s … warning: could not check out the PR's pre-merge head %s alone to gate it (%v) — the red re-gate stays the resolution's", e.Who, shortSHA(head), err))
		return nil
	}
	defer func() {
		if err := b.Remove(); err != nil {
			e.Log.Event(fmt.Sprintf("%s … warning: could not remove the trial head at %s: %v", e.Who, b.Path(), err))
		}
	}()
	if !e.provisionIn(b.Path(), "prep-"+headGateStep).OK {
		return nil
	}
	res := e.gatesIn(b.Path(), []config.Gate{failed}, headGateStep, nil)
	switch {
	case res.Green():
		e.Log.Event(fmt.Sprintf("%s · the PR's pre-merge head %s passes gate %q — the red re-gate is the resolution's (#523)", e.Who, shortSHA(head), failed.Name))
		return nil
	case res.Environmental():
		e.Log.Event(fmt.Sprintf("%s ⚠ gate %q failed environmentally on the PR's pre-merge head %s (exit %d) — that says nothing about the head; the red re-gate stays the resolution's", e.Who, failed.Name, shortSHA(head), res.Outcome.ExitCode))
		return nil
	}
	return &HeadRed{SHA: head, Gate: res}
}

// OnBase is e with the gate list origin/main's config.toml declares now
// ([config.CommittedGates]), for gating a tree that stands on origin/main: a
// branch rebased or merged onto it, or the base alone (#509). The run loaded its
// gates once, at its start, and a main that has since removed a gate and its
// script would otherwise have the removed gate exit 127 against the push. A gate
// list that cannot be read leaves e as it was, and says so; with no checkout to
// read it from, it leaves e as it was.
func (e Env) OnBase() Env {
	if e.Cfg.ProjectPath == "" {
		return e
	}
	gates, err := config.CommittedGates(e.Cfg.ProjectPath)
	if err != nil {
		e.Log.Event(fmt.Sprintf("%s … warning: could not re-read the gate list from %s (%v) — gating with the list the run started with (#509)", e.Who, gitpkg.BaseRef, firstLine(err.Error())))
		return e
	}
	var changes []string
	for _, g := range e.Cfg.Gates {
		if !slices.ContainsFunc(gates, func(n config.Gate) bool { return n.Name == g.Name }) {
			changes = append(changes, fmt.Sprintf("no longer declares gate %q", g.Name))
		}
	}
	for _, n := range gates {
		i := slices.IndexFunc(e.Cfg.Gates, func(g config.Gate) bool { return g.Name == n.Name })
		switch {
		case i < 0:
			changes = append(changes, fmt.Sprintf("declares the new gate %q", n.Name))
		case e.Cfg.Gates[i].Command != n.Command:
			changes = append(changes, fmt.Sprintf("changed the command of gate %q", n.Name))
		}
	}
	if len(changes) > 0 {
		e.Log.Event(fmt.Sprintf("%s · %s's gate list changed since the run loaded it: it %s — gating with %s's list (#509)", e.Who, gitpkg.BaseRef, strings.Join(changes, ", "), gitpkg.BaseRef))
	}
	e.Cfg.Gates = gates
	return e
}

// firstLine is s up to its first newline.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// gateNamed is the configured Gate called name; zero when there is none.
func (e Env) gateNamed(name string) config.Gate {
	for _, g := range e.Cfg.Gates {
		if g.Name == name {
			return g
		}
	}
	return config.Gate{}
}

// diffScoped reports whether g selects what it runs from the diff against
// origin/main, as herd's `--changed origin/main` gates do. Over origin/main alone
// that diff is empty, so g as configured runs nothing there and passes (#448). A
// gate with a base_command says it is.
func diffScoped(g config.Gate) bool {
	return g.BaseCommand != "" || strings.Contains(g.Command, gitpkg.BaseRef)
}

// baseGates is the gate list the red-base check runs over origin/main alone to
// compare failed, the gate the branch's re-gate failed (#448). A gate that is not
// diff-scoped runs as configured. A diff-scoped one runs its base_command, with
// {paths} the paths the branch's diff against origin/main touches: the targets
// its own run selected from. When there is no base_command, or no paths to give
// it, the base cannot be compared on that gate; ok is false and the log says the
// check is inconclusive, rather than gate a base that would pass by selecting
// nothing.
func (e Env) baseGates(wt gitpkg.Worktree, failed config.Gate) ([]config.Gate, bool) {
	if !diffScoped(failed) {
		return e.Cfg.Gates, true
	}
	inconclusive := func(why string) ([]config.Gate, bool) {
		e.Log.Event(fmt.Sprintf("%s ⚠ base check inconclusive: 0 targets selected — gate %q is scoped by the diff against %s, which is empty on %s alone, and %s; the red re-gate stays the branch's (#448)", e.Who, failed.Name, gitpkg.BaseRef, gitpkg.BaseRef, why))
		return nil, false
	}
	if failed.BaseCommand == "" {
		return inconclusive("it sets no base_command to run the branch's targets there")
	}
	paths, err := wt.DiffPaths()
	if err != nil {
		return inconclusive("the branch's diff could not be read (" + err.Error() + ")")
	}
	if len(paths) == 0 {
		return inconclusive("the branch's diff is empty")
	}
	gates := make([]config.Gate, len(e.Cfg.Gates))
	for i, g := range e.Cfg.Gates {
		if g.Name == failed.Name {
			g.Command = expandPaths(g.BaseCommand, paths)
		}
		gates[i] = g
	}
	return gates, true
}

// expandPaths is a base_command with {paths} the given paths, shell-quoted.
func expandPaths(baseCommand string, paths []string) string {
	return strings.ReplaceAll(baseCommand, "{paths}", shellQuote(paths))
}

// shellQuote is paths as bash words, each single-quoted.
func shellQuote(paths []string) string {
	words := make([]string, len(paths))
	for i, p := range paths {
		words[i] = "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return strings.Join(words, " ")
}

// selectedNothingRE is a test runner's report that it ran nothing: herd's
// "0 stories ran" and "no test reaches the diff", unittest's "Ran 0 tests".
var selectedNothingRE = regexp.MustCompile(`(?i)(?:^|[^\d])0 (?:tests?|stor(?:y|ies)|specs?|suites?|test files?) (?:ran|run|were run|executed|selected)\b|\bran 0 (?:tests?|stor(?:y|ies)|specs?)\b|\bno (?:tests?|stor(?:y|ies)|specs?) (?:ran|reach(?:es)?|selected|to run)\b`)

// selectedNothing reports whether a gate's log says it ran zero tests: on the
// base, a green that is no proof of anything (#448).
func selectedNothing(log string) bool { return selectedNothingRE.MatchString(log) }
