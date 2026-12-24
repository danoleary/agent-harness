package verify

import (
	"regexp"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/session"
)

func TestTddPassesWhenWorktreeAndCommitAhead(t *testing.T) {
	r := Tdd(&truth{t: t, exists: true, ahead: 1})
	if !r.OK {
		t.Errorf("expected OK, got %+v", r)
	}
	// The narration carries the commit count, so a passing handoff says how much
	// work it is vouching for without the caller re-reading ground truth for it.
	if !regexp.MustCompile(`1 commit ahead`).MatchString(r.Reason) {
		t.Errorf("reason %q should name the single commit (no plural)", r.Reason)
	}
	if got := Tdd(&truth{t: t, exists: true, ahead: 3}).Reason; !regexp.MustCompile(`3 commits ahead`).MatchString(got) {
		t.Errorf("reason %q should pluralise a multi-commit handoff", got)
	}
}

func TestTddFailsWhenNoWorktree(t *testing.T) {
	r := Tdd(&truth{t: t, exists: false, ahead: 0})
	if r.OK {
		t.Error("expected failure when worktree absent")
	}
	if !regexp.MustCompile(`(?i)worktree`).MatchString(r.Reason) {
		t.Errorf("reason %q does not mention worktree", r.Reason)
	}
}

func TestTddFailsWhenNoCommitAhead(t *testing.T) {
	r := Tdd(&truth{t: t, exists: true, ahead: 0})
	if r.OK {
		t.Error("expected failure when no commit ahead")
	}
	if !regexp.MustCompile(`(?i)commit`).MatchString(r.Reason) {
		t.Errorf("reason %q does not mention commit", r.Reason)
	}
}

// BEH-597: a branch that shares NO common ancestor with origin/main (an empty
// `git merge-base feat/<slug> origin/main`) is a disjoint history — the BEH-355
// 963-commits-ahead condition. It satisfies the worktree + commits-ahead checks
// (it is "ahead" by all of its own commits), so without an explicit disjoint
// signal it sails through as a healthy pass and the pre-push rebase then collides
// trying to replay every disjoint commit. A disjoint history is never a real
// single-ticket handoff; it must be a suspect/FAILED ground truth, not success.
func TestTddFailsWhenHistoryDisjoint(t *testing.T) {
	r := Tdd(&truth{t: t, exists: true, ahead: 963, disjoint: true})
	if r.OK {
		t.Error("a disjoint-history branch (no common ancestor) must NOT pass as a healthy handoff")
	}
	if !regexp.MustCompile(`(?i)disjoint|common ancestor|merge.base`).MatchString(r.Reason) {
		t.Errorf("reason %q should name the disjoint history / missing common ancestor", r.Reason)
	}
}

// BEH-609: the disjoint failure carries the trapped-work flag, because the state it
// fails on — a worktree, real committed work, and a disjoint root — is exactly the
// case the caller rescues by re-grafting the content diff onto a fresh base rather
// than discarding the run and re-launching the same doomed pipeline. It must NOT be
// set on the ordinary failure shapes (no worktree, nothing committed, or a healthy
// branch that failed for another reason), which would send those to a regraft that
// has nothing to recover.
func TestTddFlagsTrappedWorkOnlyOnADisjointBranchWithCommits(t *testing.T) {
	if !Tdd(&truth{t: t, exists: true, ahead: 3, disjoint: true}).DisjointWorkTrapped {
		t.Error("worktree + committed work + disjoint history is trapped verified work — should be recoverable")
	}
	if Tdd(&truth{t: t, exists: true, ahead: 3}).DisjointWorkTrapped {
		t.Error("a healthy (non-disjoint) branch is not the trapped-work case")
	}
	if Tdd(&truth{t: t, exists: true, ahead: 0, disjoint: true}).DisjointWorkTrapped {
		t.Error("a disjoint branch with no commit has no verified work to regraft")
	}
	if Tdd(&truth{t: t, exists: false, disjoint: true}).DisjointWorkTrapped {
		t.Error("no worktree means nothing was produced to recover")
	}
}

// The disjoint check is ordered after the commits-ahead gate for a reason, and the
// ordering is now observable: a branch with nothing ahead must fail as the plain
// no-handoff case without the disjoint read being spent at all — the read is only
// meaningful once both refs resolve.
func TestTddDoesNotReadDisjointBeforeCommitsAhead(t *testing.T) {
	g := &truth{t: t, exists: true, ahead: 0, disjoint: true}
	Tdd(g)
	for _, read := range g.reads {
		if read == "DisjointHistory" {
			t.Fatalf("reads = %v, want the disjoint read skipped for a branch with nothing ahead", g.reads)
		}
	}
}

// Ground truth for retrospective is the *presence* of the findings dropbox: an
// empty `[]` is a valid "ran, found nothing" (still present → success); an
// absent file means the step never ran and is a failure (DESIGN.md).
func TestRetrospectivePassesWhenDropboxPresent(t *testing.T) {
	r := Retrospective(true, session.Outcome{})
	if !r.OK {
		t.Errorf("expected OK when dropbox present, got %+v", r)
	}
}

func TestRetrospectiveFailsWhenDropboxAbsent(t *testing.T) {
	r := Retrospective(false, session.Outcome{})
	if r.OK {
		t.Error("expected failure when dropbox absent")
	}
	if !regexp.MustCompile(`(?i)out\.json|dropbox|findings`).MatchString(r.Reason) {
		t.Errorf("reason %q does not point at the missing dropbox", r.Reason)
	}
	if !regexp.MustCompile(`(?i)never ran`).MatchString(r.Reason) {
		t.Errorf("a plain missing dropbox should read as 'never ran', got %q", r.Reason)
	}
}

// BEH-536: the retrospective is a long, read-heavy step that hit its wall-clock
// cap (exit 137) mid-investigation — after doing the analysis but before its
// (deferred) write. An absent dropbox caused by a 137 kill must read as the
// distinct "killed before writing — retry" class, NOT the misleading "never ran"
// (which reads as the agent skipping the step). This mirrors the spending-cap
// handling below and Review's OOM branch.
func TestRetrospectiveReportsKilledBeforeWrite(t *testing.T) {
	r := Retrospective(false, session.Outcome{ExitCode: 137})
	if r.OK {
		t.Error("a 137-killed session wrote no dropbox — still a failure")
	}
	if !regexp.MustCompile(`(?i)137|kill`).MatchString(r.Reason) {
		t.Errorf("reason %q should name the kill (exit 137)", r.Reason)
	}
	if !regexp.MustCompile(`(?i)retry`).MatchString(r.Reason) {
		t.Errorf("reason %q should signal a retry, not a permanent failure", r.Reason)
	}
	if regexp.MustCompile(`(?i)never ran`).MatchString(r.Reason) {
		t.Errorf("a 137 kill must NOT use the misleading 'never ran' wording, got %q", r.Reason)
	}
}

// BEH-709: the session exited 0 with is_error=false but did zero real work — the
// pinned CLI's turn-0 no-op, where a `!`+backtick directive in the prompt crashed
// the session before it could write findings. Its exit-0/success shape would
// otherwise fall through to the plain "never ran", masking a genuine crash as the
// agent skipping the step. It must read distinctly — name the turn-0 crash, signal
// a retry (the trigger is nondeterministic), and NOT use the "never ran" wording.
func TestRetrospectiveReportsTurnZeroCrash(t *testing.T) {
	r := Retrospective(false, session.Outcome{TurnZeroNoOp: true})
	if r.OK {
		t.Error("a turn-0 no-op wrote no dropbox — still a failure")
	}
	if !regexp.MustCompile(`(?i)turn-0|crash`).MatchString(r.Reason) {
		t.Errorf("reason %q should name the turn-0 crash", r.Reason)
	}
	if !regexp.MustCompile(`(?i)retry`).MatchString(r.Reason) {
		t.Errorf("reason %q should signal a retry, not a permanent skip", r.Reason)
	}
	if regexp.MustCompile(`(?i)never ran`).MatchString(r.Reason) {
		t.Errorf("a turn-0 crash must NOT use the misleading 'never ran' wording, got %q", r.Reason)
	}
}

// A turn-0 no-op that somehow coexists with a PRESENT dropbox must let the genuine
// output stand: a real out.json is proof the session did work, so dropbox-present
// is checked before the turn-0 branch (BEH-709). Guards the precedence order.
func TestRetrospectivePresentDropboxWinsOverTurnZero(t *testing.T) {
	r := Retrospective(true, session.Outcome{TurnZeroNoOp: true})
	if !r.OK {
		t.Errorf("a present dropbox is genuine output and must stand over the turn-0 flag, got %+v", r)
	}
}

// BEH-553: the retrospective has nothing to work on when its two inputs — the
// feature branch (the diff) and the prior implementation/review transcripts —
// are BOTH absent. Launching the sandbox then can only emit an empty [] that
// masks the misscheduling or manufacture a self-referential finding, so the
// stage skips host-side before paying the cap.
func TestRetrospectivePreconditionsSkipWhenNoInputs(t *testing.T) {
	r := RetrospectivePreconditions(&truth{t: t, branch: false}, false)
	if r.OK {
		t.Error("expected NOT-OK (skip) when neither the branch nor any transcript exists")
	}
	if !regexp.MustCompile(`(?i)branch|transcript|upstream|produced nothing`).MatchString(r.Reason) {
		t.Errorf("reason %q should explain the missing upstream inputs", r.Reason)
	}
}

// A single real input is enough to proceed. The pipeline deliberately runs the
// retrospective even on a FAILED slice ("exactly the run worth mining for
// findings"), and a failed slice routinely has transcripts but no branch (the
// session crashed before creating the worktree) — so transcripts alone must not
// be skipped. Symmetrically a branch alone (a diff with no session logs) is also
// worth a pass. The skip is BOTH-absent, deliberately not either-absent.
func TestRetrospectivePreconditionsProceedWhenOnlyTranscripts(t *testing.T) {
	r := RetrospectivePreconditions(&truth{t: t, branch: false}, true)
	if !r.OK {
		t.Errorf("transcripts present (a mineable failed slice) must proceed, got %+v", r)
	}
}

func TestRetrospectivePreconditionsProceedWhenOnlyBranch(t *testing.T) {
	r := RetrospectivePreconditions(&truth{t: t, branch: true}, false)
	if !r.OK {
		t.Errorf("a feature branch present (a diff to review) must proceed, got %+v", r)
	}
}

func TestRetrospectivePreconditionsProceedWhenBothPresent(t *testing.T) {
	r := RetrospectivePreconditions(&truth{t: t, branch: true}, true)
	if !r.OK {
		t.Errorf("both inputs present must proceed, got %+v", r)
	}
}

// A spending-cap abort that also carries a 137 exit must still report the
// spending-cap class — the more specific, actionable cause (retry after the
// billing window resets, not just re-run now).
func TestRetrospectiveSpendingCapWinsOverExitCode(t *testing.T) {
	r := Retrospective(false, session.Outcome{SpendingCapAbort: true, ExitCode: 137})
	if !regexp.MustCompile(`(?i)spending cap`).MatchString(r.Reason) {
		t.Errorf("spending-cap abort must take precedence over the generic 137 kill, got %q", r.Reason)
	}
}

// BEH-568: a spending-cap abort that coexists with a PRESENT out.json must still
// route to the retry-after-reset class, not be masked into a false "ran, found
// nothing" success. The synthetic cap abort replaces a genuine assistant turn, so
// a present dropbox can only be a stale prior-run file or the early `[]` the skill
// writes before its analysis — never proof the retrospective completed. The two
// signals disagree here; the abort is authoritative, so it must win over the
// dropbox-present check, exactly the disagreement that would otherwise let the
// dropbox silently skip the re-run.
func TestRetrospectiveSpendingCapWinsOverPresentDropbox(t *testing.T) {
	r := Retrospective(true, session.Outcome{SpendingCapAbort: true, ExitCode: 1})
	if r.OK {
		t.Error("a spending-cap abort must not be masked by a present (stale/[]) dropbox — expected a retry, got OK")
	}
	if !regexp.MustCompile(`(?i)spending cap`).MatchString(r.Reason) {
		t.Errorf("reason %q does not name the spending-cap abort", r.Reason)
	}
	if !regexp.MustCompile(`(?i)retry after reset`).MatchString(r.Reason) {
		t.Errorf("reason %q does not signal retry-after-reset", r.Reason)
	}
}

// BEH-494: a spending-cap abort killed the session before it could write the
// dropbox. The reason must be the distinct retry-after-reset class — NOT the
// misleading generic "never ran" (which reads as the agent misbehaving).
func TestRetrospectiveReportsSpendingCapAbort(t *testing.T) {
	r := Retrospective(false, session.Outcome{SpendingCapAbort: true})
	if r.OK {
		t.Error("a spending-cap abort wrote no dropbox — still a failure")
	}
	if !regexp.MustCompile(`(?i)spending cap`).MatchString(r.Reason) {
		t.Errorf("reason %q does not name the spending-cap abort", r.Reason)
	}
	if !regexp.MustCompile(`(?i)retry after reset`).MatchString(r.Reason) {
		t.Errorf("reason %q does not signal retry-after-reset", r.Reason)
	}
	if regexp.MustCompile(`(?i)never ran`).MatchString(r.Reason) {
		t.Errorf("a cap abort must NOT use the misleading 'never ran' wording, got %q", r.Reason)
	}
}

// reviewed is the session outcome of a review that ran to its verdict — the
// self-reported half of the push gate, which only ever narrows what ground truth
// already allows.
var reviewed = session.Outcome{ReviewVerdictEmitted: true}

func TestReviewPushesWhenGatesGreenAndWorktreeClean(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, reviewed)
	if !r.OK {
		t.Errorf("green gates over a clean worktree with a completed review must clear the push gate, got %+v", r)
	}
}

func TestReviewBlocksPushWhenGatesRed(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{ExitCode: 1}, reviewed)
	if r.OK {
		t.Error("gates red must NOT clear the push gate — no branch ships on a failing gate")
	}
	if !regexp.MustCompile(`(?i)gate`).MatchString(r.Reason) {
		t.Errorf("reason %q does not mention the gate result", r.Reason)
	}
}

// #46: a gate the shell could not even run is an environment failure, not a red
// gate. Nothing the diff does changes the gate container's PATH, so reporting it as
// "red" sends the operator hunting for a code regression that is not there.
func TestReviewNamesAnUnrunnableGateAsAnEnvironmentFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gate    session.Outcome
		missing string
	}{
		{
			name:    "exit 127 from the shell",
			gate:    session.Outcome{ExitCode: 127, StderrTail: "bash: line 1: golangci-lint: command not found"},
			missing: "golangci-lint",
		},
		{
			name:    "exit 126, found but not executable",
			gate:    session.Outcome{ExitCode: 126, StderrTail: "bash: line 1: ./scripts/check.sh: Permission denied"},
			missing: "./scripts/check.sh",
		},
		{
			// make reports the recipe's 127 as its own exit 2, so the exit code alone
			// reads as an ordinary red gate.
			name: "make-wrapped tool missing",
			gate: session.Outcome{ExitCode: 2, StderrTail: "go vet ./...\n" +
				"make: golangci-lint: No such file or directory\n" +
				"make: *** [Makefile:12: lint] Error 127"},
			missing: "golangci-lint",
		},
		{
			name: "make-wrapped, recipe shell reports it",
			gate: session.Outcome{ExitCode: 2, StderrTail: "/bin/sh: 1: gofmt: not found\n" +
				"make: *** [Makefile:9: check] Error 127"},
			missing: "gofmt",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Review(&truth{t: t, clean: true}, tc.gate, session.Outcome{})
			if r.OK {
				t.Fatal("a gate that could not run must not clear the push gate")
			}
			if regexp.MustCompile(`gate re-run is red`).MatchString(r.Reason) {
				t.Errorf("reason %q reads as a code regression; an unrunnable gate is environmental", r.Reason)
			}
			if !regexp.MustCompile(`could not execute.*environment, not code`).MatchString(r.Reason) {
				t.Errorf("reason %q should name the environment class", r.Reason)
			}
			if !regexp.MustCompile(regexp.QuoteMeta(tc.missing)).MatchString(r.Reason) {
				t.Errorf("reason %q should name the missing command %q", r.Reason, tc.missing)
			}
		})
	}
}

// A test that fails on a missing fixture also prints "No such file or directory",
// but that is the code under test talking, not the shell failing to run the gate.
// Only the shell's or make's own report about the command it was running counts.
func TestReviewOrdinaryRedGateIsStillRed(t *testing.T) {
	for _, gate := range []session.Outcome{
		{ExitCode: 2, StderrTail: "--- FAIL: TestLoad\nopen testdata/cfg.toml: no such file or directory\nFAIL"},
		{ExitCode: 2, StderrTail: "make: *** [Makefile:12: test] Error 1"},
		{ExitCode: 1},
	} {
		r := Review(&truth{t: t, clean: true}, gate, reviewed)
		if r.Reason != "harness gate re-run is red — not pushing" {
			t.Errorf("gate %+v: reason = %q, want the red-gate reason", gate, r.Reason)
		}
	}
}

// #46 (3): when the review session's own run of the gates passed in its container
// but the host re-run cannot find the tool, the two shells disagree about PATH —
// say so, so nobody re-reviews a diff that was never the problem.
func TestReviewFlagsASessionGateRunnerPathMismatch(t *testing.T) {
	gate := session.Outcome{ExitCode: 127, StderrTail: "bash: line 1: go: command not found"}

	r := Review(&truth{t: t, clean: true}, gate, reviewed)
	if !regexp.MustCompile(`shell/PATH difference between the session and the gate runner`).MatchString(r.Reason) {
		t.Errorf("reason %q should flag the session/gate-runner PATH mismatch", r.Reason)
	}

	r = Review(&truth{t: t, clean: true}, gate, session.Outcome{ExitCode: 137})
	if regexp.MustCompile(`PATH difference`).MatchString(r.Reason) {
		t.Errorf("reason %q claims the session's gate passed, but the session never reached its verdict", r.Reason)
	}
}

func TestCommandUnrunnableIsTheShellsOwnExitCode(t *testing.T) {
	for _, tc := range []struct {
		out     session.Outcome
		missing string
		ok      bool
	}{
		{session.Outcome{ExitCode: 127, StderrTail: "bash: line 3: pnpm: command not found"}, "pnpm", true},
		{session.Outcome{ExitCode: 126}, "", true},
		// Make-wrapped exits 2: for post_create that stays the warn-only class.
		{session.Outcome{ExitCode: 2, StderrTail: "make: pnpm: No such file or directory\nmake: *** [Makefile:1: setup] Error 127"}, "", false},
		{session.Outcome{ExitCode: 1, StderrTail: "ERR_PNPM_FETCH_404"}, "", false},
		{session.Outcome{ExitCode: 137}, "", false},
		{session.Outcome{}, "", false},
	} {
		missing, ok := CommandUnrunnable(tc.out)
		if ok != tc.ok || missing != tc.missing {
			t.Errorf("CommandUnrunnable(%+v) = (%q, %v), want (%q, %v)", tc.out, missing, ok, tc.missing, tc.ok)
		}
	}
}

// A dirty worktree means the gate validated a different tree than would ship, so
// the push is blocked even when the gate is green — the harness ships only what it
// actually verified.
func TestReviewBlocksPushWhenWorktreeDirty(t *testing.T) {
	r := Review(&truth{t: t, clean: false}, session.Outcome{}, reviewed)
	if r.OK {
		t.Error("a dirty worktree must NOT clear the push gate even with green gates")
	}
	if !regexp.MustCompile(`(?i)uncommitted|worktree`).MatchString(r.Reason) {
		t.Errorf("reason %q does not mention the dirty worktree", r.Reason)
	}
}

// BEH-569: a green host-side gate over a clean worktree is NOT sufficient to ship
// a branch — the qualitative seven-lens review must also have produced its verdict.
// A review session killed before emitting "## Review:" (a spending-cap abort / OOM)
// leaves the diff with zero qualitative review; the push must fail closed so the PR
// is never opened on a gate re-run alone (the gate only proves the diff compiles —
// it is not a review).
func TestReviewBlocksPushWhenReviewIncompleteDespiteGreenGate(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{ExitCode: 137})
	if r.OK {
		t.Error("an incomplete qualitative review (no verdict) must NOT clear the push gate even with green gates over a clean worktree")
	}
	if !regexp.MustCompile(`(?i)review|verdict`).MatchString(r.Reason) {
		t.Errorf("reason %q does not name the missing qualitative review/verdict", r.Reason)
	}
}

// BEH-580: a review that emitted its verdict but declared "Disposition: blocked" —
// an unresolved Blocker/Important finding it could not autonomously resolve — must
// NOT push, even with green gates over a clean worktree and a completed review. The
// autonomous pipeline has no human to answer the approval prompt, so an open finding
// would otherwise reach the PR unaddressed (the BEH-439 leak). Fail closed and keep
// the worktree for a human decision.
func TestReviewBlocksPushWhenReviewVerdictBlocked(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{ReviewVerdictEmitted: true, ReviewBlocked: true})
	if r.OK {
		t.Error("a blocked review disposition must NOT clear the push gate even with green gates, a clean worktree, and a completed review")
	}
	if !r.ReviewComplete {
		t.Error("a blocked review still RAN its lenses — it must read as complete, a distinct signal from the push verdict")
	}
	if !regexp.MustCompile(`(?i)blocked|unresolved|human`).MatchString(r.Reason) {
		t.Errorf("reason %q does not name the blocked/unresolved finding", r.Reason)
	}
}

// BEH-603: a branch whose committed tip makes ZERO net change against origin/main
// (an empty `git diff origin/main` — the empty-commit branch BEH-365 produced) must
// NOT be pushed as a PR. The agents correctly concluded the ticket should be closed
// as a duplicate/superseded rather than ship an empty commit, but the harness had no
// terminal state for that, so it pushed PR #642. A clean worktree + green gate + a
// completed review over a zero-net-diff branch is the recommend-close disposition:
// not a push, not a plain failure, but a handoff for a human to close the ticket.
func TestReviewRecommendsCloseWhenDiffEmpty(t *testing.T) {
	r := Review(&truth{t: t, clean: true, diffEmpty: true}, session.Outcome{}, reviewed)
	if r.OK {
		t.Error("a zero-net-diff branch must NOT clear the push gate — there is nothing to ship")
	}
	if !r.RecommendClose {
		t.Error("a clean, gate-green, reviewed branch with an empty diff must be the recommend-close disposition")
	}
	if !regexp.MustCompile(`(?i)close|duplicate|empty|no.*change|nothing to ship`).MatchString(r.Reason) {
		t.Errorf("reason %q should explain the empty diff / recommend-close", r.Reason)
	}
}

// A dirty worktree takes precedence over the empty-diff check: the committed tip may
// be empty only because the real change is still UNCOMMITTED (the review-left-edits
// recovery path). Recommend-close must never fire on a dirty tree — that would
// strand uncommitted work and wrongly advise closing a live ticket. The ordering is
// observable in the reads: a dirty tree settles the verdict before the empty-diff
// read is spent at all.
func TestReviewDoesNotRecommendCloseWhenWorktreeDirty(t *testing.T) {
	g := &truth{t: t, clean: false, diffEmpty: true}
	r := Review(g, session.Outcome{}, reviewed)
	if r.RecommendClose {
		t.Error("an empty committed diff with a DIRTY worktree must not recommend close — the real change may be uncommitted")
	}
	if r.OK {
		t.Error("a dirty worktree must still block the push")
	}
}

// A non-empty diff is the normal ship path — recommend-close must stay off so the
// branch pushes as usual.
func TestReviewDoesNotRecommendCloseWhenDiffPresent(t *testing.T) {
	r := Review(&truth{t: t, clean: true, diffEmpty: false}, session.Outcome{}, reviewed)
	if r.RecommendClose {
		t.Error("a branch with a real diff must not be flagged recommend-close")
	}
	if !r.OK {
		t.Errorf("a clean, gate-green, reviewed branch with a real diff must clear the push gate, got %+v", r)
	}
}

// BEH-680: the pre-rebase empty-diff gate (BEH-603) runs before the pre-push rebase,
// so it cannot see a branch that collapses to zero net change DURING the replay — a
// sibling PR landed the same fix, or a conflict-resolution session skipped a
// now-empty commit, leaving the branch identical to origin/main. Pushing then and
// running `gh pr create` hard-fails with "No commits between main and feat/…". After
// the rebase, a re-check of the branch's emptiness must route to the same
// recommend-close disposition rather than push + open a PR that has nothing to open.
func TestPostRebasePushRecommendsCloseWhenBranchCollapsedToEmpty(t *testing.T) {
	r := PostRebasePush(&truth{t: t, diffEmpty: true})
	if r.OK {
		t.Error("a branch the rebase collapsed to zero net diff must NOT clear the push gate — there is nothing to open a PR for")
	}
	if !r.RecommendClose {
		t.Error("a branch that became empty during the pre-push rebase must be the recommend-close disposition, not a push")
	}
	if !regexp.MustCompile(`(?i)close|empty|no.*change|nothing to (ship|open)|zero`).MatchString(r.Reason) {
		t.Errorf("reason %q should explain the post-rebase empty diff / recommend-close", r.Reason)
	}
}

// The normal path: the rebase replayed the branch and it still carries a real diff,
// so the push proceeds — recommend-close must stay off.
func TestPostRebasePushClearsWhenDiffPresent(t *testing.T) {
	r := PostRebasePush(&truth{t: t, diffEmpty: false})
	if r.RecommendClose {
		t.Error("a branch that still has a real diff after the rebase must not be flagged recommend-close")
	}
	if !r.OK {
		t.Errorf("a non-empty branch must clear the post-rebase push gate, got %+v", r)
	}
}

// BEH-525: completeness of the qualitative review is independent of the push gate,
// which is why Review reports it separately. When the review session emitted its
// verdict (the "## Review:" report), the seven-lens pass ran — complete, regardless
// of how the container exited.
func TestReviewReportsCompleteWhenVerdictEmitted(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{ExitCode: 137, ReviewVerdictEmitted: true})
	if !r.ReviewComplete {
		t.Errorf("a verdict-emitting session is a complete review whatever the exit code, got %+v", r)
	}
}

// The BEH-499 scenario: the review session was OOM-killed (exit 137) mid-gate
// before reaching the report. The host-side gate re-run may still be green, but
// the qualitative review never ran — it must be flagged incomplete, naming the OOM
// so a log reader isn't misled into thinking the green gate was a full review.
func TestReviewFlagsOomBeforeVerdict(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{ExitCode: 137})
	if r.ReviewComplete {
		t.Error("an OOM before the verdict is NOT a complete review")
	}
	if !regexp.MustCompile(`(?i)137|oom`).MatchString(r.ReviewCompleteReason) {
		t.Errorf("reason %q does not name the OOM/exit-137 cause", r.ReviewCompleteReason)
	}
	if !regexp.MustCompile(`(?i)incomplete`).MatchString(r.ReviewCompleteReason) {
		t.Errorf("reason %q does not flag the review as incomplete", r.ReviewCompleteReason)
	}
}

// Any other end before the verdict (a non-OOM crash, or even a clean exit that
// never produced the report) is still an incomplete review — the report is the
// only proof the lenses ran. The exit code is named so the cause is traceable, but
// it must NOT be mislabelled as an OOM when it isn't.
func TestReviewFlagsNonOomEndBeforeVerdict(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{ExitCode: 1})
	if r.ReviewComplete {
		t.Error("ending before the verdict is not a complete review, whatever the exit code")
	}
	if !regexp.MustCompile(`(?i)incomplete`).MatchString(r.ReviewCompleteReason) {
		t.Errorf("reason %q does not flag the review as incomplete", r.ReviewCompleteReason)
	}
	if regexp.MustCompile(`(?i)137|oom`).MatchString(r.ReviewCompleteReason) {
		t.Errorf("a non-137 exit must not be labelled an OOM, got %q", r.ReviewCompleteReason)
	}
}

// BEH-624: the cheapest incompleteness class to recover. The review session exited
// cleanly (code 0) one turn short of its verdict, the worktree is clean, and the
// harness's own host-side gate is green — the diff is byte-identical and already
// verified, the review just needs its last few turns to print the verdict. That is
// eligible for a bounded in-stage re-launch over the same worktree, not a fall-
// through to fail-closed.
//
// The retry rides on the same Result as the push verdict, so the caller's re-launch
// loop and its eventual push decision can never be computed from different state —
// the drift the loop had when it re-evaluated a separate predicate against state its
// own body had just mutated.
func TestReviewRetriesOnCleanExitOverAGreenGate(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{})
	if !r.Retry {
		t.Errorf("a clean-exit, gate-green, clean-tree review without a verdict should be retried, got %+v", r)
	}
}

// A review that already emitted its verdict is complete — there is nothing to
// re-launch, regardless of the other inputs.
func TestReviewDoesNotRetryWhenVerdictEmitted(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, reviewed)
	if r.Retry {
		t.Errorf("a review that already produced a verdict must not be re-launched, got %+v", r)
	}
}

// An OOM (exit 137) before the verdict is the killed-before-verdict class the
// completeness report already names — NOT the cheap clean-exit retry this targets. A
// re-launch over a memory-pressured host is not the byte-identical recovery here.
func TestReviewDoesNotRetryOnOomExit(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{ExitCode: 137})
	if r.Retry {
		t.Errorf("an OOM (137) before the verdict is not the clean-exit retry class, got %+v", r)
	}
}

// A spending-cap abort is its own retry-after-reset class — the session is killed
// before doing any work, so an in-stage re-launch would just burn the same cap.
func TestReviewDoesNotRetryOnSpendingCapAbort(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, session.Outcome{SpendingCapAbort: true})
	if r.Retry {
		t.Errorf("a spending-cap abort defers until the cap resets, never an in-stage re-launch, got %+v", r)
	}
}

// A dirty worktree means the gate validated a different tree than would ship, so the
// diff is not the proven-good artifact the cheap retry assumes. Fall through.
func TestReviewDoesNotRetryWhenWorktreeDirty(t *testing.T) {
	r := Review(&truth{t: t, clean: false}, session.Outcome{}, session.Outcome{})
	if r.Retry {
		t.Errorf("a dirty worktree is not the proven-good diff this retry assumes, got %+v", r)
	}
}

// Red gates mean the diff itself is broken — re-running the review cannot make it
// shippable, so it must fall through to fail-closed rather than re-launch.
func TestReviewDoesNotRetryWhenGatesRed(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{ExitCode: 1}, session.Outcome{})
	if r.Retry {
		t.Errorf("a red gate means the diff is broken — re-running the review can't fix it, got %+v", r)
	}
}

// #486: the host lost DNS mid-review. The CLI spent its api_retry budget and
// exited 1 on an API transport error, over a clean worktree whose host gate is
// green. That is infrastructure, not a review that failed, so it is the same
// cheap re-launch over a verified diff as BEH-624's clean exit, and the
// completeness report names the API as the cause.
func TestReviewRetriesAnAPITransportErrorOverAGreenGate(t *testing.T) {
	out := session.Outcome{ExitCode: 1, APITransportError: true}
	r := Review(&truth{t: t, clean: true}, session.Outcome{}, out)
	if !r.Retry {
		t.Errorf("a review the API transport cut short over a green gate should be re-launched, got %+v", r)
	}
	if !regexp.MustCompile(`(?i)API`).MatchString(r.ReviewCompleteReason) {
		t.Errorf("reason %q does not name the API transport error", r.ReviewCompleteReason)
	}
	for name, c := range map[string]struct {
		clean bool
		gate  session.Outcome
		out   session.Outcome
	}{
		"dirty tree":      {false, session.Outcome{}, out},
		"red gate":        {true, session.Outcome{ExitCode: 1}, out},
		"spending cap":    {true, session.Outcome{}, session.Outcome{ExitCode: 1, APITransportError: true, SpendingCapAbort: true}},
		"other exit 1":    {true, session.Outcome{}, session.Outcome{ExitCode: 1}},
		"verdict emitted": {true, session.Outcome{}, session.Outcome{ExitCode: 1, APITransportError: true, ReviewVerdictEmitted: true}},
	} {
		if r := Review(&truth{t: t, clean: c.clean}, c.gate, c.out); r.Retry {
			t.Errorf("%s: must not be re-launched, got %+v", name, r)
		}
	}
}

// #111/#400: a red gate over a clean tree is re-launched once, whether it is over
// the review's own commit or the handoff; a dirty tree or a blocked verdict is
// not, since neither would ship however the gate turns out.
func TestReviewGateRetryOnlyForARedGateOverACleanTree(t *testing.T) {
	red := session.Outcome{ExitCode: 1}
	cases := []struct {
		name      string
		gate, out session.Outcome
		clean     bool
		want      bool
	}{
		{"red over a clean tree", red, reviewed, true, true},
		{"green gate", session.Outcome{}, reviewed, true, false},
		{"dirty tree", red, reviewed, false, false},
		{"blocked verdict", red, session.Outcome{ReviewVerdictEmitted: true, ReviewBlocked: true}, true, false},
		// #507: a gate whose container never started is no red a session can fix.
		{"docker could not start the gate", session.Outcome{ExitCode: 125, DockerReason: "Unable to find image 'proj:branch-3c1f0a9e2b7d' locally"}, reviewed, true, false},
		{"branch image failed to build", session.Outcome{ExitCode: 125, ImageFailed: true}, reviewed, true, false},
	}
	for _, c := range cases {
		if got := ReviewGateRetry(c.gate, c.out, c.clean); got != c.want {
			t.Errorf("%s: ReviewGateRetry = %v, want %v", c.name, got, c.want)
		}
	}
}

// BEH-581: after a sandboxed pre-push conflict-resolution session, RebaseResolution
// decides whether the branch is cleanly rebased and ready to re-gate + push —
// judged entirely on git ground truth (session exit, worktree clean, branch
// actually rebased), never the agent's say-so.
func TestRebaseResolutionPassesWhenResolvedRebasedAndClean(t *testing.T) {
	r := RebaseResolution(&truth{t: t, clean: true, rebased: true}, session.Outcome{})
	if !r.OK {
		t.Fatalf("a clean session that rebased onto base with a clean worktree should pass: %q", r.Reason)
	}
	if r.SpendingCapAbort {
		t.Error("a normal pass must not be flagged a spending-cap abort")
	}
}

// A spending-cap abort is its own retry-after-reset class: it took no real action,
// so it must NOT be reported as a content conflict (no tracker breadcrumb) — just
// deferred. It takes precedence over everything else, since a capped session never
// resolved anything regardless of the worktree's incidental state — which is now
// observable: it settles the verdict before any git read is spent.
func TestRebaseResolutionSpendingCapTakesPrecedence(t *testing.T) {
	g := &truth{t: t, clean: true, rebased: false}
	r := RebaseResolution(g, session.Outcome{ExitCode: 1, SpendingCapAbort: true})
	if r.OK {
		t.Fatal("a spending-cap abort did not resolve the conflict — must not pass")
	}
	if !r.SpendingCapAbort {
		t.Fatal("a spending-cap abort must be flagged so the caller defers (no breadcrumb)")
	}
	if len(g.reads) != 0 {
		t.Errorf("reads = %v, want a capped session decided without spending a git read", g.reads)
	}
	if !regexp.MustCompile(`(?i)cap|retry`).MatchString(r.Reason) {
		t.Errorf("reason %q should name the retry-after-reset class", r.Reason)
	}
}

func TestRebaseResolutionFailsOnNonZeroSessionExit(t *testing.T) {
	r := RebaseResolution(&truth{t: t, clean: true, rebased: true}, session.Outcome{ExitCode: 2})
	if r.OK {
		t.Fatal("a non-zero session exit means the resolution session failed — must not pass")
	}
	if r.SpendingCapAbort {
		t.Error("a plain non-zero exit is not a spending-cap abort")
	}
	if !regexp.MustCompile(`2`).MatchString(r.Reason) {
		t.Errorf("reason %q should carry the exit code", r.Reason)
	}
}

// The session ended clean but left the worktree dirty (unresolved/uncommitted
// conflict): the rebase did not cleanly complete. The dirty signal is reported
// even though the branch is also not rebased — dirty is the more actionable cause.
func TestRebaseResolutionFailsWhenWorktreeDirty(t *testing.T) {
	r := RebaseResolution(&truth{t: t, clean: false, rebased: false}, session.Outcome{})
	if r.OK {
		t.Fatal("a dirty worktree means the rebase did not cleanly complete — must not pass")
	}
	if !regexp.MustCompile(`(?i)dirty|uncommitted|unresolved`).MatchString(r.Reason) {
		t.Errorf("reason %q should name the dirty/unresolved worktree", r.Reason)
	}
}

// The session left a CLEAN worktree but on the original stale tip — it aborted the
// rebase rather than resolving it. A clean worktree alone would wave this through, so
// the not-rebased guard is what stops the harness pushing a stale-base branch.
func TestRebaseResolutionFailsWhenNotRebased(t *testing.T) {
	r := RebaseResolution(&truth{t: t, clean: true, rebased: false}, session.Outcome{})
	if r.OK {
		t.Fatal("a clean worktree still on the stale base did not rebase — must not pass")
	}
	if !regexp.MustCompile(`(?i)rebas|abort|stale|base`).MatchString(r.Reason) {
		t.Errorf("reason %q should explain the branch was not rebased onto base", r.Reason)
	}
}

// #501, replayed: the rebasefix session resolved and committed cleanly, then
// ended its turn while its test of the resolution ran in the background, and the
// CLI killed the run as the session exited 0. The resolution is still accepted,
// since the host re-gates it before any push, but it is unverified, not
// "conflict resolved", and the reason names the run that was lost.
func TestRebaseResolutionWhoseTestRunWasKilledIsUnverified(t *testing.T) {
	out := session.Outcome{LostBackground: []string{"go test ./internal/fix/ ./internal/prloop/"}}
	r := RebaseResolution(&truth{t: t, clean: true, rebased: true}, out)
	if !r.OK || !r.Unverified {
		t.Fatalf("want an accepted, unverified resolution, got %+v", r)
	}
	if strings.Contains(r.Reason, "conflict resolved") || !strings.Contains(r.Reason, "unverified") || !strings.Contains(r.Reason, "go test ./internal/fix/ ./internal/prloop/") {
		t.Errorf("reason %q must call the resolution unverified and name the lost run", r.Reason)
	}

	if clean := RebaseResolution(&truth{t: t, clean: true, rebased: true}, session.Outcome{}); clean.Unverified {
		t.Errorf("a session that lost no run is not unverified, got %+v", clean)
	}
}

// #507: a host gate docker never started withholds the push as infra, and the
// reason never reads as a red gate.
func TestReviewSaysAGateThatNeverStartedIsNoVerdict(t *testing.T) {
	r := Review(&truth{t: t, clean: true}, session.Outcome{ExitCode: 125, DockerReason: "Unable to find image 'proj:branch-3c1f0a9e2b7d' locally"}, reviewed)
	if r.OK {
		t.Fatal("a gate that never started authorises no push")
	}
	if !strings.Contains(r.Reason, "never started") || strings.Contains(r.Reason, "is red") {
		t.Errorf("Reason = %q, want it to say the gate never started", r.Reason)
	}
}
