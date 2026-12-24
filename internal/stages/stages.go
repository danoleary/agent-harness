// Package stages holds the body of each harness tool's run() as a callable
// function returning a typed Result, so both the thin cmd/<tool> wrappers and
// cmd/pipeline can invoke it. The three tools (implementation, review,
// retrospective) stay behaviourally identical to their pre-extraction form; the
// pipeline composes them, sharing one config load and one runlog (DESIGN.md
// "The pipeline").
//
// This package is policy, not plumbing. Every host-side effect a Stage has —
// Docker, git, gh, the tracker — goes through the hostio.Host it is handed, so
// the composition that assembles the pure decisions in internal/verify and acts
// on them is reachable from a test (hostio.NewFake, over a temp git repo) rather
// than only from a live Docker daemon. The steps every Stage shares — the
// stage-start record, the ticket fetch, the findings dropbox, the narration around
// a session — are one frame (frame.go, ADR-0026). The standalone cmd/ entrypoints
// and pipeline.ForTicket are the composition roots that build the real Host.
package stages

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/lease"
	"github.com/danoleary/agent-harness/internal/nowork"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/session"
)

// ticketRE matches a Linear or Jira Key (`BEH-362`) or a GitHub Issues Key (`#30`).
var ticketRE = regexp.MustCompile(`^([A-Z]+-\d+|#\d+)$`)

// isDiskFull reports whether err is the host-disk-full ENOSPC — surfaced when a
// findings-dir mkdir fails because the disk filled (BEH-540: the BEH-336
// retrospective hard-errored with `mkdir … findings/…: no space left on device`,
// forcing a manual re-run). The disk being full is not the stage's fault and the
// in-sandbox agent can't fix it, so the caller degrades to a clear, actionable
// warning instead of an opaque hard error. errors.Is sees through os.PathError's
// wrapping; other errno values (e.g. EACCES) are not disk-full.
func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC)
}

// diskFullWarning builds the actionable warning a stage logs when its findings-dir
// mkdir fails with ENOSPC (BEH-540). It names the stage, surfaces the underlying
// error, and appends sandbox.DiskReclaimHint — the SAME remediation the Preflight
// floor error uses — so the Docker-cache reclaims (the harness's usual disk hog,
// BEH-566) can never drift out of sync between the three disk-full sites.
func diskFullWarning(stage string, err error) string {
	return fmt.Sprintf("%s ⚠ disk full — cannot create findings dir (%s); %s and re-run", stage, err, sandbox.DiskReclaimHint)
}

// hasUpstreamTranscripts reports whether at least one implementation or review
// session transcript exists under a ticket's log dir — the retrospective's
// host-side precondition that an upstream /tdd or /review session actually ran
// (BEH-553). It is the presence half of the gate (the branch is the other half).
// The retrospective's own transcripts (retrospectiveSession) are deliberately not
// matched, so a re-run of a misscheduled retrospective never self-satisfies the
// gate. The glob prefix is the session name, so retry/launch-suffixed transcripts
// (implementation-retry2-<id>.jsonl) still match. Any glob error → false (a
// missing dir means no upstream session ran).
func hasUpstreamTranscripts(logDir string) bool {
	for _, session := range []string{implementationSession, reviewSession} {
		matches, err := filepath.Glob(filepath.Join(logDir, session+"-*.jsonl"))
		if err == nil && len(matches) > 0 {
			return true
		}
	}
	return false
}

// runLogs names the files a run left in its log dir — the session transcripts,
// run.jsonl and the step logs — for the retrospective to mine (#185). The run, not
// a fixed layout, decides what is there: a ticket leaves implementation/review
// streams, a PR loop rebasefix/cifix ones. The retrospective's own transcripts are
// left out, as hasUpstreamTranscripts leaves them out, and so are dirs (the
// findings dropboxes). An unreadable dir lists nothing.
func runLogs(logDir string) []string {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), retrospectiveSession+"-") {
			continue
		}
		names = append(names, e.Name())
	}
	return names
}

// Args is the parsed CLI surface shared by all three tools and the pipeline:
// a ticket identifier plus the universal flags. Force overrides the
// already-merged-on-main dispatch guard (BEH-528) and is only consulted by the
// implementation stage. Next and Lease serve `pipeline --next` (BEH-565): Next
// requests auto-selection (no identifier on the command line), and Lease carries
// the claim selection already made, so the implementation stage skips its own
// claim and releases on a preflight failure (ADR-0003).
type Args struct {
	Identifier string
	DryRun     bool
	Verbose    bool
	Force      bool
	// Next requests `pipeline --next` auto-select: resolve the top-of-queue
	// eligible ticket instead of taking an explicit identifier. Pipeline-only.
	Next bool
	// Lease is the run's claim on the ticket (#25). Selection hands over a held
	// lease (ADR-0003); nil on the hand-passed path, where the implementation stage
	// claims after the Docker preflight (BEH-316).
	Lease *lease.Lease
	// Selected is the ticket as the selection that dispatched this run read it
	// (nowork.Of); empty on the hand-passed path. A run that finds nothing to hand
	// off records it with the origin/main SHA it worked against, so selection
	// passes over the ticket until main or the ticket moves (#330).
	Selected nowork.Fingerprint
	// GreenBase is the base SHA this run's implementation stage found green
	// (Result.GreenBase), handed to its retrospective (#311); empty on the
	// hand-passed path and whenever the base was red or not gated.
	GreenBase string
}

// ParseArgs parses argv (excluding the program name) into Args. tool names the
// caller for the usage error only — the flag/identifier grammar is identical for
// every tool, which is why it lives here rather than being copied per cmd.
// allowNext gates the pipeline-only `--next` auto-select flag: the three
// standalone tools pass false (they never select a ticket), so for them `--next`
// is an unknown token that falls through to the missing-identifier usage error.
// ErrHelp is returned by ParseArgs when the operator asked for usage rather than
// a run. The cmd wrapper prints Usage to stdout and exits 0: help is a successful
// outcome, and an operator who just unpacked a release archive must be able to
// reach it before holding any credential.
var ErrHelp = errors.New("help requested")

// ErrVersion is returned by ParseArgs when the operator asked which binary this
// is. Like ErrHelp it is a successful outcome, answered before any credential is
// read: a Consumer's `min_harness_version` pin is unactionable if you cannot find
// out what you are running.
var ErrVersion = errors.New("version requested")

// Usage is the one-line grammar for tool. allowNext gates the pipeline-only
// `--next`, so a tool that rejects the flag never advertises it.
func Usage(tool string, allowNext bool) string {
	if allowNext {
		return fmt.Sprintf("usage: %s (<TICKET-ID> | --next) [--dry-run] [--verbose] [--force] [--help]", tool)
	}
	return fmt.Sprintf("usage: %s <TICKET-ID> [--dry-run] [--verbose] [--force] [--help]", tool)
}

func ParseArgs(tool string, argv []string, allowNext bool) (Args, error) {
	// Help outranks the rest of the line: `pipeline BEH-1 --help` explains itself
	// rather than starting a run over BEH-1. Help also outranks --version, so
	// asking for both gets the more informative answer.
	for _, arg := range argv {
		if arg == "--help" || arg == "-h" {
			return Args{}, ErrHelp
		}
	}
	for _, arg := range argv {
		if arg == "--version" {
			return Args{}, ErrVersion
		}
	}

	var a Args
	for _, arg := range argv {
		switch {
		case arg == "--dry-run":
			a.DryRun = true
		case arg == "--verbose":
			a.Verbose = true
		case arg == "--force":
			a.Force = true
		case arg == "--next" && allowNext:
			a.Next = true
		case !strings.HasPrefix(arg, "-") && a.Identifier == "":
			a.Identifier = strings.ToUpper(arg)
		}
	}
	// --next auto-selects, so it carries no identifier — and pairing it with an
	// explicit one is a conflict (name a ticket OR ask for the next, never both).
	if a.Next {
		if a.Identifier != "" {
			return a, fmt.Errorf("%s: --next selects the next ticket — do not also pass an explicit ticket id (%q)", tool, a.Identifier)
		}
		return a, nil
	}
	if !ticketRE.MatchString(a.Identifier) {
		return a, fmt.Errorf("%s  (got: %q)", Usage(tool, allowNext), a.Identifier)
	}
	return a, nil
}

// Disposition is the terminal verdict of a stage, and — folded by the pipeline —
// of a whole ticket run: the single signal the loop branches on and the circuit
// breaker counts. The values are exhaustive and mutually exclusive, which is the
// point: the first five replaced four independent booleans that spelled 16 states
// of which only those 5 were legal, with ~40 lines of prose forbidding the rest.
// The compiler now forbids them.
//
// NoPR is the zero value deliberately: every bare `Result{}` / `Result{Err: err}`
// return is a run that shipped nothing, so a stage that never thinks about its
// disposition gets the right one.
type Disposition int

const (
	// NoPR — the run produced no pushed PR and no control signal: a crash, an OOM,
	// a red gate, an empty-diff verification failure, a hard setup error. The loop
	// releases the ticket back to Todo and the breaker counts it as a failure to
	// ship. On a stage that never ships (implementation, retrospective) it is also
	// the ordinary success disposition — "nothing to say about shipping", with the
	// stage's own verdict carried by OK.
	NoPR Disposition = iota
	// Shipped — the review stage pushed the branch and opened a PR. It is the
	// breaker's success signal and is deliberately decoupled from OK: on the PR and
	// security-alerts loops a PR can exist on a not-OK run (CI red after the auto-fix
	// budget), which the breaker must NOT count as a failure (DESIGN.md §Circuit
	// breaker). The ticket loop's review stage watches no CI (ADR-0063), so its
	// Shipped run is always OK.
	Shipped
	// CapAborted — an external Anthropic spending cap killed the session before it
	// could finish (BEH-494). A retry-after-reset control signal, not a ticket
	// verdict: the loop releases the ticket, backs off until CapResetAt and
	// re-polls, and the breaker stays blind to it.
	CapAborted
	// PreflightAborted — the Docker sandbox preflight refused before any work began
	// (a full host disk, an unreachable daemon, an image that would not build). The
	// implementation stage and the PR Pipeline produce it, and Err carries the
	// preflight's error. Like a cap abort it is environmental: it spends none of a
	// PR's attempts (#232), the loop reclaims disk and backs off, and the breaker
	// stays blind to it so a poison top-of-queue ticket can't rack up identical 2s
	// failures and trip it.
	PreflightAborted
	// RecommendClose — the branch makes zero net change against origin/main, so the
	// review stage declined to open an empty-commit PR and recommends the ticket be
	// closed as a duplicate/superseded (BEH-603/680). Only the review stage
	// produces it. A correct terminal no-op: the loop closes the ticket rather than
	// releasing it (releasing would re-run it to the same conclusion forever) and
	// the breaker treats it as neutral.
	RecommendClose
	// Interrupted — a stop signal killed a Stage's session from outside (exit
	// 128+N: an operator's Ctrl-C, a `docker stop`, a host going down) before it
	// finished (#99). The run was cut short, not broken, so nothing it left is a
	// verdict: the Stage skips its ground-truth check, the pipeline runs no further
	// Stage (not even the retrospective), and the loop leaves the claim in place for
	// a later run — the stale-claim reaper returns it — and the breaker stays blind.
	Interrupted
	// BaseRed — the base the worktree was cut from already fails a Gate, so the
	// implementation stage held the ticket before launching a session (#125). Only
	// the implementation stage produces it. A session would only meet the red Gate
	// mid-run and repair it in its own branch, as every sibling cut from that base
	// would, each PR then conflicting with the next. Like a preflight abort it is
	// not the ticket's fault: the stage has already released the claim, the loop
	// backs off and re-polls until main moves, and the breaker stays blind to it.
	BaseRed
	// NeedsHuman — the committed-fix recovery found the run's branch committed and
	// unpushed but refused to land it, because the review stage had refused that very
	// tip: a blocked verdict or a red Gate (#230). Only the recovery produces it, and
	// Refusal says why. Releasing it would re-run it to the same refusal, so the loop
	// keeps the claim, labels the ticket blocked and leaves the reason on it. The
	// breaker counts it as a failure to ship, as the no-PR run it is.
	NeedsHuman
	// CheckoutBlocked — git refused the checkout because of local state on the
	// host (a worktree a previous run left dirty or locked, the branch held by
	// another worktree), before any session launched (#247). Only the PR loop's
	// checkout produces it. Like a preflight abort it is environmental, not the
	// item's fault: it spends none of the PR's attempts, the Source hands the PR to
	// a human so it is not selected into the same refusal again, the loop backs off
	// one poll, and the breaker stays blind to it.
	CheckoutBlocked
	// ResolvedOnMain — the implementation session found the ticket already fixed
	// on origin/main, by a commit the pre-dispatch own-key skip could not see
	// (one naming a different ticket), and stopped without committing, leaving
	// the resolved marker that names the commit (#329). Only the implementation
	// stage produces it, and only once git confirms origin/main contains that
	// commit. Nothing was handed off, so the stage is not OK and review does not
	// run, but it is no failure: the loop keeps the claim, labels the ticket
	// blocked and comments the commit and the session's reason for a human to
	// close it, and the breaker stays blind. ResolvedBy and ResolvedWhy carry
	// them.
	ResolvedOnMain
	// AlreadyOnMain — the implementation stage's pre-dispatch own-key scan found a
	// recent origin/main commit that names the ticket, so it launched no session
	// (BEH-528, #331). Only the implementation stage produces it, OK, with the
	// commit's full SHA in ResolvedBy and its subject in ResolvedWhy. No session
	// ran, so the pipeline ends the slice there: no review, no retrospective. The
	// loop does not release the ticket, which would select it again within
	// seconds; it keeps the claim, labels the ticket blocked and comments the
	// commit for a human to close, as for ResolvedOnMain. The breaker stays blind.
	AlreadyOnMain
	// RunLive — another live run already holds the ticket's run lock, so this run
	// launched no session and ran no Stage (#366). Two runs on one worktree each
	// see the other's edits, and a checkpoint or push of one can carry the other's
	// half-finished work. The run lock's holders produce it (loophost.HoldRun).
	// Not the ticket's fault and not this run's claim to settle: the loop leaves
	// the claim to the live run, which settles it, moves on to the next ticket,
	// and the breaker stays blind.
	RunLive
	// CIPending — the PR loop's CI watch ran out of its poll budget with CI still
	// running, before it pushed anything (#421). Only the PR Pipeline produces it.
	// No session ran and the branch is as the run found it, so nothing is known
	// about the PR yet: the CI verdict is unknown, not red. The Source takes back
	// the attempt, and the next poll re-checks that commit's CI before it works
	// the PR again. The loop releases the claim and the breaker stays blind, so a
	// slow or queued CI graph cannot trip it. A watch that pushed a fix first is
	// Shipped, whatever its CI has yet to say.
	CIPending
	// SessionBlocked — the implementation session stopped because a human must
	// decide something first, and said why in the blocked marker's reason and
	// questions (#368, ADR-0070): the ticket's premise is false, or it asks for a
	// decision the session cannot make. Only the implementation stage produces it,
	// whatever the session left on its branch. Nothing is handed off, so review
	// does not run, but the slice did its job. The loop keeps the claim, labels
	// the ticket blocked and comments the reason and questions, so selection
	// passes over it until a human removes the label. The breaker stays blind.
	// BlockedWhy and BlockedQuestions carry them.
	SessionBlocked
	// CIAuthFailed — GitHub refused the PR loop's CI checks poll, with a 401 or a
	// 403, on the poll and on its one retry, before the watch pushed anything
	// (#466, ADR-0074). Only the PR Pipeline produces it. The watch read no CI
	// state, so the run is neither a pass nor a red CI: it is a failed run, and the
	// breaker counts it, since a credential fault would sink every PR. No session
	// ran and the branch is as the run found it, so the Source takes back the
	// attempt, the worktree is kept, and the loop releases the claim and works the
	// PR again on its next tick.
	CIAuthFailed
	// ChildrenResolved — the ticket is an umbrella whose every sub-issue the
	// tracker reports done, so the implementation stage launched no session
	// (#498). Its work landed under the children's own numbers, and a session
	// would only confirm that and stop as ResolvedOnMain, after a provision and a
	// base gate. Only the implementation stage produces it, OK, before the claim
	// and the worktree, with the children named in ResolvedWhy. As for
	// AlreadyOnMain, the pipeline ends the slice there, the loop keeps the claim,
	// labels the ticket blocked and comments the children for a human to close
	// it, and the breaker stays blind.
	ChildrenResolved
)

func (d Disposition) String() string {
	switch d {
	case Shipped:
		return "shipped"
	case CapAborted:
		return "cap-aborted"
	case PreflightAborted:
		return "preflight-aborted"
	case RecommendClose:
		return "recommend-close"
	case Interrupted:
		return "interrupted"
	case BaseRed:
		return "base-red"
	case NeedsHuman:
		return "needs-human"
	case CheckoutBlocked:
		return "checkout-blocked"
	case ResolvedOnMain:
		return "resolved-on-main"
	case AlreadyOnMain:
		return "already-on-main"
	case RunLive:
		return "run-live"
	case CIPending:
		return "ci-pending"
	case SessionBlocked:
		return "session-blocked"
	case CIAuthFailed:
		return "ci-watch-auth-failed"
	case ChildrenResolved:
		return "children-resolved"
	default:
		return "no-pr"
	}
}

// Result is a stage's typed outcome — and, folded across the three stages, the
// pipeline's. It is richer than a bare exit code so the pipeline can sequence on
// OK and the loop can branch on Disposition instead of parsing logs or inferring
// from an opaque exit code. OK == true implies Err == nil.
type Result struct {
	// OK is the ground-truth verdict: did this stage do its job? Orthogonal to
	// Disposition — a Shipped PR-loop run can be not-OK (CI red after the auto-fix
	// budget) and an OK implementation is still NoPR (it never pushes).
	OK bool
	// Err is a hard setup/IO error (config load, tracker fetch, Docker preflight)
	// that the standalone wrapper prints to stderr before exiting 1. For the
	// pipeline it is simply folded into "not OK".
	Err error
	// Retryable marks a failed outcome that crashed environmentally with nothing
	// to salvage — no worktree, no commit — as opposed to running to completion
	// and producing no handoff diff. Only the former is worth a fresh attempt (a
	// later run, or a healthy host, may get further); the pipeline re-attempts the
	// stage once when it is set (BEH-543). Never set when OK is true.
	Retryable bool
	// Disposition is what the loop acts on: did this ship, abort, or produce
	// nothing? See [Disposition].
	Disposition Disposition
	// CapResetAt is the exact reset instant the cap-abort message named, resolved at
	// detection (BEH-708). Zero unless Disposition is CapAborted with a parseable
	// reset time, in which case the loop backs off until then rather than a fixed
	// guess.
	CapResetAt time.Time
	// Signal is the stop signal that killed the session when Disposition is
	// Interrupted (#99); zero otherwise.
	Signal syscall.Signal
	// HeldBase and HeldUntil name the base SHA a BaseRed hold was on and when its
	// red verdict stops being trusted (basegate.RedRecheck), so the loop can idle on an
	// unchanged origin/main without selecting, claiming or provisioning again
	// (#190). HeldGate is the Gate that verdict failed, which the PR loop names on
	// the PR it held (#250). Zero otherwise.
	HeldBase  string
	HeldUntil time.Time
	HeldGate  string
	// Refusal says why the committed-fix recovery would not land the branch when
	// Disposition is NeedsHuman (#230); empty otherwise.
	Refusal string
	// ResolvedBy is the full SHA of the origin/main commit that already fixes the
	// ticket, and ResolvedWhy the session's reason, when Disposition is
	// ResolvedOnMain (#329), or the commit's subject when it is AlreadyOnMain
	// (#331), or the done children's keys when it is ChildrenResolved (#498);
	// empty otherwise.
	ResolvedBy  string
	ResolvedWhy string
	// BlockedWhy is the session's reason, and BlockedQuestions what it asks a
	// human to decide, when Disposition is SessionBlocked (#368); empty otherwise.
	BlockedWhy       string
	BlockedQuestions []string
	// GreenBase is the base SHA the implementation stage found green, gated
	// fresh or read from its recorded verdict, for the run's retrospective to
	// unsettle the base-gates-red class on (#311). Empty when the base was red,
	// not gated, or the Result is not the implementation stage's.
	GreenBase string
	// InfraGate names the gate the environment failed twice, a SIGKILL or the
	// like, over a CI fix the PR loop saved unpushed (#500). Its red says nothing
	// of the fix, and a run straight after would meet the same host, so the PR
	// loop's Source backs the PR off before working it again. Empty otherwise.
	InfraGate string
}

// ExitCode is the process exit code this Result means: 0 iff the work it reports
// on did its job. cmd/pipeline exits with it, so the run's verdict and the
// process's agree by construction.
func (r Result) ExitCode() int {
	if r.OK {
		return 0
	}
	return 1
}

// capFailure is the "this stage failed, and an external spending cap may be why"
// Result — the shape the review and retrospective stages end on when their session
// produced no usable work. Keeping the conditional in one place is what stops the
// cap disposition being re-derived (and mis-derived) at each return site.
func capFailure(o session.Outcome) Result {
	if !o.SpendingCapAbort {
		return Result{OK: false}
	}
	return Result{OK: false, Disposition: CapAborted, CapResetAt: o.SpendingCapResetTime}
}

// InterruptedResult is the Result of a Stage whose session a stop signal killed
// (session.Outcome.Interrupted, #99), and whether it was one. A Stage returns it
// as soon as the session exits, before any ground-truth check: a session cut
// short has not handed anything off, so "no handoff commit" would record a
// failure that never happened.
func InterruptedResult(o session.Outcome) (Result, bool) {
	sig, ok := o.Interrupted()
	if !ok {
		return Result{}, false
	}
	return Result{OK: false, Disposition: Interrupted, Signal: sig}, true
}

// LoadConfig loads the harness config: .env first (best-effort), then the
// environment. Shared so the pipeline and each standalone tool load it the same
// way. A load error ends by pointing at `agent-harness doctor`: it names the
// problems the environment and config have, and doctor reports the rest of the
// setup (tools, live credentials, tracker, image) alongside them.
func LoadConfig() (config.Config, error) {
	wd, _ := os.Getwd()
	envFile := config.ResolveEnvFile(os.Getenv, wd)
	config.LoadDotEnv(envFile)

	cfg, err := config.Load(os.Getenv, config.WithWorkingDir(wd), config.WithCommittedProject())
	if err != nil {
		return cfg, config.WithDoctorHint(err)
	}
	for _, w := range cfg.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}

	// The credential file must not live inside the Consumer checkout: every stage
	// bind-mounts that checkout into its sandbox at its real path (ADR-0002), so a
	// .env there is a file the agent session can read — handing over the tracker and
	// GitHub tokens the harness deliberately keeps host-side. A warning, not an
	// error: the run is already configured and refusing it would strand an operator
	// mid-queue for a file they can move afterwards.
	if config.EnvFileInsideProject(envFile, cfg.ProjectPath) {
		fmt.Fprintf(os.Stderr,
			"warning: credential file %s is inside the bind-mounted checkout %s — every sandbox can read it. Move it to %s.\n",
			envFile, cfg.ProjectPath, config.EnvFileHint(os.Getenv))
	}
	return cfg, nil
}

// Setup performs the once-per-run wiring every tool needs: load config, mint a
// run id, and open the ticket-keyed runlog. The pipeline calls it once and
// passes the results to all three stages (DESIGN.md: one config load, one
// runlog); each standalone tool calls it for itself.
// LogsRoot is the harness logs directory under the primary checkout — where the
// per-ticket log dirs and the global loop.jsonl live. Exposed so the cmd
// entrypoints can wire the same global stream the per-ticket loggers feed.
// Logs are per-Consumer, not per-harness-install, so they live in the Consumer's
// own harness directory (config.ProjectDirName) rather than beside the binary.
func LogsRoot(cfg config.Config) string {
	return filepath.Join(config.ProjectDir(cfg.ProjectPath), "logs")
}

func Setup(identifier string) (config.Config, *runlog.Logger, string, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return config.Config{}, nil, "", err
	}
	runID := runlog.MakeRunID(time.Now())
	log, err := runlog.New(LogsRoot(cfg), identifier)
	if err != nil {
		return cfg, nil, "", err
	}
	return cfg, log, runID, nil
}
