package ci

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrPollTimeout is returned when CI checks never reach a terminal state within
// the poll budget — the run is wedged/stuck pending, distinct from a clean
// pass or fail. The caller treats it as a non-success that keeps the PR.
var ErrPollTimeout = errors.New("ci checks did not reach a terminal state within the poll budget")

// PollSpend is the budget a timed-out poll ran to: how long it polled, and the soft
// budget (CI_POLL_BUDGET_MS) and hard ceiling (CI_POLL_MAX_BUDGET_MS) that bounded it.
// The pending narration names it, so an operator whose CI graph outlasts the poll
// sees which budget it used (#424).
type PollSpend struct {
	Waited    time.Duration
	Budget    time.Duration
	MaxBudget time.Duration
}

// pollTimeoutError is the ErrPollTimeout a poll returns, carrying its PollSpend.
type pollTimeoutError struct{ spend PollSpend }

func (e *pollTimeoutError) Error() string {
	return fmt.Sprintf("%s (polled %s)", ErrPollTimeout, e.spend.Waited)
}

func (e *pollTimeoutError) Unwrap() error { return ErrPollTimeout }

// pollSpendOf reads the PollSpend off a poll timeout; false for any other error, or a
// bare ErrPollTimeout that carries none.
func pollSpendOf(err error) (PollSpend, bool) {
	var t *pollTimeoutError
	if errors.As(err, &t) {
		return t.spend, true
	}
	return PollSpend{}, false
}

// ErrPollStalled is returned when the check set stops changing for the stall
// window while still pending — the live run has settled but a context is wedged
// pending (the classic merge-queue / branch-protection trap: a job gated on
// `merge_group` or `refs/heads/main` is reported as an expected-but-never-run
// check on the PR, so it sits in the pending bucket forever). It is a faster,
// more-informative variant of ErrPollTimeout: same non-success outcome (keep the
// PR for a human), but it bails as soon as progress stops rather than burning the
// full budget on a check that will never move on a PR.
var ErrPollStalled = errors.New("ci checks stalled while still pending (no progress within the stall window)")

// ErrWedgedReadyForMergeQueue is returned the instant a poll snapshot is wedged-ready
// (wedgedReady): every real gate is green and the only thing still pending is a
// structurally-wedged required context — a merge-queue/main-only check GitHub lists as
// EXPECTED but never schedules a run for on the PR head. Unlike ErrPollStalled (a
// non-success a human must triage), this is a SUCCESS the caller maps to a green-
// equivalent "ready for the merge queue" pass: the PR has validated everything that
// will ever run on it. It short-circuits on the first such poll rather than burning the
// stall window or budget on a check that will never move on the PR (BEH-614).
var ErrWedgedReadyForMergeQueue = errors.New("ci ready for merge queue (real gates green; only a structurally-wedged required context remains pending)")

// ErrNoCIApplies is returned once the no-checks grace is spent with `gh pr checks`
// still reporting no checks AND Actions having registered no workflow run for the
// head SHA: no workflow's `paths` filter matches the diff (a docs-only PR against a
// Consumer whose workflows allowlist `web/**` and the like), so no check will ever
// run. Like ErrWedgedReadyForMergeQueue it is a SUCCESS the caller maps to a green
// pass; the poll returns it wrapped with the SHA so the reason says why (#101).
var ErrNoCIApplies = errors.New("no CI workflow applies to this diff")

// maxTransientPolls is how many `gh pr checks` calls in a row may fail with a network
// or GitHub server error (errPollTransient) before the poll gives up and surfaces it.
// One blip in a 15-minute window must not end the watch; a run of them means GitHub is
// not reachable from here, or not answering (#194, #471).
const maxTransientPolls = 5

// pollConfig frames one poll: how often to re-check, the overall wall-clock cap,
// and the no-progress (stall) window after which an unchanging-but-still-pending
// check set is treated as wedged. A zero stall disables stall detection (budget
// is then the only bound), which keeps the older callers/tests that don't set it
// behaving exactly as before.
type pollConfig struct {
	interval time.Duration
	budget   time.Duration
	// maxBudget is the hard ceiling for the adaptive budget extension (BEH-685). When it
	// exceeds budget, the poll keeps polling past the soft budget *while a real
	// (non-EXPECTED) gate is still in flight* — a slow-but-running required gate (e.g. the
	// browser-backed linting_and_tests, which can outlast the soft budget) must not be
	// abandoned mid-run and routed to manual triage. Once no real gate remains pending, or
	// maxBudget is reached, the soft-budget timeout stands. Zero (or ≤ budget) disables the
	// extension, so budget is the only bound — the pre-BEH-685 behaviour for callers/tests
	// that don't set it.
	maxBudget time.Duration
	stall     time.Duration
	// noChecksGrace bounds the "no checks reported yet" state separately from budget:
	// the time Actions needs to register runs for a fresh push. Once it is spent with no
	// check ever seen, the poll asks headRuns whether any run exists for the head SHA and,
	// if none does, passes with ErrNoCIApplies (#101). Zero disables it, so budget is the
	// only bound on an empty check set — the pre-#101 behaviour.
	noChecksGrace time.Duration
}

// poll re-runs fetch until its checks reach a terminal verdict (Passed/Failed),
// sleeping `interval` between pending re-checks, bounded by `budget`. It returns
// the terminal verdict and the checks that produced it. A fetch error aborts
// immediately (a real gh failure — auth, bad PR — not something more polling
// fixes), except a network or GitHub server error (errPollTransient), which is retried until
// maxTransientPolls of them land in a row or the budget runs out (#194, #471). If the budget is spent while still pending it returns (Pending, last
// checks, ErrPollTimeout). The clock is injected so the timing is deterministic
// in tests (mirrors git.withRetry).
//
// headRuns reports the PR head SHA and whether Actions has registered any workflow run
// for it; it is consulted only once cfg.noChecksGrace is spent without a check ever
// appearing (nil disables the grace, as does a zero window).
func poll(fetch func() ([]Check, error), headRuns func() (string, bool, error), cfg pollConfig, sleep func(time.Duration), now func() time.Time) (Verdict, []Check, error) {
	start := now()
	deadline := start.Add(cfg.budget)
	// sawChecks latches once gh reports any check set: from then on the run exists and
	// the normal poll path owns it, so the no-checks grace can never fire (#101).
	sawChecks := false
	// graceFrom is when GitHub first answered for the pushed head: the no-checks
	// grace is Actions' time to register runs for that head, so the wait for GitHub
	// to move the PR to it never counts toward it (#515).
	graceFrom := start
	// hardDeadline caps the adaptive extension (BEH-685). The soft budget is only
	// overridden while a real gate is still in flight, and never past this ceiling, so a
	// genuinely-hung required gate can extend the wait but can never make the poll run
	// forever. Disabled (equals the soft deadline) unless maxBudget exceeds budget.
	hardDeadline := deadline
	if cfg.maxBudget > cfg.budget {
		hardDeadline = now().Add(cfg.maxBudget)
	}
	// Stall tracking: the signature of the last pending snapshot and the time it
	// was first observed. While the snapshot keeps changing (jobs flipping
	// pending→pass as the run progresses) stalledSince keeps resetting, so a
	// genuinely-progressing run is never cut short. Once it freezes, the elapsed
	// time accumulates toward cfg.stall.
	var lastSig string
	var stalledSince time.Time
	haveSig := false
	// transient counts consecutive network- or server-error polls (errPollTransient); any
	// answer from GitHub resets it (#194, #471).
	transient := 0
	for {
		checks, err := fetch()
		if !errors.Is(err, errPollTransient) {
			transient = 0
		}
		switch {
		case errors.Is(err, errPollTransient):
			// The poll got no answer about CI, so it says nothing about CI. Back off and
			// poll again like the no-checks-yet window; only a run of them in a row, or
			// a budget spent while GitHub is unreachable, surfaces the error (#194, #471).
			transient++
			if transient >= maxTransientPolls || !now().Add(cfg.interval).Before(hardDeadline) {
				return Pending, nil, err
			}
			sleep(cfg.interval)
			continue
		case err == nil:
			sawChecks = true
			if v := Classify(checks); v != Pending {
				return v, checks, nil
			}
			// Pending. Before waiting, check for the structural wedge: if every real
			// gate is green and the only thing left pending is a merge-queue/main-only
			// EXPECTED context, the PR is ready for the merge queue — short-circuit now
			// rather than burn the stall window/budget on a check that will never move
			// on the PR head (BEH-614).
			if wedgedReady(checks) {
				return Pending, checks, ErrWedgedReadyForMergeQueue
			}
			// otherwise → stall/budget checks below
		case errors.Is(err, errNoChecksYet):
			// Checks not registered yet (just after the PR opened) — treat like
			// pending and keep waiting; drop the empty checks so a timeout reports
			// nothing rather than a stale set.
			checks = nil
			// Past the grace with nothing ever registered, ask Actions directly. No run
			// for the head SHA means no workflow applies to this diff: pass now rather
			// than burn the budget and report a timeout on a PR with nothing to fail.
			// A registered run is a cold start, and an unreadable run list is doubt;
			// both keep waiting (#101).
			if !sawChecks && headRuns != nil && cfg.noChecksGrace > 0 && !now().Before(graceFrom.Add(cfg.noChecksGrace)) {
				if sha, registered, probeErr := headRuns(); probeErr == nil && !registered {
					return Passed, nil, fmt.Errorf("%w (no checks registered for %s)", ErrNoCIApplies, sha)
				}
			}
		case errors.Is(err, errHeadNotReady):
			// GitHub answered for the head before the push, or for a pushed head a
			// check the push answers has not registered on yet. Neither is the pushed
			// head's verdict: keep waiting, and keep only the pushed head's own checks
			// for a timeout to report (#515). It is no "no checks yet" either, so the
			// no-checks grace never passes a PR on it: its clock starts once GitHub
			// has caught up.
			graceFrom = now()
		default:
			return Pending, nil, err
		}

		// Still pending. Detect a stalled run: if the check set has not changed for
		// the stall window, a context is wedged pending and will not move on this PR
		// (a merge-queue/main-only job reported as expected-but-unrun). Bail now
		// instead of waiting out the full budget on it. But only once the snapshot
		// carries stall evidence (stallEvidence): an all-pending snapshot with nothing
		// settled and no EXPECTED mark is a slow CI cold start — the runners simply have
		// not picked the jobs up yet — and is byte-for-byte identical in signature to a
		// real wedge, so firing on it abandons a PR that would go green on its own
		// (BEH-620). Until real progress or an EXPECTED context appears, keep polling to
		// the budget.
		if cfg.stall > 0 && stallEvidence(checks) {
			sig := checksSignature(checks)
			if !haveSig || sig != lastSig {
				lastSig, stalledSince, haveSig = sig, now(), true
			} else if !now().Before(stalledSince.Add(cfg.stall)) && pendingAllWedged(checks) {
				// Only bail as wedged once the frozen pending set is *entirely* EXPECTED
				// wedges. A still-running real gate (pending, not EXPECTED) holds the same
				// signature for its whole run, so a freeze alone is not proof of a wedge —
				// keep polling to the budget rather than abandoning an about-to-go-green PR
				// (BEH-623).
				return Pending, checks, ErrPollStalled
			}
		}

		// Stop if the next interval would carry us past the budget (no point
		// sleeping toward a deadline we can't beat) — unless a real (non-EXPECTED) gate
		// is still in flight and we're within the hard ceiling, in which case keep
		// polling. A slow-but-running required gate (the browser-backed linting_and_tests
		// routinely outlasts the 12 min soft budget) must not be abandoned mid-run and
		// routed to manual triage just because CI is slower than the fixed cap (BEH-685).
		if !now().Add(cfg.interval).Before(deadline) {
			extend := hasRealPending(checks) && now().Add(cfg.interval).Before(hardDeadline)
			if !extend {
				spend := PollSpend{Waited: now().Sub(start), Budget: cfg.budget, MaxBudget: cfg.maxBudget}
				return Pending, checks, &pollTimeoutError{spend: spend}
			}
		}
		sleep(cfg.interval)
	}
}

// stallEvidence reports whether a frozen pending snapshot carries enough signal to
// be treated as a genuine stall rather than a slow CI cold start. A real wedge always
// leaves one of two marks: at least one real (non-EXPECTED) gate has already settled
// into a terminal bucket — typically a green pass/skip, since a fail would have
// classified the whole run already — or a structurally-wedged EXPECTED context is
// present (a merge-queue/main-only required check that will never run on the PR head).
// An all-pending snapshot with neither mark is a queue that simply has not picked the
// jobs up yet; freezing on it is a slow start, not a wedge, so the poller keeps waiting
// to the budget instead of abandoning a PR that would go green on its own (BEH-620).
// This mirrors the evidence wedgedReady requires before short-circuiting a clean wedge.
func stallEvidence(checks []Check) bool {
	for _, c := range checks {
		if isWedged(c) || c.Bucket != BucketPending {
			return true
		}
	}
	return false
}

// checksSignature is an order-independent fingerprint of a pending snapshot —
// each check's name+bucket, sorted — so stall detection keys off real changes
// (a job flipping bucket, appearing, or disappearing) and not gh's arbitrary
// ordering between polls.
func checksSignature(checks []Check) string {
	parts := make([]string, len(checks))
	for i, c := range checks {
		parts[i] = c.Name + "\x00" + c.Bucket
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x1f")
}
