package ci

import (
	"errors"
	"fmt"
	"time"
)

// Driver is the set of effects WatchAndFix orchestrates, each host-side or
// sandbox glue the real implementation (newGhDriver) wires to gh/git/session.
// Keeping them behind this seam lets the loop logic stay pure and unit-tested.
type Driver interface {
	// Poll blocks until the PR head's checks reach a terminal verdict (or the
	// poll budget is spent → ErrPollTimeout), returning that verdict + checks.
	Poll() (Verdict, []Check, error)
	// Rerun re-triggers the given failed checks once, to wash out flakes before
	// the harness starts editing code.
	Rerun(failed []Check) error
	// RecordFlake records the failed attempt of checks a re-run washed out: their
	// failing steps and a bounded tail of the failed log, kept in the ticket's log
	// dir for the retrospective, which cannot reach the remote (#371). It returns
	// each check's failing step by check name. It is best-effort: what it could not
	// fetch is missing from the map, and it never fails the watch.
	RecordFlake(failed []Check) map[string]string
	// Narrate writes one line to the run log, for what the watch did that no
	// Outcome carries: a red the flake re-run did not wash out (#397).
	Narrate(line string)
	// Deterministic reads the failed checks' logs before the flake re-run and says
	// why the red is a static check's, which gives the same answer on every run, or
	// "" when it may not be (#538).
	Deterministic(failed []Check) string
	// Fix fetches the failed logs and runs a sandboxed Claude session over the
	// worktree to diagnose + fix + commit locally. red says what the watch knows of
	// the red the session answers: whether it already failed on a CI re-run of the
	// commit (#397), or is deterministic (#538).
	Fix(failed []Check, red Red) error
	// Push pushes the new fix commit to the PR branch (no force, append-only).
	Push() error
	// AwaitHeadRun blocks until CI has registered a run whose head commit matches the
	// branch HEAD — the commit the just-pushed fix produced — so the following Poll
	// reads the new commit's checks instead of the prior run's stale red. Without it a
	// fast fix lands before CI re-evaluates and the immediate re-poll re-acts on the
	// predating run, burning another fix session on an already-fixed problem (BEH-493).
	// It returns ErrCIRerunTimeout if CI never picks up the new HEAD within the budget.
	AwaitHeadRun() error
	// MergeState reports the PR's mergeability against base, polling through
	// GitHub's async UNKNOWN window. Green checks on a PR that conflicts with base
	// (main moved underneath it) are not actually shippable, so WatchAndFix gates
	// every green verdict on this. A persistently-UNKNOWN or unreadable state must
	// not block a green PR — it returns MergeUnknown / an error and the watch
	// degrades to passing rather than failing on something indeterminate.
	MergeState() (MergeVerdict, error)
	// DiffEmpty reports whether the pushed PR branch makes ZERO net change against
	// origin/main (an empty `git diff origin/main`). Such a branch has nothing for CI
	// to validate that main hasn't already validated, so watching it just burns the
	// poll budget on a PR that can never meaningfully go green (BEH-602/BEH-604, the
	// PR #642 waste). It is fail-safe: any doubt (an unreadable ref, a git error)
	// reports false so the normal watch still runs — the harness would rather watch
	// than wrongly skip a real branch.
	DiffEmpty() bool
	// DocsOnly reports whether the pushed PR branch's net diff against origin/main
	// touches ONLY documentation/prose paths no build gate or CI job reads (root
	// markdown, docs/**) — a change that provably cannot break CI, so polling the full
	// job just burns the poll budget (BEH-687, the PR #743 waste: a one-line AGENTS.md
	// edit died to the ~12-min poll timeout). Fail-safe like DiffEmpty: any git doubt
	// reports false so the normal watch still runs. Delegated to gitpkg.BranchDocsOnly.
	DocsOnly() bool
	// RebaseOntoBase auto-resolves a stale-base conflict: it rebases the PR branch
	// onto the latest origin/main and, if the replay is clean, re-pushes (force-with-
	// lease) and returns RebaseClean; a genuine content conflict aborts the rebase
	// (branch untouched) and returns RebaseConflict for a human. This is what keeps a
	// long pipeline from dead-ending when a sibling PR merged underneath it (BEH-570).
	RebaseOntoBase() (RebaseVerdict, error)
}

// Config bounds the whole CI watch: the auto-fix loop (used by WatchAndFix) and
// the per-poll wait (used by the production GhDriver). One struct so the cmd
// configures it all in one place.
type Config struct {
	// MaxFixAttempts caps how many diagnose+fix+push cycles to try before giving
	// up (the flake re-run is separate and does not count against it).
	MaxFixAttempts int
	// Budget is the overall wall-clock cap across the whole watch; no new fix
	// attempt starts once it is spent. It is a soft bound: it gates only the start
	// of each fix attempt, not the per-attempt waits — the poll waits and the
	// post-push wait-for-CI-rerun (AwaitHeadRun) are each ≤ PollBudget — so the real
	// elapsed time of a watch can overrun Budget by several PollBudget-bounded waits.
	Budget time.Duration
	// PollInterval is how often the GhDriver re-checks CI while it is pending.
	PollInterval time.Duration
	// PollBudget caps a single wait for checks to reach a terminal state.
	PollBudget time.Duration
	// PollStall is the no-progress window: once a pending check set that carries stall
	// evidence (a settled real gate, or an EXPECTED context — see stallEvidence) stops
	// changing for this long, the run is treated as wedged (a merge-queue/main-only
	// context reported as expected-but-never-run on the PR) and the poll bails with
	// ErrPollStalled instead of burning the full PollBudget. An all-pending cold start
	// with no such evidence is never stalled — it rides to PollBudget (BEH-620). Zero
	// disables it.
	PollStall time.Duration
	// PollMaxBudget is the hard ceiling for the adaptive budget extension (BEH-685). When it
	// exceeds PollBudget, a poll that reaches the soft PollBudget while a real (non-EXPECTED)
	// required gate is still in flight keeps polling up to this ceiling rather than timing
	// out — a slow-but-running gate (the browser-backed linting_and_tests routinely outlasts
	// the soft budget) must not be abandoned mid-run. Zero (or ≤ PollBudget) disables it;
	// PollBudget is then the only bound.
	PollMaxBudget time.Duration
	// NoChecksGrace bounds how long a poll waits on "no checks reported" before asking
	// Actions whether any run exists for the head SHA. None means no workflow's `paths`
	// filter matches the diff, so the poll passes (ErrNoCIApplies) instead of waiting out
	// PollBudget and reporting a timeout (#101). Zero disables it.
	NoChecksGrace time.Duration
}

// ErrSpendingCapActive is the sentinel a Fix callback returns when the auto-fix
// session could not run because the account's spending cap is active (BEH-571).
// It is a retry-after-reset condition — not a code defect, not unfixable CI — so
// WatchAndFix surfaces it as a distinct class rather than counting the 1-second
// no-op session as a fix-attempt failure (mirroring the implementation/review/
// retrospective stages' SpendingCapAbort handling from BEH-494).
var ErrSpendingCapActive = errors.New("auto-fix skipped: spending cap reached, retry after reset")

// ErrFixRefused is what a Fix callback wraps when it withheld a fix it already
// knows is still red: the harness's own gate over the fix merged with origin/main
// failed, so CI on the PR's merge ref would too (#259). WatchAndFix pushes
// nothing and polls nothing for it, spends the attempt, and starts the next at
// once; the callback hands that attempt the reason it refused.
var ErrFixRefused = errors.New("auto-fix refused before the push")

// ErrPushUnwatched is what a Fix callback wraps when it accepted a fix CI cannot
// judge yet: the PR head already conflicts with origin/main, which the fix did
// not cause, and GitHub runs no CI on a conflicting PR (#508). WatchAndFix pushes
// the fix and ends the watch, without waiting for a CI run that never starts; the
// conflict is the next run's to resolve, and its re-gate covers the fix.
var ErrPushUnwatched = errors.New("auto-fix pushed unwatched")

// Outcome is the terminal result of watching (and trying to fix) CI.
type Outcome struct {
	OK bool
	// Reason is a one-line human summary (green / fixed / why it gave up).
	Reason string
	// Failing carries the last failing checks when !OK, for the operator report.
	Failing []Check
	// SpendingCapAbort marks the non-OK outcome where the auto-fix session hit an
	// active spending cap (ErrSpendingCapActive) rather than failing on the code.
	// It lets the caller log a retry-after-reset breadcrumb instead of a spurious
	// "CI did not go green" failure (BEH-571).
	SpendingCapAbort bool
	// RecommendClose marks the zero-net-diff short-circuit (BEH-602): the pushed
	// branch makes no change against origin/main, so there is nothing for CI to
	// validate and the PR is a no-op. The watch returns at once rather than burning
	// the poll budget on a PR that can never meaningfully go green; the PR and
	// security-alerts loops report it as CI not green, with its Reason.
	RecommendClose bool
	// PollFault marks the non-OK outcome where the watch never read CI's verdict:
	// gh is not on the harness PATH, or a gh call failed in a way the watch does not
	// degrade past. It is a tooling fault, not a red CI, and the callers narrate it
	// as "could not poll CI" rather than "CI did not go green" (#383).
	PollFault bool
	// Pending marks the non-OK outcome where CI was still running when the poll
	// budget ran out (ErrPollTimeout): the verdict is unknown, not red. Failing
	// carries the checks still pending. A slow or queued CI graph lands here after
	// a good fix, so the callers narrate it apart from "CI did not go green", and
	// the PR loop re-checks that commit's CI on its next poll before it launches
	// any fix session (#421).
	Pending bool
	// AuthFailed marks the non-OK outcome where GitHub refused the checks poll's
	// credentials, a 401 or a 403, on the poll and on its one retry: the watch read
	// no CI state at all. It is neither a pass nor a red CI, so the PR loop ends the
	// run as a failure and works the PR again on its next tick (#466).
	AuthFailed bool
	// Polled is the budget a Pending outcome's poll ran to, when the poll recorded
	// it; the zero value otherwise (#424).
	Polled PollSpend
	// Unreachable marks the Pending outcome where GitHub stayed unreachable while
	// the watch confirmed CI re-ran for a fix it pushed: CI state unknown, not a red
	// CI, and the next poll re-reads the pushed head's CI before any fix session
	// (#517).
	Unreachable bool
}

// PendingNarration is the run-log line the PR and security-alerts loops write for
// a Pending outcome (#421): CI is still running, not red, on the checks it names.
// It names the knobs a Consumer whose CI graph outlasts the poll raises in its
// .agent-harness/.env.
func PendingNarration(o Outcome) string {
	if o.Unreachable {
		return "CI state unknown (not a red CI): " + o.Reason
	}
	line := "CI still pending past the poll budget (not a red CI)"
	if len(o.Failing) > 0 {
		line += " on " + flakeNames(o.Failing, nil)
	}
	if p := o.Polled; p.Waited > 0 {
		line += fmt.Sprintf(" after %s of polling (CI_POLL_BUDGET_MS=%s, CI_POLL_MAX_BUDGET_MS=%s)", p.Waited.Round(time.Second), p.Budget, p.MaxBudget)
	}
	return line + " — for a CI graph that takes longer, raise CI_POLL_BUDGET_MS and CI_POLL_MAX_BUDGET_MS"
}

// WatchAndFix polls CI for the just-pushed PR and, on failure, drives a bounded
// auto-fix loop: one flake re-run first (a flaky real-time spec shouldn't trigger
// a code edit), then up to MaxFixAttempts diagnose+fix+push+re-poll cycles within
// the wall-clock Budget. It returns OK on green (immediately, after the re-run, or
// after a fix) and non-OK — keeping the PR + worktree for a human — on a poll
// timeout, a driver error, or attempt/budget exhaustion. now is injected so the
// budget is deterministic in tests.
func WatchAndFix(d Driver, cfg Config, now func() time.Time) Outcome {
	// A pushed branch that makes zero net change against origin/main has nothing for
	// CI to validate that main hasn't already validated — watching it just burns the
	// whole poll budget on a PR that can never meaningfully go green (BEH-602/BEH-604,
	// the PR #642 waste). The normal flow rarely reaches here: the review push-gate
	// recommend-closes a zero-diff branch before the push (BEH-603). But a branch that
	// became a no-op only AFTER the pre-push rebase (a sibling PR merged the same fix
	// during the gate) is already pushed, so this is the backstop. Short-circuit to the
	// recommend-close disposition before the first poll. DiffEmpty is fail-safe (false
	// on any git doubt), so a flaky read falls through to the normal watch.
	if d.DiffEmpty() {
		return Outcome{OK: false, RecommendClose: true, Reason: zeroDiffReason}
	}

	// A docs-only diff (root markdown / docs/**, nothing a gate or CI job reads) cannot
	// break CI, so polling the full job just burns the whole poll budget on a change that
	// can never fail it (BEH-687, the PR #743 waste: a one-line AGENTS.md edit died to the
	// ~12-min poll timeout). Short-circuit to a green ship — but still through greenOutcome
	// so the mergeability gate runs, exactly like the wedged-ready pass (BEH-614). DocsOnly
	// is fail-safe (false on any git doubt), so a real code change falls through to the
	// normal watch. Ordered after DiffEmpty: a zero-net-diff branch has no paths to classify.
	if d.DocsOnly() {
		return greenOutcome(d, docsOnlyReason)
	}

	deadline := now().Add(cfg.Budget)

	v, checks, err := d.Poll()
	if err != nil {
		return handlePollErr(d, err, checks)
	}
	if v == Passed {
		return greenOutcome(d, "CI is green")
	}
	failed := FailedChecks(checks)

	// A static check's red is the same on every run of the commit: a re-run can never
	// wash it out and costs a whole CI round, so the fix session starts on it now
	// (#538).
	if why := d.Deterministic(failed); why != "" {
		d.Narrate("CI red on a deterministic check (" + why + ") — skipping the flake re-run")
		return fixLoop(d, cfg, now, deadline, failed, Red{Deterministic: why})
	}
	rerun := rerunnable(failed)

	// One flake re-run before treating the failure as real — re-running the same
	// commit's failed checks washes out infra/flake reds without thrashing on a
	// code edit (per the ticket's flake-vs-real guidance).
	if err := d.Rerun(failed); err != nil {
		return Outcome{OK: false, Reason: "re-running failed checks errored: " + err.Error(), Failing: failed}
	}
	v, checks, err = d.Poll()
	if err != nil {
		return handlePollErr(d, err, checks)
	}
	if v == Passed {
		// Name the checks the re-run washed out: every caller writes Reason to the
		// run log, where the retrospective tells a one-off blip from a check that
		// flakes on every PR (#357). A non-OK verdict from the mergeability gate
		// replaces the green reason, so it carries the names too. Each name carries
		// its failing step where the flake record found one (#371).
		flake := "flake: " + flakeNames(failed, d.RecordFlake(failed))
		out := greenOutcome(d, "CI green after re-running the failed checks ("+flake+")")
		if !out.OK {
			out.Reason += " (CI went green only after re-running the failed checks; " + flake + ")"
		}
		return out
	}
	failed = FailedChecks(checks)

	// The re-run checks still red failed twice on the same commit. Without this line
	// the run log went from "watching CI" to the first fix session, and nothing showed
	// a re-run happened (#397). A check with no Actions run behind it was not re-run,
	// so the second red says nothing about it; a re-run check that went green washed
	// out, so it is not named as failing twice.
	twice := stillFailing(rerun, failed)
	redOnRerun := len(twice) > 0
	if redOnRerun {
		d.Narrate("CI still red after re-running the failed checks (" + flakeNames(twice, nil) + ") — treating as real")
	}
	return fixLoop(d, cfg, now, deadline, failed, Red{OnRerun: redOnRerun})
}

// Red is what the watch knows of the red a fix session answers.
type Red struct {
	// OnRerun says the checks already failed on a CI re-run of the same commit
	// (#397).
	OnRerun bool
	// Deterministic says why the red is a static check's, so the watch skipped the
	// flake re-run and the failure reproduces locally (#538). "" when it may not be.
	Deterministic string
}

// fixLoop is the real failure's bounded diagnose + fix + push + re-poll. red is
// told only to fixes over the commit it was read on.
func fixLoop(d Driver, cfg Config, now func() time.Time, deadline time.Time, failed []Check, red Red) Outcome {
	var refused error
	for attempt := 1; attempt <= cfg.MaxFixAttempts; attempt++ {
		if !now().Before(deadline) {
			return Outcome{
				OK:      false,
				Reason:  fmt.Sprintf("CI still red and the %s auto-fix budget is spent", cfg.Budget),
				Failing: failed,
			}
		}
		refused = nil
		var unwatched error
		if err := d.Fix(failed, red); errors.Is(err, ErrPushUnwatched) {
			unwatched = err
		} else if err != nil {
			// A fix the harness's own gate already showed is still red is not
			// pushed: CI would only say so again, a whole CI round later (#259).
			if errors.Is(err, ErrFixRefused) {
				refused = err
				continue
			}
			// A spending-cap abort means the fix session never ran — defer rather than
			// count it as a fix-attempt failure, so a cap-active window doesn't sink an
			// otherwise-recoverable CI-fix that a post-reset re-dispatch would land
			// (BEH-571).
			if errors.Is(err, ErrSpendingCapActive) {
				return Outcome{
					OK:               false,
					Reason:           "auto-fix deferred — spending cap reached, retry after reset",
					Failing:          failed,
					SpendingCapAbort: true,
				}
			}
			return Outcome{OK: false, Reason: "auto-fix session failed: " + err.Error(), Failing: failed}
		}
		if err := d.Push(); err != nil {
			return Outcome{OK: false, Reason: "pushing the fix failed: " + err.Error(), Failing: failed}
		}
		if unwatched != nil {
			return Outcome{OK: false, Reason: "pushed the auto-fix without watching CI for it: " + unwatched.Error(), Failing: failed}
		}
		// The next red is CI on the pushed fix, a commit no re-run touched and no
		// log was read for.
		red = Red{}
		// Don't re-poll until CI has actually started a run for the commit we just
		// pushed. A fast fix routinely lands before CI re-evaluates; the prior run's
		// red is still showing, and an immediate re-poll would re-act on that stale
		// failure — launching another fix session against an already-fixed problem
		// (BEH-493). Wait for CI to catch up to the new HEAD first.
		if err := d.AwaitHeadRun(); err != nil {
			return ciRerunErrOutcome(err, failed)
		}
		v, checks, err := d.Poll()
		if err != nil {
			return handlePollErr(d, err, checks)
		}
		if v == Passed {
			return greenOutcome(d, fmt.Sprintf("CI green after %d auto-fix attempt(s)", attempt))
		}
		failed = FailedChecks(checks)
	}

	reason := fmt.Sprintf("CI still red after %d auto-fix attempt(s)", cfg.MaxFixAttempts)
	if refused != nil {
		reason += "; the last was not pushed: " + refused.Error()
	}
	return Outcome{OK: false, Reason: reason, Failing: failed}
}

// zeroDiffReason is the operator-facing summary when the watch short-circuits a
// pushed branch that makes zero net change against origin/main (BEH-602): nothing
// for CI to validate, so recommend closing the ticket/PR as superseded rather than
// polling a PR that can never meaningfully go green.
const zeroDiffReason = "pushed branch makes zero net change against origin/main (empty diff) — nothing for CI to validate; recommend closing the PR/ticket as a duplicate/superseded rather than watching a no-op PR"

// docsOnlyReason is the operator-facing summary when the watch short-circuits a
// docs-only branch (BEH-687): the diff touches only documentation/prose paths no
// gate or CI job reads, so the change cannot break CI and the full poll budget would
// be burned for nothing. The PR is a trivially-mergeable green ship (still gated on
// mergeability via greenOutcome), so the watch passes immediately.
const docsOnlyReason = "diff touches only docs/prose paths no gate or CI job reads — the change cannot break CI; passing the watch immediately as trivially-mergeable instead of burning the poll budget on a job it cannot fail"

// wedgedReadyReason is the operator-facing summary for a wedged-ready pass (BEH-614):
// every real gate is green and the only thing left pending is a structurally-wedged
// required context — a merge-queue/main-only check GitHub never schedules on the PR
// head. The PR is done and ready for the merge queue, so the watch passes (after the
// usual mergeability gate) instead of burning the poll budget on a check that will
// never move on the PR.
const wedgedReadyReason = "CI green on all gates that run on the PR; the only pending check is a structurally-wedged required context (merge-queue/main-only) — ready for the merge queue"

// handlePollErr routes a poll error to an outcome. The wedged-ready and no-CI sentinels are a
// SUCCESS — route them through greenOutcome so the mergeability gate still runs before
// declaring the PR ready (BEH-614); every other error is the failure-shaped
// pollErrOutcome (timeout, stall, unobservable, unreachable, real gh failure).
func handlePollErr(d Driver, err error, checks []Check) Outcome {
	if errors.Is(err, ErrWedgedReadyForMergeQueue) {
		return greenOutcome(d, wedgedReadyReason)
	}
	// No workflow applies to the diff (#101): the wrapped error already reads as the
	// operator reason, SHA included, so pass it through the same mergeability gate.
	if errors.Is(err, ErrNoCIApplies) {
		return greenOutcome(d, err.Error())
	}
	return pollErrOutcome(err, checks)
}

// mergeConflictReason is the operator-facing summary when CI is green but the PR
// conflicts with base. It is deliberately distinct from a check-failure reason:
// this is a rebase/merge problem, not a test failure, so the human resolves it
// by rebasing rather than chasing a red check (BEH-484).
const mergeConflictReason = "CI is green but the PR conflicts with base (merge conflict — main moved underneath it); rebase the branch and re-push"

// mergeUnconfirmedNote is appended to a green pass when the mergeability probe
// could not resolve — a persistently-UNKNOWN window or an unreadable/errored
// merge state. CI is green and was observed, so the run still passes; the
// conflict-with-base guard simply could not run, and the operator is told to
// eyeball mergeability rather than handed a bare "CI is green". This mirrors the
// unreachable-GitHub degrade, which likewise surfaces a *distinct* reason
// instead of silently passing (BEH-484/BEH-476).
const mergeUnconfirmedNote = " — note: mergeability against base could not be confirmed; check the PR has no merge conflict before merging"

// maxRebaseAttempts caps how many times a green watch will auto-rebase a stale-base
// conflict before deferring to a human. main can keep moving underneath the branch,
// so the loop must not chase it forever; in practice one rebase resolves it. The cap
// is the backstop against a pathological merge storm (BEH-570).
const maxRebaseAttempts = 2

// rebaseFailedReason / rebaseBrokeCIReason are the operator summaries for the two
// ways an auto-rebase can fall short of a clean pass: the rebase/re-push itself
// errored (a gh/git failure), or it applied cleanly but the rebased commit is now
// red on CI (the moved base genuinely broke the build — a real failure, not a
// merge-conflict dead-end).
const (
	rebaseFailedReason  = "CI is green but auto-rebasing the PR onto base failed: "
	rebaseBrokeCIReason = "auto-rebased the PR onto the latest base but CI is now red on the rebased commit"
)

// greenOutcome confirms the PR is also mergeable before declaring CI a pass, and —
// new in BEH-570 — auto-resolves the common stale-base case instead of dead-ending
// on it. On a MergeConflicting verdict it rebases the branch onto the latest base
// (RebaseOntoBase): a stale-base "conflict" (a sibling PR merged underneath) replays
// cleanly, is re-pushed, and — once CI re-runs green on the rebased commit and the
// merge re-reads clean — passes with no human needed. Only a genuine content
// conflict (RebaseConflict) keeps the distinct non-OK merge-conflict outcome a human
// resolves. The rebase loop is capped (maxRebaseAttempts) so a continuously-moving
// main can't spin it forever. An unreadable or persistently-UNKNOWN merge state must
// not block an otherwise-green PR, so it degrades to a green pass with the conflict
// guard flagged as unrun (mergeUnconfirmedNote), mirroring the unreachable-GitHub
// degrade rather than passing silently.
func greenOutcome(d Driver, reason string) Outcome {
	for attempt := 0; ; attempt++ {
		switch mv, err := d.MergeState(); {
		case err == nil && mv == MergeClean:
			return Outcome{OK: true, Reason: reason}
		case err == nil && mv == MergeConflicting:
			// Fall through to the auto-rebase handling below.
		default:
			// Indeterminate (persistent UNKNOWN) or unreadable merge state: never block
			// an otherwise-green PR, but flag that mergeability wasn't confirmed.
			return Outcome{OK: true, Reason: reason + mergeUnconfirmedNote}
		}

		// The PR conflicts with base. Once the rebase attempts are spent, hand off.
		if attempt >= maxRebaseAttempts {
			return Outcome{OK: false, Reason: mergeConflictReason}
		}
		switch rv, err := d.RebaseOntoBase(); {
		case err != nil:
			return Outcome{OK: false, Reason: rebaseFailedReason + err.Error()}
		case rv == RebaseConflict:
			return Outcome{OK: false, Reason: mergeConflictReason}
		}

		// Clean rebase + re-push. Confirm CI re-runs green on the rebased HEAD before
		// re-checking mergeability — the rebased commit could break on the new base,
		// and main may have moved again in the meantime.
		if err := d.AwaitHeadRun(); err != nil {
			return ciRerunErrOutcome(err, nil)
		}
		v, checks, err := d.Poll()
		switch {
		case errors.Is(err, ErrWedgedReadyForMergeQueue):
			// The rebased commit's real gates are green; only the merge-queue/main-only
			// wedge remains. Treat it as passed and re-check mergeability (BEH-614).
		case errors.Is(err, ErrNoCIApplies):
			// No workflow applies to the rebased diff either: nothing to fail (#101).
		case err != nil:
			return pollErrOutcome(err, checks)
		case v != Passed:
			return Outcome{OK: false, Reason: rebaseBrokeCIReason, Failing: FailedChecks(checks)}
		}
		// Loop: re-check mergeability on the rebased branch.
	}
}

// unobservableReason is the operator-facing summary when GitHub answers the
// checks poll with a 403: the token cannot read check runs (a fine-grained PAT,
// BEH-476). The watch read no CI state, so it is no pass (#466).
const unobservableReason = "CI watch read no CI state: CI status unobservable with this token (HTTP 403 resource not accessible) — needs a classic repo-scoped PAT; the PR is worked again on the next poll"

// unauthenticatedReason is the operator-facing summary when GitHub answers the
// checks poll with a 401 / bad credentials (BEH-627), on the poll and on its
// retry. The watch read no CI state, so it is no pass: a red PR it passed would
// wait for a later tick with no fix session run (#466).
const unauthenticatedReason = "CI watch read no CI state: gh not authenticated for the checks poll (HTTP 401 / bad credentials) — fix the harness gh auth; the PR is worked again on the next poll"

// unreachableReason prefixes the operator-facing summary when `gh pr checks` kept
// failing with network errors (#194) or GitHub server errors (#471). No check was seen to fail and the diff is
// pushed and gate-green, so this fails soft to a pass; the last
// network error follows it for diagnosis.
const unreachableReason = "CI watch unavailable: network or server errors reaching GitHub, check CI manually — PR was pushed OK; last error: "

// ghMissingReason prefixes the operator-facing summary when the checks poll could
// not run gh at all (#383). Every gh read the watch makes needs it, so nothing more
// polling does helps; exec's lookup error follows it.
const ghMissingReason = "CI watch could not run: the gh CLI is not on the harness PATH — PR was pushed, check CI manually and install gh (https://cli.github.com) where the harness runs; "

// pollErrOutcome turns a poll error into an outcome. A poll GitHub refused, an
// unobservable-checks 403 or a bad-credentials 401, is AuthFailed: the watch read
// no CI state, so it is neither a pass nor a red CI (#466). A run of network
// or server errors (errPollTransient, #194, #471) degrades to a pass: the harness could not read
// CI, and no check was seen to fail. A timeout means CI never
// settled: a Pending outcome, unknown rather than red, reporting the still-non-green
// checks (#421). A missing gh (#383) and any other error are a poll fault: the
// watch never read a verdict, so the outcome says so instead of passing for a red
// CI.
func pollErrOutcome(err error, checks []Check) Outcome {
	if errors.Is(err, errChecksUnobservable) {
		return Outcome{OK: false, AuthFailed: true, Reason: unobservableReason}
	}
	if errors.Is(err, errChecksUnauthenticated) {
		return Outcome{OK: false, AuthFailed: true, Reason: unauthenticatedReason}
	}
	if errors.Is(err, errPollTransient) {
		return Outcome{OK: true, Reason: unreachableReason + err.Error()}
	}
	if errors.Is(err, ErrPollStalled) {
		return Outcome{
			OK:      false,
			Reason:  "CI stalled while still pending (no further progress within the stall window — a required check may be wedged, e.g. a merge-queue/main-only context that won't run on the PR, or a gate that hung); check the PR manually",
			Failing: notGreen(checks),
		}
	}
	if errors.Is(err, ErrPollTimeout) {
		out := Outcome{
			OK:      false,
			Pending: true,
			Reason:  "CI never reached a terminal state (still pending past the poll budget)",
			Failing: notGreen(checks),
		}
		out.Polled, _ = pollSpendOf(err)
		return out
	}
	if errors.Is(err, errGhMissing) {
		return Outcome{OK: false, PollFault: true, Reason: ghMissingReason + err.Error()}
	}
	return Outcome{OK: false, PollFault: true, Reason: "polling CI failed: " + err.Error(), Failing: FailedChecks(checks)}
}

// ciRerunErrOutcome turns an AwaitHeadRun failure into an outcome. The fix was
// pushed, but the harness could not confirm CI re-ran for it: ErrCIRerunTimeout
// means CI never started a run for the new HEAD within the budget (don't keep
// guessing — leave the PR for a human to re-run); a run of reads that got no answer
// from GitHub (errPollTransient) leaves CI state unknown, a Pending outcome the next
// poll re-reads (#517); any other error is a real gh/git failure surfaced verbatim.
// Either way the PR + worktree are kept (BEH-493).
func ciRerunErrOutcome(err error, failed []Check) Outcome {
	if errors.Is(err, errPollTransient) {
		return Outcome{
			OK:          false,
			Pending:     true,
			Unreachable: true,
			Reason:      "pushed the fix, but GitHub could not be reached to confirm CI re-ran for it; the next poll re-reads the pushed commit's CI — last error: " + err.Error(),
			Failing:     failed,
		}
	}
	if errors.Is(err, ErrCIRerunTimeout) {
		return Outcome{
			OK:      false,
			Reason:  "pushed the auto-fix but CI never started a new run for it within the budget — re-run CI / check the PR manually",
			Failing: failed,
		}
	}
	return Outcome{OK: false, Reason: "confirming CI re-ran for the fix failed: " + err.Error(), Failing: failed}
}

// notGreen returns every check that is not passing or skipping — i.e. the
// pending/failed/cancelled ones worth showing a human when CI is stuck.
func notGreen(checks []Check) []Check {
	var out []Check
	for _, c := range checks {
		if c.Bucket != BucketPass && c.Bucket != BucketSkipping {
			out = append(out, c)
		}
	}
	return out
}
