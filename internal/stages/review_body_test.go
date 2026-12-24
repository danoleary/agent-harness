package stages

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/ci"
	"github.com/danoleary/agent-harness/internal/config"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/session"
)

// These tests reach the review stage's body — 541 lines with 14 exit paths, six
// inline closures and the BEH-624 fixed-point loop, none of which was reachable
// from a test before the hostio.Host seam. verify.Review and
// verify.ReviewVerdictRetry were always 100%-covered pure predicates; what was
// untested was the composition that fills them and acts on the verdict.
//
// Each test starts from handedOff — a real repo whose worktree carries one
// committed handoff — and drives the git half through it: a sibling's merge that
// makes the replay conflict or collapse, a session that leaves edits uncommitted
// or resolves the conflict for real.

func shellLabels(runs []hostio.ShellRun) []string {
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = r.Label
	}
	return out
}

// called reports whether the host saw exactly the call name.
func called(h *hostio.Fake, name string) bool {
	for _, c := range h.Calls {
		if c == name {
			return true
		}
	}
	return false
}

// assertNothingPushed fails when the branch reached origin or a push was even
// attempted.
func assertNothingPushed(t *testing.T, h *hostio.Fake, repo *gittest.Repo) {
	t.Helper()
	if called(h, "push") || called(h, "push-force") || repo.OnOrigin(h.Worktree().Branch()) != "" {
		t.Errorf("nothing may be pushed; calls = %v", h.Calls)
	}
}

// resolvesConflicts is a host whose review sessions reach their verdict and whose
// conflict-resolution session really resolves the conflict.
func resolvesConflicts(h *hostio.Fake, repo *gittest.Repo) {
	h.AgentFn = func(_ int, run hostio.AgentRun) session.Outcome {
		if run.Label == "rebasefix" {
			repo.Resolve(h.Worktree())
			return session.Outcome{}
		}
		return session.Outcome{ReviewVerdictEmitted: true}
	}
}

// The full green path: prep the worktree, run the cold review, re-run the gates
// host-side, rebase, force-push, open the PR.
func TestReviewGreenPathPushesAndOpensThePR(t *testing.T) {
	h, repo := handedOff(t, "PROJ-1")
	repo.Merge("other.txt", "unrelated\n", "a sibling merged")
	log := stageLog(t, "PROJ-1")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-1"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a green gate over a clean, reviewed worktree ships, got %+v", res)
	}
	if got := shellLabels(h.Shells); len(got) != 2 || got[0] != prepStep || got[1] != gateStep+"-check" {
		t.Errorf("shell runs = %v, want the prep container then one container per declared gate (BEH-634)", got)
	}
	for _, want := range []string{"push-force", "create-pr PROJ-1: a ticket"} {
		if !called(h, want) {
			t.Errorf("calls = %v, want %q in the ship sequence", h.Calls, want)
		}
	}
	if called(h, "push") {
		t.Error("the pre-push must be force-with-lease — the unconditional rebase rewrote every SHA")
	}
	wt := h.Worktree()
	if tip, _ := wt.HeadSHA(); !wt.IsRebasedOnto(gitpkg.BaseRef) || repo.OnOrigin(wt.Branch()) != tip {
		t.Error("the branch must be rebased onto the latest main, and that tip pushed")
	}
}

// The gate's exit code is the ONLY thing that authorises a push. A red gate keeps
// the worktree, pushes nothing, and names the failing gate so it is diagnosable.
func TestReviewRedGateWithholdsThePushAndNamesTheGate(t *testing.T) {
	h, repo := handedOff(t, "PROJ-2")
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{ExitCode: 2}
		}
		return session.Outcome{}
	}
	log := stageLog(t, "PROJ-2")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-2"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("a red gate ships nothing, got %+v", res)
	}
	assertNothingPushed(t, h, repo)
	if !strings.Contains(narration(t, log), `[gate \"check\"]`) {
		t.Errorf("the failing gate must be named (BEH-634); run.jsonl = %s", narration(t, log))
	}
}

// #472: a host gate the kernel killed on its run and its re-run ships nothing, and
// the stage's verdict line says the gate was killed twice rather than reading as a
// plain red gate.
func TestReviewRedGateKilledTwiceSaysInfraInItsVerdict(t *testing.T) {
	h, repo := handedOff(t, "PROJ-2")
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
		}
		return session.Outcome{}
	}
	log := stageLog(t, "PROJ-2")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-2"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("a gate killed twice ships nothing, got %+v", res)
	}
	assertNothingPushed(t, h, repo)
	if got := narration(t, log); !strings.Contains(got, `[gate \"check\"] — infra: gate killed twice (likely OOM), not a test failure`) {
		t.Errorf("the verdict line must name the double kill; run.jsonl = %s", got)
	}
}

// BEH-687: a docs-only diff feeds none of the gates, so the heavy host re-run
// validates nothing a prose edit could break — it is skipped and treated as green.
func TestReviewSkipsTheHostGateForADocsOnlyDiff(t *testing.T) {
	h, repo := fresh(t, "PROJ-3")
	wt := h.Worktree()
	if err := wt.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	repo.Commit(wt, "docs/guide.md", "how to\n", "docs: explain the thing")
	cfg := stageCfg()
	cfg.DocsOnlyExcludedRoots = []string{"internal", "cmd"}

	res := Review(h, cfg, stageLog(t, "PROJ-3"), Args{Identifier: "PROJ-3"})

	if !res.OK {
		t.Fatalf("a docs-only diff still ships, got %+v", res)
	}
	for _, label := range shellLabels(h.Shells) {
		if strings.HasPrefix(label, gateStep) {
			t.Errorf("no gate container may run for a docs-only diff (BEH-687), got %v", shellLabels(h.Shells))
		}
	}
}

// BEH-624: a review that exits cleanly one turn short of its verdict, over a clean
// worktree the host gate already proved green, is re-launched in-stage — and the
// gate is re-run after it, because the re-launch may have committed fixes. This is
// the fixed-point loop whose condition re-evaluates the (tested) predicate against
// state the body just mutated; the predicate was covered, the loop was not.
func TestReviewRelaunchesASessionThatStoppedShortOfItsVerdict(t *testing.T) {
	h, _ := handedOff(t, "PROJ-4")
	h.AgentFn = func(call int, _ hostio.AgentRun) session.Outcome {
		// The first session stops short; the re-launch reaches its verdict.
		return session.Outcome{ReviewVerdictEmitted: call > 1}
	}

	res := Review(h, stageCfg(), stageLog(t, "PROJ-4"), Args{Identifier: "PROJ-4"})

	if !res.OK {
		t.Fatalf("the re-launch reached its verdict over a verified diff, so it ships; got %+v", res)
	}
	want := []string{reviewSession, reviewSession + "-retry2"}
	if got := labels(h.Agents); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("agent runs = %v, want the review re-launched once under a distinct label %v (BEH-624)", got, want)
	}
	if got := shellLabels(h.Shells); len(got) != 3 || got[2] != gateStep+"-retry2-check" {
		t.Errorf("shell runs = %v, want the gate re-run after the re-launch under its own label", got)
	}
}

// The re-launch is bounded: a session that never reaches its verdict falls through
// to fail-closed rather than spinning.
func TestReviewVerdictRelaunchIsBounded(t *testing.T) {
	h, _ := handedOff(t, "PROJ-5")
	h.AgentOutcome = session.Outcome{} // never emits a verdict

	res := Review(h, stageCfg(), stageLog(t, "PROJ-5"), Args{Identifier: "PROJ-5"})

	if res.OK {
		t.Fatal("an unreviewed diff must fail the push closed (BEH-569)")
	}
	if got := labels(h.Agents); len(got) != reviewVerdictMaxAttempts {
		t.Errorf("agent runs = %v, want exactly %d (BEH-624 bound)", got, reviewVerdictMaxAttempts)
	}
}

// BEH-580: a verdict that declared a blocked disposition found a Blocker the
// autonomous reviewer could not resolve. There is no human to approve it, so the
// push fails closed rather than shipping the finding to a PR unaddressed.
func TestReviewBlockedVerdictFailsThePushClosed(t *testing.T) {
	h, _ := handedOff(t, "PROJ-6")
	h.AgentOutcome = session.Outcome{ReviewVerdictEmitted: true, ReviewBlocked: true}
	log := stageLog(t, "PROJ-6")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-6"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("a blocked verdict ships nothing, got %+v", res)
	}
	if !strings.Contains(narration(t, log), "BEH-580") {
		t.Errorf("the blocked disposition must be narrated; run.jsonl = %s", narration(t, log))
	}
}

// #308: a verdict whose findings quote the blocked Disposition form above a clear
// terminal line is clear, and the run log says it read the terminal line over the
// quoted block, so an operator does not mistake it for a refused push or a
// silent one.
func TestReviewNarratesAVerdictThatQuotesABlock(t *testing.T) {
	h, _ := handedOff(t, "PROJ-308")
	h.AgentOutcome = session.Outcome{ReviewVerdictEmitted: true, ReviewQuotedBlocked: true, ReviewDisposition: "Disposition: clear — all findings resolved"}
	log := stageLog(t, "PROJ-308")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-308"})

	got := narration(t, log)
	if !res.OK || !strings.Contains(got, "review verdict contradicts itself") {
		t.Errorf("a clear verdict that quotes a block ships and says so, got %+v; run.jsonl = %s", res, got)
	}
	if strings.Contains(got, "BEH-580") {
		t.Errorf("a clear terminal Disposition must not be narrated as blocked; run.jsonl = %s", got)
	}
}

// BEH-603: a clean branch whose committed tip makes zero net change against
// origin/main — here because a sibling landed the same fix — is not a push and not
// a retryable failure: it is the recommend-close disposition, and the worktree is
// kept as the audit artifact.
func TestReviewEmptyDiffRecommendsClose(t *testing.T) {
	h, repo := handedOff(t, "PROJ-7")
	repo.Supersede("proj-7")
	log := stageLog(t, "PROJ-7")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-7"})

	if res.OK || res.Disposition != RecommendClose {
		t.Fatalf("a zero-net-diff branch recommends close, got %+v", res)
	}
	if !strings.Contains(narration(t, log), "BEH-603") {
		t.Errorf("the pre-rebase empty-diff check must be what caught it; run.jsonl = %s", narration(t, log))
	}
	assertNothingPushed(t, h, repo)
	if !h.Worktree().Exists() {
		t.Error("the worktree is kept as the audit artifact")
	}
}

// BEH-680: the rebase can collapse the branch to zero net change AFTER the
// pre-rebase check passed — a sibling PR landed the same fix and main moved on, so
// the pre-rebase diff is not empty but the replay drops the now-empty commit.
// Pushing then would hard-fail `gh pr create` with "No commits between …", so it
// routes to the same recommend-close disposition.
func TestReviewPostRebaseEmptyDiffRecommendsClose(t *testing.T) {
	h, repo := handedOff(t, "PROJ-8")
	repo.Supersede("proj-8")
	repo.Merge("other.txt", "unrelated\n", "main moved on")
	log := stageLog(t, "PROJ-8")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-8"})

	if res.OK || res.Disposition != RecommendClose {
		t.Fatalf("a branch the rebase collapsed to nothing recommends close (BEH-680), got %+v", res)
	}
	if !strings.Contains(narration(t, log), "rebase collapsed the branch") {
		t.Errorf("the post-rebase collapse check must be what caught it; run.jsonl = %s", narration(t, log))
	}
	assertNothingPushed(t, h, repo)
}

// The precondition: without a worktree there is nothing to review, and the stage
// says which command to run first rather than burning a session.
func TestReviewWithoutAWorktreeIsACleanRefusal(t *testing.T) {
	h, _ := fresh(t, "PROJ-9")
	log := stageLog(t, "PROJ-9")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-9"})

	if res.OK || res.Err != nil {
		t.Fatalf("a missing worktree is a plain not-OK, got %+v", res)
	}
	if len(h.Agents) != 0 {
		t.Errorf("no session may launch without a worktree, got %v", labels(h.Agents))
	}
	if !strings.Contains(narration(t, log), "run `implementation PROJ-9` first") {
		t.Errorf("the refusal must name the command to run first; run.jsonl = %s", narration(t, log))
	}
}

// BEH-581: a genuine pre-push content conflict no longer dead-ends. A bounded
// sandboxed conflict-resolution session runs over the worktree, the host gate is
// re-run over the rewritten tree, and only then does the branch push.
func TestReviewResolvesAPrePushConflictThenRegatesAndPushes(t *testing.T) {
	h, repo := handedOff(t, "PROJ-10")
	repo.Conflict("proj-10")
	resolvesConflicts(h, repo)
	log := stageLog(t, "PROJ-10")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-10"})

	if !res.OK {
		t.Fatalf("a cleanly resolved, re-gated conflict ships, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 || got[1] != "rebasefix" {
		t.Fatalf("agent runs = %v, want a conflict-resolution session after the review (BEH-581)", got)
	}
	if got := shellLabels(h.Shells); len(got) != 3 || got[2] != gateStep+"-postrebase-check" {
		t.Errorf("shell runs = %v, want the gate re-run over the resolved tree before the push", got)
	}
	if wt := h.Worktree(); !wt.IsRebasedOnto(gitpkg.BaseRef) || repo.OnOrigin(wt.Branch()) == "" {
		t.Error("the resolved branch must sit on origin/main and reach origin")
	}
	if len(h.PRBodies) != 1 || !strings.Contains(h.PRBodies[0], "`proj-10.txt`") {
		t.Errorf("PR bodies = %q, want the conflicted file named as resolved after review (#114)", h.PRBodies)
	}
	if got := narration(t, log); !strings.Contains(got, "proj-10.txt") || !strings.Contains(got, "CONFLICT") {
		t.Errorf("run.jsonl must name the unmerged file and keep git's conflict report (#164); got %s", got)
	}
}

// #509, replayed: the run loaded its gates, check and storybook, and the branch
// passed both. Its pre-push rebase then met a main that had removed the
// storybook gate and deleted its script. The re-gate over the rebased branch runs
// origin/main's gates as they are now, so the removed gate does not run, cannot
// exit 127, and the reviewed branch ships.
func TestReviewRegatesARebasedBranchWithTheGatesOriginMainHasNow(t *testing.T) {
	h, repo := handedOff(t, "PROJ-509")
	cfg := stageCfg()
	cfg.ProjectPath = repo.Dir
	cfg.Gates = []config.Gate{{Name: "check", Command: "pnpm run check"}, {Name: "storybook", Command: "scripts/check-storybook.sh"}}
	repo.Merge(".agent-harness/config.toml", "image = \"consumer:latest\"\n\n[tracker]\nkind = \"github\"\nrepo = \"acme/consumer\"\nready_label = \"ready\"\nblocked_label = \"blocked\"\n\n[[gates]]\nname = \"check\"\ncommand = \"pnpm run check\"\n", "retire the storybook gate")
	repo.Conflict("proj-509")
	resolvesConflicts(h, repo)
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if s.Label == gateStep+"-postrebase-storybook" {
			return session.Outcome{ExitCode: 127, StderrTail: "bash: line 1: scripts/check-storybook.sh: No such file or directory"}
		}
		return session.Outcome{}
	}
	log := stageLog(t, "PROJ-509")

	res := Review(h, cfg, log, Args{Identifier: "PROJ-509"})

	if !res.OK {
		t.Fatalf("a rebased branch green on origin/main's gates ships, got %+v", res)
	}
	for _, l := range shellLabels(h.Shells) {
		if l == gateStep+"-postrebase-storybook" {
			t.Errorf("shell runs = %v: the re-gate ran the gate origin/main removed", shellLabels(h.Shells))
		}
	}
}

// #472: the re-gate over a resolved conflict was SIGKILLed on its run and on its
// re-run. Nothing ships, and the tracker breadcrumb says the gate was killed
// twice, likely for memory, rather than that the rebased branch failed its gate.
func TestReviewSaysAPostRebaseGateKilledTwiceIsInfra(t *testing.T) {
	h, repo := handedOff(t, "PROJ-10")
	repo.Conflict("proj-10")
	resolvesConflicts(h, repo)
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.Contains(s.Label, "postrebase") {
			return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
		}
		return session.Outcome{}
	}

	res := Review(h, stageCfg(), stageLog(t, "PROJ-10"), Args{Identifier: "PROJ-10"})

	if res.OK {
		t.Fatalf("a re-gate killed twice ships nothing, got %+v", res)
	}
	if len(h.Trk.Comments) != 1 || !strings.Contains(h.Trk.Comments[0], "killed twice (likely OOM)") || strings.Contains(h.Trk.Comments[0], "gate re-run failed") {
		t.Errorf("comments = %v, want one naming the double kill, not a failed gate", h.Trk.Comments)
	}
	assertNothingPushed(t, h, repo)
}

// replayFailsWithNoConflict is the #164 branch: two commits cut from origin/main,
// which has not moved, with a host-side failure in the way of the replay's second
// pick for the next times replays. The cherry-pick commits the first pick and stops
// on the second with no pick in progress and nothing unmerged.
func replayFailsWithNoConflict(t *testing.T, key string, times int) (*hostio.Fake, *gittest.Repo, string) {
	t.Helper()
	h, repo := handedOff(t, key)
	repo.Commit(h.Worktree(), "second.txt", "more\n", "the second commit")
	tip, _ := h.Worktree().HeadSHA()
	repo.InTheWayOfReplay(h.Worktree(), "second.txt", times)
	return h, repo, tip
}

// #164, replayed: the pre-push replay stopped on the second commit with no pick in
// progress. That is a git failure, not a content conflict, so no conflict-resolution
// session is launched: the replay is run once more, applies, and the branch ships,
// with git's account of the first failure in run.jsonl.
func TestReviewRetriesAReplayThatFailedWithNoConflictInsteadOfResolvingIt(t *testing.T) {
	h, repo, _ := replayFailsWithNoConflict(t, "PROJ-17", 1)
	log := stageLog(t, "PROJ-17")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-17"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a replay that applies on its retry ships, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 1 {
		t.Errorf("agent runs = %v, want no conflict-resolution session: nothing was unmerged", got)
	}
	if got := shellLabels(h.Shells); len(got) != 2 {
		t.Errorf("shell runs = %v, want no post-resolution gate re-run", got)
	}
	got := narration(t, log)
	if !strings.Contains(got, "untracked working tree files would be overwritten") {
		t.Errorf("run.jsonl must keep what git printed when the replay failed; got %s", got)
	}
	if strings.Contains(got, "hit a content conflict") {
		t.Errorf("a git failure must not be logged as a content conflict; got %s", got)
	}
	if wt := h.Worktree(); !wt.IsRebasedOnto(gitpkg.BaseRef) || repo.OnOrigin(wt.Branch()) == "" {
		t.Error("the replayed branch must reach origin")
	}
}

// A replay that fails with no conflict twice running is left for a human. It is
// still not handed to a conflict-resolution session, which would find nothing to
// resolve.
func TestReviewDoesNotLaunchAResolutionForAReplayThatKeepsFailing(t *testing.T) {
	h, repo, tip := replayFailsWithNoConflict(t, "PROJ-18", 2)
	log := stageLog(t, "PROJ-18")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-18"})

	if res.OK {
		t.Fatalf("a replay that never applied ships nothing, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 1 {
		t.Errorf("agent runs = %v, want no conflict-resolution session for a git failure", got)
	}
	assertNothingPushed(t, h, repo)
	if after, _ := h.Worktree().HeadSHA(); after != tip || !h.Worktree().Clean() {
		t.Errorf("the branch must be left clean on its tip %s, got %s", tip, after)
	}
	if got := narration(t, log); !strings.Contains(got, "untracked working tree files would be overwritten") {
		t.Errorf("run.jsonl must keep what git printed; got %s", got)
	}
	if len(h.Trk.Comments) != 1 || !strings.Contains(h.Trk.Comments[0], "#164") || strings.Contains(h.Trk.Comments[0], "conflict was") {
		t.Errorf("comments = %v, want one breadcrumb saying the replay failed without a conflict", h.Trk.Comments)
	}
}

// resolvesBeyondTheConflict is a host whose conflict-resolution session resolves
// the conflict and then, as in #114, goes past it: it ports a test the base just
// added to the branch's API, in a file git never flagged. The scoped review of
// what it wrote reports scoped; every other session reaches its verdict.
func resolvesBeyondTheConflict(h *hostio.Fake, repo *gittest.Repo, scoped session.Outcome) {
	h.AgentFn = func(_ int, run hostio.AgentRun) session.Outcome {
		switch run.Label {
		case "rebasefix":
			repo.Resolve(h.Worktree())
			repo.Commit(h.Worktree(), "api_test.go", "Run(ctx)\n", "Port the sibling's test to the new Run")
			return session.Outcome{}
		case "review-resolution":
			return scoped
		}
		return session.Outcome{ReviewVerdictEmitted: true}
	}
}

// #114, replayed: the base advanced during review — a conflicting edit to the
// branch's file, and a new test of the API the branch changes. The resolution
// session resolved the conflict and ported that test, an edit git never flagged
// and review never saw. Before the push, a scoped review is run over exactly what
// the resolution wrote beyond the conflicted file, and the PR says so.
func TestReviewReviewsWhatTheConflictResolutionWroteBeyondTheConflict(t *testing.T) {
	h, repo := handedOff(t, "PROJ-14")
	repo.Merge("api_test.go", "Run()\n", "a sibling's test of Run")
	repo.Conflict("proj-14")
	resolvesBeyondTheConflict(h, repo, session.Outcome{ReviewVerdictEmitted: true})

	res := Review(h, stageCfg(), stageLog(t, "PROJ-14"), Args{Identifier: "PROJ-14"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a resolution whose extra edits pass a scoped review ships, got %+v", res)
	}
	got := labels(h.Agents)
	if len(got) != 3 || got[1] != "rebasefix" || got[2] != "review-resolution" {
		t.Fatalf("agent runs = %v, want a scoped review after the conflict resolution", got)
	}
	scoped := h.Agents[2].Prompt
	for _, want := range []string{"api_test.go", "Port the sibling's test", "proj-14.txt"} {
		if !strings.Contains(scoped, want) {
			t.Errorf("scoped review prompt lacks %q:\n%s", want, scoped)
		}
	}
	if len(h.PRBodies) != 1 {
		t.Fatalf("PR bodies = %v, want one PR", h.PRBodies)
	}
	body := h.PRBodies[0]
	for _, want := range []string{"`proj-14.txt`", "`api_test.go`", "scoped review"} {
		if !strings.Contains(body, want) {
			t.Errorf("PR body lacks %q, so its reader cannot tell what was written after review:\n%s", want, body)
		}
	}
}

// #509: a fix the scoped review of a resolution commits is gated over the
// rebased branch, so it runs origin/main's gates too, not the list the run
// loaded before main removed the storybook gate and its script.
func TestReviewGatesAScopedReviewFixWithTheGatesOriginMainHasNow(t *testing.T) {
	h, repo := handedOff(t, "PROJ-510")
	cfg := stageCfg()
	cfg.ProjectPath = repo.Dir
	cfg.Gates = []config.Gate{{Name: "check", Command: "pnpm run check"}, {Name: "storybook", Command: "scripts/check-storybook.sh"}}
	repo.Merge("api_test.go", "Run()\n", "a sibling's test of Run")
	repo.Merge(".agent-harness/config.toml", "image = \"consumer:latest\"\n\n[tracker]\nkind = \"github\"\nrepo = \"acme/consumer\"\nready_label = \"ready\"\nblocked_label = \"blocked\"\n\n[[gates]]\nname = \"check\"\ncommand = \"pnpm run check\"\n", "retire the storybook gate")
	repo.Conflict("proj-510")
	resolvesBeyondTheConflict(h, repo, session.Outcome{ReviewVerdictEmitted: true})
	agent := h.AgentFn
	h.AgentFn = func(i int, run hostio.AgentRun) session.Outcome {
		if run.Label == "review-resolution" {
			repo.Commit(h.Worktree(), "api_test.go", "Run(ctx) // reviewed\n", "Review fix to the ported test")
		}
		return agent(i, run)
	}
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasSuffix(s.Label, "-storybook") && s.Label != gateStep+"-storybook" {
			return session.Outcome{ExitCode: 127, StderrTail: "bash: line 1: scripts/check-storybook.sh: No such file or directory"}
		}
		return session.Outcome{}
	}

	res := Review(h, cfg, stageLog(t, "PROJ-510"), Args{Identifier: "PROJ-510"})

	if !res.OK {
		t.Fatalf("a scoped review fix green on origin/main's gates ships, got %+v", res)
	}
	got := shellLabels(h.Shells)
	if !slices.Contains(got, gateStep+"-resolution-check") {
		t.Fatalf("shell runs = %v, want the scoped review's fix gated", got)
	}
	if slices.Contains(got, gateStep+"-resolution-storybook") {
		t.Errorf("shell runs = %v: the scoped review's fix ran the gate origin/main removed", got)
	}
}

// A scoped review that does not clear the resolution's extra edits withholds the
// push, like the first review would have, and leaves a breadcrumb naming them.
func TestReviewWithholdsAResolutionItsScopedReviewDidNotClear(t *testing.T) {
	h, repo := handedOff(t, "PROJ-15")
	repo.Merge("api_test.go", "Run()\n", "a sibling's test of Run")
	repo.Conflict("proj-15")
	resolvesBeyondTheConflict(h, repo, session.Outcome{ReviewVerdictEmitted: true, ReviewBlocked: true})

	res := Review(h, stageCfg(), stageLog(t, "PROJ-15"), Args{Identifier: "PROJ-15"})

	if res.OK {
		t.Fatalf("a blocked scoped review ships nothing, got %+v", res)
	}
	if len(h.Trk.Comments) != 1 || !strings.Contains(h.Trk.Comments[0], "api_test.go") || !strings.Contains(h.Trk.Comments[0], "#114") {
		t.Errorf("comments = %v, want one breadcrumb naming the unreviewed file", h.Trk.Comments)
	}
	assertNothingPushed(t, h, repo)
}

// A scoped review the spending cap killed reviewed nothing: the push is withheld,
// but no breadcrumb claims the review declined the resolution's edits.
func TestReviewHoldsAResolutionWhoseScopedReviewWasCutShortWithoutABreadcrumb(t *testing.T) {
	h, repo := handedOff(t, "PROJ-16")
	repo.Merge("api_test.go", "Run()\n", "a sibling's test of Run")
	repo.Conflict("proj-16")
	resolvesBeyondTheConflict(h, repo, session.Outcome{ExitCode: 1, SpendingCapAbort: true})

	res := Review(h, stageCfg(), stageLog(t, "PROJ-16"), Args{Identifier: "PROJ-16"})

	if res.OK {
		t.Fatalf("a scoped review cut short ships nothing, got %+v", res)
	}
	if len(h.Trk.Comments) != 0 {
		t.Errorf("comments = %v, want none: a capped session did not decline anything", h.Trk.Comments)
	}
	assertNothingPushed(t, h, repo)
}

// A conflict the session could not resolve keeps the worktree and leaves a tracker
// breadcrumb, so ~30 min of reviewed, gate-green work surfaces rather than sitting
// silent.
func TestReviewUnresolvedConflictKeepsTheWorktreeAndLeavesABreadcrumb(t *testing.T) {
	h, repo := handedOff(t, "PROJ-11")
	repo.Conflict("proj-11") // and the session resolves nothing

	res := Review(h, stageCfg(), stageLog(t, "PROJ-11"), Args{Identifier: "PROJ-11"})

	if res.OK {
		t.Fatalf("an unresolved conflict ships nothing, got %+v", res)
	}
	if len(h.Trk.Comments) != 1 || !strings.Contains(h.Trk.Comments[0], "BEH-581") {
		t.Errorf("comments = %v, want one breadcrumb naming the manual rebase", h.Trk.Comments)
	}
	assertNothingPushed(t, h, repo)
}

// BEH-597: a disjoint history is NOT a content conflict — the resolution session
// would burn a sandbox re-discovering an empty merge-base — so the stage leaves
// the branch as it was for manual recovery, and says so.
func TestReviewDisjointHistoryIsNotAContentConflict(t *testing.T) {
	h, repo := handedOff(t, "PROJ-12")
	repo.Disjoint(h.Worktree())
	before, _ := h.Worktree().HeadSHA()

	res := Review(h, stageCfg(), stageLog(t, "PROJ-12"), Args{Identifier: "PROJ-12"})

	if res.OK {
		t.Fatalf("a disjoint branch ships nothing, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 1 {
		t.Errorf("agent runs = %v, want no conflict-resolution session for a disjoint history (BEH-597)", got)
	}
	if after, _ := h.Worktree().HeadSHA(); after != before || !h.Worktree().Clean() {
		t.Errorf("the stopped replay must leave the branch clean on %s, got %s", before, after)
	}
}

// #365: the review stage's job ends at the open PR. It never watches CI, so the
// retrospective, the worktree reap and the next ticket start at once; a check that
// goes red later is the PR loop's CIRed candidate (ADR-0063). This holds for every
// run of the stage, the daemon's and a hand-run pipeline's or review's alike.
func TestReviewShipsOnceThePRIsOpenWithoutWatchingCI(t *testing.T) {
	h, _ := handedOff(t, "PROJ-16")
	h.CIFn = func(hostio.CIWatch) ci.Outcome {
		t.Error("the review stage must not watch CI: it is left to the PR loop")
		return ci.Outcome{OK: false, Reason: "red"}
	}
	log := stageLog(t, "PROJ-16")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-16"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("an open PR is the stage's job done, got %+v", res)
	}
	opened := false
	for _, c := range h.Calls {
		opened = opened || strings.HasPrefix(c, "create-pr ")
	}
	if !opened || called(h, "watch-ci") {
		t.Errorf("calls = %v, want the PR opened and no CI watch", h.Calls)
	}
	if !strings.Contains(narration(t, log), "PR open; CI is left to the PR loop") {
		t.Errorf("run.jsonl = %s, want the closing line to say CI is left to the PR loop", narration(t, log))
	}
}

// BEH-559: a review killed mid-edit leaves its in-progress fixes uncommitted. They
// are checkpoint-committed AFTER the push decision (made on the pre-checkpoint
// cleanliness), so an unverified half-fix is preserved but never pushed.
func TestReviewCheckpointsUncommittedEditsWithoutPushingThem(t *testing.T) {
	h, repo := handedOff(t, "PROJ-16")
	h.AgentFn = func(int, hostio.AgentRun) session.Outcome {
		repo.Dirty(h.Worktree())
		return session.Outcome{ExitCode: sandbox.ExitOOMKill}
	}

	res := Review(h, stageCfg(), stageLog(t, "PROJ-16"), Args{Identifier: "PROJ-16"})

	if res.OK {
		t.Fatal("a dirty worktree is never pushed")
	}
	if want := strings.SplitN(gitpkg.CheckpointMessage("PROJ-16", reviewSession), "\n", 2)[0]; repo.Subject(h.Worktree()) != want {
		t.Errorf("in-progress edits must be checkpoint-committed (BEH-559); HEAD is %q", repo.Subject(h.Worktree()))
	}
	assertNothingPushed(t, h, repo)
}

// BEH-641: a Consumer that declares no post_create has nothing to re-provision, so
// the prep container is skipped entirely rather than run with an empty command.
func TestReviewSkipsPrepWhenTheConsumerDeclaresNoPostCreate(t *testing.T) {
	h, _ := handedOff(t, "PROJ-17")
	cfg := stageCfg()
	cfg.PostCreate = ""

	if res := Review(h, cfg, stageLog(t, "PROJ-17"), Args{Identifier: "PROJ-17"}); !res.OK {
		t.Fatalf("a Consumer with no post_create still ships, got %+v", res)
	}
	for _, label := range shellLabels(h.Shells) {
		if label == prepStep {
			t.Errorf("no prep container may run when no post_create is declared (BEH-641), got %v", shellLabels(h.Shells))
		}
	}
}

// A failed `gh pr create` leaves a pushed branch with no PR — not a ship, and the
// operator is told to open it manually.
func TestReviewPRCreationFailureIsNotAShip(t *testing.T) {
	h, repo := handedOff(t, "PROJ-18")
	h.CreatePRErr = errors.New("gh: API rate limit exceeded")
	log := stageLog(t, "PROJ-18")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-18"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("no PR means no ship, got %+v", res)
	}
	if repo.OnOrigin(h.Worktree().Branch()) == "" {
		t.Error("the branch reached origin before gh failed")
	}
	if !strings.Contains(narration(t, log), "open the PR manually") {
		t.Errorf("run.jsonl = %s, want the manual-recovery hint", narration(t, log))
	}
}

// The gate list is the Consumer's, run in order, one container each (BEH-634).
func TestReviewRunsOneContainerPerDeclaredGateInOrder(t *testing.T) {
	h, _ := handedOff(t, "PROJ-19")
	cfg := stageCfg()
	cfg.Gates = []config.Gate{
		{Name: "lint", Command: "golangci-lint run"},
		{Name: "test", Command: "go test ./..."},
	}

	Review(h, cfg, stageLog(t, "PROJ-19"), Args{Identifier: "PROJ-19"})

	want := []string{prepStep, gateStep + "-lint", gateStep + "-test"}
	if got := shellLabels(h.Shells); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("shell runs = %v, want %v", got, want)
	}
	if h.Shells[1].Command != "golangci-lint run" || h.Shells[2].Command != "go test ./..." {
		t.Errorf("each gate must run its declared command verbatim, got %q / %q", h.Shells[1].Command, h.Shells[2].Command)
	}
}

// #46: review prep the shell could not run aborts the stage before the session
// launches, the same way post_create does in implementation.
func TestReviewAbortsWhenPrepCannotRun(t *testing.T) {
	for _, code := range []int{127, 126} {
		h, _ := handedOff(t, "PROJ-46")
		h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
			if s.Label == prepStep {
				return session.Outcome{ExitCode: code, StderrTail: "bash: line 1: pnpm: command not found"}
			}
			return session.Outcome{}
		}
		log := stageLog(t, "PROJ-46")

		res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-46"})

		if res.OK || res.Disposition == Shipped {
			t.Errorf("exit %d: an unrunnable prep ships nothing, got %+v", code, res)
		}
		if len(h.Agents) != 0 {
			t.Errorf("exit %d: no review session may launch behind an unrunnable prep, got %v", code, h.Agents)
		}
		if got := shellLabels(h.Shells); len(got) != 1 {
			t.Errorf("exit %d: shell runs = %v, want only the prep — no gate behind it", code, got)
		}
		said := narration(t, log)
		for _, want := range []string{"`pnpm`", "not on PATH in the worktree-command container"} {
			if !strings.Contains(said, want) {
				t.Errorf("exit %d: run.jsonl should carry %q; got %s", code, want, said)
			}
		}
	}
}

// #507: a branch whose own sandbox image failed to build stops the review before
// its session: the session would run in the checkout's image, and its gates have
// no image to run in at all.
func TestReviewStopsWhenTheBranchImageFailedToBuild(t *testing.T) {
	h, repo := handedOff(t, "PROJ-507")
	h.ShellFn = func(int, hostio.ShellRun) session.Outcome {
		return session.Outcome{ExitCode: sandbox.ExitCannotStart, ImageFailed: true, DockerReason: "branch modifies the sandbox Dockerfile (.agent-harness/Dockerfile) and its image proj:branch-3c1f0a9e2b7d could not be prepared"}
	}
	log := stageLog(t, "PROJ-507")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-507"})

	if res.OK || res.Disposition == Shipped {
		t.Errorf("nothing ships behind a branch image that failed to build, got %+v", res)
	}
	if len(h.Agents) != 0 {
		t.Errorf("no review session may launch without the branch image, got %v", labels(h.Agents))
	}
	assertNothingPushed(t, h, repo)
	if said := narration(t, log); !strings.Contains(said, "branch sandbox image build failed") {
		t.Errorf("run.jsonl does not name the failed branch image build; got %s", said)
	}
}

// #507: a host gate docker never started is no verdict on the branch: nothing is
// pushed, and the stage's verdict line says the gate could not start, not that a
// test failed.
func TestReviewGateThatCouldNotStartReadsAsInfra(t *testing.T) {
	h, repo := handedOff(t, "PROJ-508")
	h.AgentOutcome = clearVerdict
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{ExitCode: sandbox.ExitCannotStart, DockerReason: "Unable to find image 'proj:branch-3c1f0a9e2b7d' locally"}
		}
		return session.Outcome{}
	}
	log := stageLog(t, "PROJ-508")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-508"})

	if res.OK {
		t.Fatalf("nothing may ship behind a gate that never ran, got %+v", res)
	}
	assertNothingPushed(t, h, repo)
	said := narration(t, log)
	if !strings.Contains(said, "infra: the gate never ran") {
		t.Errorf("run.jsonl does not say the gate never ran; got %s", said)
	}
	if strings.Contains(said, "test failure (#312)") {
		t.Errorf("run.jsonl classifies a gate that never started as a test failure; got %s", said)
	}
}

// #46: a host gate that cannot find its tool is reported as the environment, with
// the gate's stderr tail in the run log, not as a red gate that reads as a code
// regression.
func TestReviewUnrunnableGateIsReportedAsTheEnvironment(t *testing.T) {
	h, repo := handedOff(t, "PROJ-48")
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{ExitCode: 2, StderrTail: "make: golangci-lint: No such file or directory\nmake: *** [Makefile:12: lint] Error 127"}
		}
		return session.Outcome{}
	}
	log := stageLog(t, "PROJ-48")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-48"})

	if res.OK {
		t.Fatalf("nothing may ship behind an unrunnable gate, got %+v", res)
	}
	assertNothingPushed(t, h, repo)
	said := narration(t, log)
	if strings.Contains(said, "gate re-run is red") {
		t.Errorf("an unrunnable gate must not read as a red gate; run.jsonl = %s", said)
	}
	for _, want := range []string{"environment, not code", "make: golangci-lint: No such file or directory"} {
		if !strings.Contains(said, want) {
			t.Errorf("run.jsonl should carry %q; got %s", want, said)
		}
	}
}

// clearVerdict is a review that reached a clear Disposition, the only verdict a
// re-run is told.
var clearVerdict = session.Outcome{ReviewVerdictEmitted: true, ReviewDisposition: "Disposition: clear — nothing to fix"}

// #44: a re-run whose implementation added no commits hands the review the verdict
// the last review emitted and the range it covered, so the reviewer re-emits it
// instead of re-deriving it and stacking a churn commit. The first review is cold.
func TestReviewReRunOverAnUnchangedBranchIsToldThePriorVerdict(t *testing.T) {
	h, _ := handedOff(t, "PROJ-40")
	h.AgentOutcome = clearVerdict
	log := stageLog(t, "PROJ-40")

	Review(h, stageCfg(), log, Args{Identifier: "PROJ-40"})
	head, _ := h.Worktree().HeadSHA()
	Review(h, stageCfg(), log, Args{Identifier: "PROJ-40"})

	if len(h.Agents) != 2 {
		t.Fatalf("agent runs = %v, want one review session per run", labels(h.Agents))
	}
	if strings.Contains(h.Agents[0].Prompt, "UNCHANGED SINCE THE LAST REVIEW") {
		t.Error("the first review has no prior verdict and must review cold")
	}
	for _, want := range []string{"origin/main.." + head, "Disposition: clear — nothing to fix"} {
		if !strings.Contains(h.Agents[1].Prompt, want) {
			t.Errorf("the re-run's review prompt is missing %q", want)
		}
	}
}

// A branch that moved since the last review — the implementation re-run added a
// commit — is reviewed cold: the prior verdict covered different commits.
func TestReviewReRunOverAMovedBranchReviewsCold(t *testing.T) {
	h, repo := handedOff(t, "PROJ-41")
	h.AgentOutcome = clearVerdict
	log := stageLog(t, "PROJ-41")

	Review(h, stageCfg(), log, Args{Identifier: "PROJ-41"})
	repo.Commit(h.Worktree(), "more.txt", "more\n", "feat: a further commit")
	Review(h, stageCfg(), log, Args{Identifier: "PROJ-41"})

	if strings.Contains(h.Agents[1].Prompt, "UNCHANGED SINCE THE LAST REVIEW") {
		t.Error("a branch with new commits since the last review must be reviewed cold")
	}
}

// Landing rebases the branch onto a main that moved, rewriting every SHA. The
// verdict still covers the landed commits, so a re-run over the landed tip is told
// it.
func TestReviewRecordsTheLandedHeadAsReviewed(t *testing.T) {
	h, repo := handedOff(t, "PROJ-42")
	h.AgentOutcome = clearVerdict
	reviewed, _ := h.Worktree().HeadSHA()
	repo.Merge("other.txt", "unrelated\n", "a sibling merged")
	log := stageLog(t, "PROJ-42")

	Review(h, stageCfg(), log, Args{Identifier: "PROJ-42"})
	landed, _ := h.Worktree().HeadSHA()
	Review(h, stageCfg(), log, Args{Identifier: "PROJ-42"})

	if landed == reviewed {
		t.Fatal("the landing should have replayed the branch onto the moved main")
	}
	if !strings.Contains(h.Agents[1].Prompt, "origin/main.."+landed) {
		t.Errorf("the re-run over the landed tip must be told the prior verdict; prompt:\n%s", h.Agents[1].Prompt)
	}
}

// A review that never reached a Disposition left no verdict to carry forward.
func TestReviewWithoutADispositionRecordsNothing(t *testing.T) {
	h, _ := handedOff(t, "PROJ-43")
	log := stageLog(t, "PROJ-43")

	Review(h, stageCfg(), log, Args{Identifier: "PROJ-43"})
	Review(h, stageCfg(), log, Args{Identifier: "PROJ-43"})

	if strings.Contains(h.Agents[1].Prompt, "UNCHANGED SINCE THE LAST REVIEW") {
		t.Error("no Disposition was emitted, so there is no prior verdict to hand on")
	}
}

// A blocked verdict waits on a human answer that lands on the ticket, not the
// branch: a re-run over the same HEAD reviews cold rather than re-emit the block.
func TestReviewReRunAfterABlockedVerdictReviewsCold(t *testing.T) {
	h, _ := handedOff(t, "PROJ-44")
	h.AgentOutcome = session.Outcome{ReviewVerdictEmitted: true, ReviewBlocked: true, ReviewDisposition: "Disposition: blocked — needs a human call"}
	log := stageLog(t, "PROJ-44")

	Review(h, stageCfg(), log, Args{Identifier: "PROJ-44"})
	Review(h, stageCfg(), log, Args{Identifier: "PROJ-44"})

	if strings.Contains(h.Agents[1].Prompt, "UNCHANGED SINCE THE LAST REVIEW") {
		t.Error("a blocked verdict must not be carried forward to a re-run")
	}
}

// --- the red-gate re-launch (#111) --------------------------------------------

// commitsAFix is a review session that commits a fix on its first launch and
// reaches its verdict on every launch.
func commitsAFix(h *hostio.Fake, repo *gittest.Repo) func(int, hostio.AgentRun) session.Outcome {
	return func(call int, _ hostio.AgentRun) session.Outcome {
		if call == 1 {
			repo.Commit(h.Worktree(), "review.txt", "a review fix\n", "fix: the defect the review found")
		}
		return session.Outcome{ReviewVerdictEmitted: true}
	}
}

// redFirstGate reds the first gate run with out, writing gateLog as its step log
// the way the Runner tees one, and greens every gate after it.
func redFirstGate(log *runlog.Logger, out session.Outcome, gateLog string) func(int, hostio.ShellRun) session.Outcome {
	red := false
	return func(_ int, s hostio.ShellRun) session.Outcome {
		if !strings.HasPrefix(s.Label, gateStep) || red {
			return session.Outcome{}
		}
		red = true
		_ = os.WriteFile(filepath.Join(log.Dir, s.Label+".log"), []byte(gateLog), 0o644)
		return out
	}
}

const redGateLog = "ok  pkg/a\n--- FAIL: TestTheReviewFix (0.01s)\n    a_test.go:12: got 1, want 2\nFAIL\n"

// A host gate red over the commit the review session made is recoverable: the
// review is re-launched once with the failing gate's name and its log tail, the
// gate re-runs over what that session committed, and green ships.
func TestReviewRelaunchesOnceOnARedGateOverItsOwnCommit(t *testing.T) {
	h, repo := handedOff(t, "PROJ-60")
	log := stageLog(t, "PROJ-60")
	h.AgentFn = commitsAFix(h, repo)
	h.ShellFn = redFirstGate(log, session.Outcome{ExitCode: 1}, redGateLog)

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-60"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a re-launch that turns the gate green ships, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 || got[1] != reviewSession+"-gatefix" {
		t.Fatalf("agent runs = %v, want the review re-launched once under its own label", got)
	}
	for _, want := range []string{"gate `check`", "--- FAIL: TestTheReviewFix", "got 1, want 2"} {
		if !strings.Contains(h.Agents[1].Prompt, want) {
			t.Errorf("the re-launch's prompt is missing %q", want)
		}
	}
	if strings.Contains(h.Agents[0].Prompt, "--- FAIL") {
		t.Error("the first review has no red gate to be told about")
	}
	if got := shellLabels(h.Shells); len(got) != 3 || got[2] != gateStep+"-gatefix-check" {
		t.Errorf("shell runs = %v, want the gate re-run after the re-launch under its own label", got)
	}
}

// #460, replayed: a red-gate review over the canned redGateLog narrates the
// gate's tail, which is a fake `--- FAIL:` block. That narration once reached the
// test binary's stdout, so a package red over one real test printed it as if a
// dozen more had failed. The stage logs tests build keep it off stdout.
func TestARedGateReviewsNarrationStaysOffTheTestBinarysStdout(t *testing.T) {
	h, _ := handedOff(t, "PROJ-60")
	log := stageLog(t, "PROJ-60")
	h.AgentOutcome = session.Outcome{ReviewVerdictEmitted: true}
	// Red on every run, so the review narrates the tail of a gate still red
	// after its one re-launch.
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if !strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{}
		}
		_ = os.WriteFile(filepath.Join(log.Dir, s.Label+".log"), []byte(redGateLog), 0o644)
		return session.Outcome{ExitCode: 1}
	}

	printed := stdoutOf(t, func() { Review(h, stageCfg(), log, Args{Identifier: "PROJ-60"}) })

	if !strings.Contains(narration(t, log), "--- FAIL: TestTheReviewFix") {
		t.Fatalf("the review should narrate the red gate's tail to its run log; got %s", narration(t, log))
	}
	if printed != "" {
		t.Errorf("the review printed to the test binary's stdout:\n%s", printed)
	}
}

// stdoutOf runs fn with os.Stdout swapped for a pipe and returns what it wrote.
func stdoutOf(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdout
	os.Stdout = w
	read := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		read <- string(b)
	}()
	defer func() { os.Stdout = was }()
	fn()
	_ = w.Close()
	return <-read
}

// The re-launch is bounded to one: a gate still red after it is the failure it
// always was.
func TestReviewRedGateRelaunchIsBoundedToOne(t *testing.T) {
	h, repo := handedOff(t, "PROJ-61")
	h.AgentFn = commitsAFix(h, repo)
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{ExitCode: 1}
		}
		return session.Outcome{}
	}
	log := stageLog(t, "PROJ-61")

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-61"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("a gate still red after the re-launch ships nothing, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 {
		t.Errorf("agent runs = %v, want exactly one re-launch", got)
	}
	assertNothingPushed(t, h, repo)
	if !strings.Contains(narration(t, log), `[gate \"check\"]`) {
		t.Errorf("the failing gate must still be named; run.jsonl = %s", narration(t, log))
	}
}

// #400, replayed: the implementation handed off, the review made no commit and
// emitted a clear verdict, and the host re-run then went red on one gate with
// one root-cause line in its log. That used to fail the ticket and throw both
// sessions away. The review is now re-launched once over the handoff with the
// gate's name and log tail, the gate re-runs over what it commits, and green
// ships. The run log narrates the re-launch.
func TestReviewRelaunchesOnceOnARedGateOverTheHandoff(t *testing.T) {
	h, repo := handedOff(t, "PROJ-62")
	log := stageLog(t, "PROJ-62")
	h.AgentFn = func(call int, _ hostio.AgentRun) session.Outcome {
		if call == 2 {
			repo.Commit(h.Worktree(), "fix.txt", "the gate fix\n", "fix: the test the host gate caught")
		}
		return clearVerdict
	}
	gateLog := "ok  pkg/a\n--- FAIL: TestChangedSuite (0.01s)\n    changed_test.go:7: handoff broke the changed suite\nFAIL\n"
	h.ShellFn = redFirstGate(log, session.Outcome{ExitCode: 1}, gateLog)

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-62"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a re-launch over the handoff that turns the gate green ships, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 || got[1] != reviewSession+"-gatefix" {
		t.Fatalf("agent runs = %v, want the review re-launched once under its own label", got)
	}
	for _, want := range []string{"gate `check`", "handoff broke the changed suite", "implementation"} {
		if !strings.Contains(h.Agents[1].Prompt, want) {
			t.Errorf("the re-launch's prompt is missing %q:\n%s", want, h.Agents[1].Prompt)
		}
	}
	if strings.Contains(h.Agents[1].Prompt, "OVER YOUR LAST COMMIT") {
		t.Error("the review made no commit, so the re-launch must not say the red is over its own commit")
	}
	if got := shellLabels(h.Shells); len(got) != 3 || got[2] != gateStep+"-gatefix-check" {
		t.Errorf("shell runs = %v, want the gate re-run after the re-launch under its own label", got)
	}
	if said := narration(t, log); !strings.Contains(said, "over the implementation's handoff") {
		t.Errorf("run.jsonl should narrate the re-launch over the handoff; got %s", said)
	}
}

// An OOM, a cap abort or an environment failure is not a defect a review session
// can fix in the diff, so none of them is re-launched.
func TestReviewRedGateIsNotRelaunchedForAnEnvironmentFailure(t *testing.T) {
	cases := []struct {
		name    string
		session session.Outcome
		gate    session.Outcome
	}{
		{"session OOM-killed", session.Outcome{ExitCode: sandbox.ExitOOMKill}, session.Outcome{ExitCode: 1}},
		{"session hit the spending cap", session.Outcome{ExitCode: 1, SpendingCapAbort: true}, session.Outcome{ExitCode: 1}},
		{"session cap-killed", session.Outcome{ExitCode: sandbox.ExitOOMKill, CapKilled: true}, session.Outcome{ExitCode: 1}},
		{"gate OOM-killed", session.Outcome{ReviewVerdictEmitted: true}, session.Outcome{ExitCode: sandbox.ExitOOMKill}},
		{"gate cap-killed", session.Outcome{ReviewVerdictEmitted: true}, session.Outcome{ExitCode: sandbox.ExitOOMKill, CapKilled: true}},
		{"gate command not found", session.Outcome{ReviewVerdictEmitted: true}, session.Outcome{ExitCode: 127, StderrTail: "bash: line 1: go: command not found"}},
		{"gate tool missing under make", session.Outcome{ReviewVerdictEmitted: true}, session.Outcome{ExitCode: 2, StderrTail: "make: golangci-lint: No such file or directory\nmake: *** [Makefile:12: lint] Error 127"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, repo := handedOff(t, "PROJ-63")
			log := stageLog(t, "PROJ-63")
			h.AgentFn = func(int, hostio.AgentRun) session.Outcome {
				repo.Commit(h.Worktree(), "review.txt", "a review fix\n", "fix: the defect the review found")
				return c.session
			}
			// Red on every run: a gate cap-kill earns the gate one re-run (#167), and
			// what is under test is that no review session is re-launched over it.
			h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
				if !strings.HasPrefix(s.Label, gateStep) {
					return session.Outcome{}
				}
				_ = os.WriteFile(filepath.Join(log.Dir, s.Label+".log"), []byte(redGateLog), 0o644)
				return c.gate
			}

			if res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-63"}); res.OK {
				t.Fatalf("nothing ships, got %+v", res)
			}
			if got := labels(h.Agents); len(got) != 1 {
				t.Errorf("agent runs = %v, want no re-launch", got)
			}
		})
	}
}

// The envelope tells every review session the gate is recoverable, so a Consumer
// body can drop the heavy suites the host gate re-runs anyway.
func TestReviewPromptPromisesARedGateComesBackOnce(t *testing.T) {
	h, _ := handedOff(t, "PROJ-64")
	h.AgentOutcome = clearVerdict

	Review(h, stageCfg(), stageLog(t, "PROJ-64"), Args{Identifier: "PROJ-64"})

	if !strings.Contains(h.Agents[0].Prompt, "returns to you once with its output") {
		t.Errorf("the review envelope must promise the red-gate re-launch; prompt:\n%s", h.Agents[0].Prompt)
	}
}

// #176, replayed: a guard script prints its diagnostic to stdout, so the gate's
// stderr tail is only make's exit summary. The run log names the step log and
// carries its tail, so the reader sees why the gate is red without opening it.
func TestReviewRedGateNarratesTheStepLogTailAndPath(t *testing.T) {
	h, _ := handedOff(t, "PROJ-76")
	log := stageLog(t, "PROJ-76")
	h.AgentOutcome = session.Outcome{ReviewVerdictEmitted: true}
	stdout := "check-adr: ADR-0041 is referenced in internal/stages/review.go but docs/adr/ has no 0041-*.md\n-- step exited 2 --\n"
	// Red on every run, so the gate is still red after the one re-launch (#400).
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if !strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{}
		}
		_ = os.WriteFile(filepath.Join(log.Dir, s.Label+".log"), []byte(stdout), 0o644)
		return session.Outcome{ExitCode: 2, StderrTail: "make: *** [Makefile:41: check-adr] Error 1"}
	}

	Review(h, stageCfg(), log, Args{Identifier: "PROJ-76"})

	said := narration(t, log)
	for _, want := range []string{
		"docs/adr/ has no 0041-*.md",
		"make: *** [Makefile:41: check-adr] Error 1",
		filepath.Join(log.Dir, gateStep+"-gatefix-check.log"),
	} {
		if !strings.Contains(said, want) {
			t.Errorf("run.jsonl should carry %q; got %s", want, said)
		}
	}
}

// #255, replayed: main merged a hand-off-to-a-human capability while the branch,
// which built its own hand-off path, was in review. The resolution session left
// the branch's path in place and reported the overlap. The PR still ships, and its
// body carries the report in a section of its own, so its reader sees the two
// parallel mechanisms the earlier review, judged against the old base, never saw.
func TestReviewCarriesAReportedOverlapWithMainIntoThePRBody(t *testing.T) {
	h, repo := handedOff(t, "PROJ-19")
	repo.Conflict("proj-19")
	h.AgentFn = func(_ int, run hostio.AgentRun) session.Outcome {
		if run.Label == "rebasefix" {
			repo.Resolve(h.Worktree())
			report := `[{"file": "internal/hostio/hostio.go", "main_added": "Host.HandToHuman and the NeedsHuman Disposition", "branch_duplicates": "Host.Escalate, the branch's own hand-off path"}]`
			if err := os.WriteFile(filepath.Join(run.FindingsDir, prompt.OverlapsFile), []byte(report), 0o644); err != nil {
				t.Fatal(err)
			}
			return session.Outcome{}
		}
		return session.Outcome{ReviewVerdictEmitted: true}
	}

	res := Review(h, stageCfg(), stageLog(t, "PROJ-19"), Args{Identifier: "PROJ-19"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a reported overlap does not hold the PR (#255), got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 {
		t.Errorf("agent runs = %v, want no review re-run over a reported overlap", got)
	}
	if len(h.PRBodies) != 1 {
		t.Fatalf("PR bodies = %v, want one PR", h.PRBodies)
	}
	body := h.PRBodies[0]
	for _, want := range []string{"## Overlap with `main`", "`internal/hostio/hostio.go`", "Host.HandToHuman and the NeedsHuman Disposition", "Host.Escalate, the branch's own hand-off path"} {
		if !strings.Contains(body, want) {
			t.Errorf("PR body lacks %q:\n%s", want, body)
		}
	}
}

// #504, replayed: the review emitted a clear verdict, then the host gate "check"
// was SIGKILLed on its run and on its re-run, and the stage logged it as infra.
// It still re-launched the whole review session with the log tail, which could
// fix nothing, and the gate passed on its next host run anyway. A gate killed
// twice is now re-run host-side once more, after a wait for memory to free, and
// no review session is re-launched over it: green there ships.
func TestReviewRegatesAGateKilledTwiceHostSideInsteadOfRelaunchingTheReview(t *testing.T) {
	h, _ := handedOff(t, "PROJ-504")
	log := stageLog(t, "PROJ-504")
	h.AgentOutcome = clearVerdict
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		switch s.Label {
		case gateStep + "-check", gateStep + "-check-rerun":
			return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed\nmake: *** [Makefile:40: lint] Error 2"}
		}
		return session.Outcome{}
	}

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-504"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a gate killed twice that passes its host re-run ships, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 1 {
		t.Errorf("agent runs = %v, want no review re-launched over an infra kill", got)
	}
	var regate *hostio.ShellRun
	for i, s := range h.Shells {
		if s.Label == gateStep+"-killed-check" {
			regate = &h.Shells[i]
		}
	}
	if regate == nil {
		t.Fatalf("shell runs = %v, want the killed gate re-run host-side", shellLabels(h.Shells))
	}
	if regate.Delay <= 0 {
		t.Error("the host re-run of a killed gate must wait for memory to free first")
	}
	if said := narration(t, log); !strings.Contains(said, "not re-launching the review") {
		t.Errorf("run.jsonl should say why no review is re-launched; got %s", said)
	}
}

// A gate killed on its host re-run as well is still the environment's: nothing
// ships, no review session is re-launched, and the verdict line says so.
func TestReviewGateKilledOnEveryRunIsNotHandedToAReviewSession(t *testing.T) {
	h, repo := handedOff(t, "PROJ-505")
	log := stageLog(t, "PROJ-505")
	h.AgentOutcome = clearVerdict
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, gateStep) {
			return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
		}
		return session.Outcome{}
	}

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-505"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("a gate killed on every run ships nothing, got %+v", res)
	}
	assertNothingPushed(t, h, repo)
	if got := labels(h.Agents); len(got) != 1 {
		t.Errorf("agent runs = %v, want no review re-launched over an infra kill", got)
	}
	var gates []string
	for _, l := range shellLabels(h.Shells) {
		if strings.HasPrefix(l, gateStep) {
			gates = append(gates, l)
		}
	}
	if len(gates) != 4 || gates[2] != gateStep+"-killed-check" || gates[3] != gateStep+"-killed-check-rerun" {
		t.Errorf("gate runs = %v, want the run, its re-run and one host re-gate with its own re-run", gates)
	}
	if got := narration(t, log); !strings.Contains(got, `[gate \"check\"] — infra: gate killed twice (likely OOM), not a test failure`) {
		t.Errorf("the verdict line must name the double kill; run.jsonl = %s", got)
	}
}

// A host re-gate of a killed gate that comes back with a real red is the diff's
// red, not the host's: it takes the #111 re-launch, handed the re-gate's log.
func TestReviewRelaunchesOverARealRedOnTheRegateOfAKilledGate(t *testing.T) {
	h, _ := handedOff(t, "PROJ-506")
	log := stageLog(t, "PROJ-506")
	h.AgentOutcome = clearVerdict
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		switch s.Label {
		case gateStep + "-check", gateStep + "-check-rerun":
			return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
		case gateStep + "-killed-check":
			_ = os.WriteFile(filepath.Join(log.Dir, s.Label+".log"), []byte(redGateLog), 0o644)
			return session.Outcome{ExitCode: 1}
		}
		return session.Outcome{}
	}

	res := Review(h, stageCfg(), log, Args{Identifier: "PROJ-506"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("a re-launch that turns the re-gate's real red green ships, got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 || got[1] != reviewSession+"-gatefix" {
		t.Fatalf("agent runs = %v, want the review re-launched once over the real red", got)
	}
	if !strings.Contains(h.Agents[1].Prompt, "--- FAIL: TestTheReviewFix") {
		t.Error("the re-launch's prompt must carry the re-gate's log, not the kill's")
	}
}

// #501: the first gate over a resolved conflict was killed, so the unit gate
// after it never ran and nothing tested the resolution. The push still holds over
// the kill, but the gates after it run over the resolved tree.
func TestReviewRunsTheGatesAfterAPostRebaseGateKilledTwice(t *testing.T) {
	h, repo := handedOff(t, "PROJ-10")
	repo.Conflict("proj-10")
	resolvesConflicts(h, repo)
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.Contains(s.Label, "postrebase") && s.Command == "pnpm lint" {
			return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
		}
		return session.Outcome{}
	}
	cfg := stageCfg()
	cfg.Gates = []config.Gate{{Name: "lint", Command: "pnpm lint"}, {Name: "unit", Command: "pnpm test"}}

	res := Review(h, cfg, stageLog(t, "PROJ-10"), Args{Identifier: "PROJ-10"})

	if res.OK {
		t.Fatalf("a re-gate with a gate killed twice ships nothing, got %+v", res)
	}
	ran := false
	for _, s := range h.Shells {
		ran = ran || (strings.Contains(s.Label, "postrebase") && strings.HasSuffix(s.Label, "-unit"))
	}
	if !ran {
		t.Errorf("the unit gate after the killed lint never ran over the resolution: %v", h.Shells)
	}
	assertNothingPushed(t, h, repo)
}
