package ci

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type pollResult struct {
	v      Verdict
	checks []Check
	err    error
}

// fakeDriver scripts a sequence of Poll outcomes (the last repeats once the
// script is exhausted) and records every effect, so WatchAndFix's control flow
// is exercised without touching gh or the sandbox.
type fakeDriver struct {
	polls     []pollResult
	pollIdx   int
	pollCalls int

	// diffEmpty is what DiffEmpty() reports — the zero-net-diff short-circuit signal
	// WatchAndFix consults before its first poll (BEH-602). Defaults false so every
	// existing test exercises the normal watch.
	diffEmpty bool

	// docsOnly is what DocsOnly() reports — the docs-only short-circuit signal
	// WatchAndFix consults before its first poll (BEH-687). Defaults false so every
	// existing test exercises the normal watch.
	docsOnly bool

	reruns, fixes, pushes, awaits int
	rerunErr, fixErr, awaitErr    error
	// fixErrs, when set, is what each Fix call returns in turn (the last repeats);
	// it overrides fixErr.
	fixErrs []error

	mergeState MergeVerdict // verdict d.MergeState() reports (zero = MergeUnknown)
	mergeErr   error
	merges     []MergeVerdict // scripted MergeState sequence (last repeats); overrides mergeState
	mergeIdx   int

	// BEH-570 reactive auto-rebase: RebaseOntoBase's scripted verdict/error + a count.
	rebaseVerdict RebaseVerdict
	rebaseErr     error
	rebases       int

	clock   *fakeClock
	fixCost time.Duration

	// flakeSteps is what RecordFlake reports: each washed-out check's failing step
	// (#371). flakeRecords counts the calls and flakeRecorded keeps their checks.
	flakeSteps    map[string]string
	flakeRecords  int
	flakeRecorded []Check

	// narrated is every run-log line the watch wrote through Narrate (#397), and
	// fixRedOnRerun is the redOnRerun flag each Fix call got.
	narrated      []string
	fixRedOnRerun []bool

	// deterministic is what Deterministic reports (#538), and fixDeterministic is
	// the Red.Deterministic each Fix call got.
	deterministic    string
	fixDeterministic []string
}

func (d *fakeDriver) Poll() (Verdict, []Check, error) {
	d.pollCalls++
	r := d.polls[d.pollIdx]
	if d.pollIdx < len(d.polls)-1 {
		d.pollIdx++
	}
	return r.v, r.checks, r.err
}
func (d *fakeDriver) DiffEmpty() bool              { return d.diffEmpty }
func (d *fakeDriver) DocsOnly() bool               { return d.docsOnly }
func (d *fakeDriver) Rerun([]Check) error          { d.reruns++; return d.rerunErr }
func (d *fakeDriver) Deterministic([]Check) string { return d.deterministic }
func (d *fakeDriver) Fix(_ []Check, red Red) error {
	d.fixes++
	d.fixRedOnRerun = append(d.fixRedOnRerun, red.OnRerun)
	d.fixDeterministic = append(d.fixDeterministic, red.Deterministic)
	if d.clock != nil {
		d.clock.sleep(d.fixCost)
	}
	if len(d.fixErrs) > 0 {
		return d.fixErrs[min(d.fixes, len(d.fixErrs))-1]
	}
	return d.fixErr
}
func (d *fakeDriver) RecordFlake(failed []Check) map[string]string {
	d.flakeRecords++
	d.flakeRecorded = failed
	return d.flakeSteps
}
func (d *fakeDriver) Narrate(line string) { d.narrated = append(d.narrated, line) }
func (d *fakeDriver) Push() error         { d.pushes++; return nil }
func (d *fakeDriver) AwaitHeadRun() error { d.awaits++; return d.awaitErr }
func (d *fakeDriver) MergeState() (MergeVerdict, error) {
	if d.mergeErr != nil {
		return MergeUnknown, d.mergeErr
	}
	if len(d.merges) > 0 {
		v := d.merges[d.mergeIdx]
		if d.mergeIdx < len(d.merges)-1 {
			d.mergeIdx++
		}
		return v, nil
	}
	return d.mergeState, nil
}
func (d *fakeDriver) RebaseOntoBase() (RebaseVerdict, error) {
	d.rebases++
	return d.rebaseVerdict, d.rebaseErr
}

func failChecks() []Check { return []Check{{Name: "lint", Bucket: BucketFail}} }

func testWatchCfg() Config { return Config{MaxFixAttempts: 2, Budget: time.Hour} }

// BEH-602/BEH-604: a pushed branch byte-identical to origin/main has nothing for CI
// to validate that main hasn't already validated — polling it burns the whole poll
// budget on a PR that can never meaningfully go green (the PR #642 waste). WatchAndFix
// must short-circuit to the recommend-close disposition BEFORE the first poll. Scripted
// with NO polls so any poll attempt panics — proving the watch never started.
func TestWatchShortCircuitsZeroDiffBranch(t *testing.T) {
	d := &fakeDriver{diffEmpty: true}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("a zero-diff branch is not a green ship; want !OK, got %+v", out)
	}
	if !out.RecommendClose {
		t.Fatalf("a zero-diff branch must recommend close; got %+v", out)
	}
	if d.pollCalls != 0 {
		t.Fatalf("expected no poll on a zero-diff branch (short-circuit before the watch); got %d", d.pollCalls)
	}
}

// The short-circuit must not fire on a real diff: a branch that changes something
// proceeds into the normal watch (and polls) exactly as before.
func TestWatchDoesNotShortCircuitOnRealDiff(t *testing.T) {
	d := &fakeDriver{diffEmpty: false, polls: []pollResult{{v: Passed}}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK || out.RecommendClose {
		t.Fatalf("a real-diff green branch should pass normally; got %+v", out)
	}
	if d.pollCalls == 0 {
		t.Fatalf("expected the normal watch to poll on a real-diff branch")
	}
}

// BEH-687: a docs-only diff (root markdown / docs/**, nothing a gate or CI job reads)
// cannot break CI, so polling the full job just burns the poll budget on a change that
// can never fail it. WatchAndFix must short-circuit to a green ship BEFORE the first
// poll. Scripted with NO polls so any poll attempt panics — proving the watch never
// started — and a clean merge state so the mergeability gate passes.
func TestWatchShortCircuitsDocsOnlyBranch(t *testing.T) {
	d := &fakeDriver{docsOnly: true, mergeState: MergeClean}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("a docs-only branch is a trivially-mergeable green ship; want OK, got %+v", out)
	}
	if out.RecommendClose {
		t.Fatalf("a docs-only branch has a real diff to ship — must NOT recommend close; got %+v", out)
	}
	if d.pollCalls != 0 {
		t.Fatalf("expected no poll on a docs-only branch (short-circuit before the watch); got %d", d.pollCalls)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("a docs-only branch must not rerun/fix anything; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
}

// The docs-only pass is still mergeability-gated, exactly like the wedged-ready case:
// a docs-only branch that genuinely conflicts with base (main moved underneath it) and
// cannot be auto-rebased is NOT shippable, so the short-circuit must route through the
// same greenOutcome merge gate rather than blindly passing.
func TestWatchDocsOnlyStillGatedOnMergeability(t *testing.T) {
	d := &fakeDriver{docsOnly: true, mergeState: MergeConflicting, rebaseVerdict: RebaseConflict}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("a docs-only branch with a genuine merge conflict is not shippable; got %+v", out)
	}
	if d.pollCalls != 0 {
		t.Fatalf("still no poll — the short-circuit fires before the watch; got %d", d.pollCalls)
	}
}

func TestWatchGreenOnFirstPoll(t *testing.T) {
	d := &fakeDriver{polls: []pollResult{{v: Passed}}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK, got %+v", out)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("no rerun/fix expected on green CI; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
}

func TestWatchBlocksGreenCIOnGenuineContentConflict(t *testing.T) {
	// Green checks but the PR has a GENUINE content conflict with base — the
	// auto-rebase can't apply cleanly. The harness must report not-passing (distinct
	// from a check failure), must not try to code-fix it (a merge conflict is a rebase
	// problem), and must have attempted exactly one rebase before deferring to a human.
	d := &fakeDriver{
		polls:         []pollResult{{v: Passed}},
		mergeState:    MergeConflicting,
		rebaseVerdict: RebaseConflict,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK on a genuine content conflict despite green CI, got %+v", out)
	}
	if d.rebases != 1 {
		t.Fatalf("rebases = %d, want exactly 1 (try the auto-rebase before deferring)", d.rebases)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("a merge conflict must not trigger rerun/fix; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
	r := strings.ToLower(out.Reason)
	if !strings.Contains(r, "conflict") && !strings.Contains(r, "merge") {
		t.Fatalf("reason %q should name the merge conflict, distinct from a check failure", out.Reason)
	}
}

func TestWatchAutoRebasesStaleBaseConflict(t *testing.T) {
	// Green checks, but main moved underneath the branch so the PR reads CONFLICTING.
	// It is NOT a genuine content conflict — the rebase applies cleanly and is
	// re-pushed — so after CI re-runs green on the rebased commit and merge reads
	// clean, the watch passes WITHOUT human intervention (the BEH-570 dead-end).
	d := &fakeDriver{
		polls:         []pollResult{{v: Passed}},
		merges:        []MergeVerdict{MergeConflicting, MergeClean},
		rebaseVerdict: RebaseClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK after auto-rebasing a stale-base conflict, got %+v", out)
	}
	if d.rebases != 1 {
		t.Fatalf("rebases = %d, want exactly 1", d.rebases)
	}
	if d.awaits != 1 {
		t.Fatalf("awaits = %d, want 1 (must confirm CI re-ran on the rebased HEAD)", d.awaits)
	}
	if d.fixes != 0 {
		t.Fatalf("fixes = %d, want 0 (a rebase is not a code fix)", d.fixes)
	}
}

func TestWatchGivesUpAfterRepeatedRebaseConflicts(t *testing.T) {
	// main keeps moving: every rebase applies cleanly but the merge re-reads
	// CONFLICTING each time. The watch must not chase main forever — it caps the
	// auto-rebase attempts and then defers to a human.
	d := &fakeDriver{
		polls:         []pollResult{{v: Passed}},
		mergeState:    MergeConflicting, // never clears
		rebaseVerdict: RebaseClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK once the rebase cap is hit, got %+v", out)
	}
	if d.rebases != maxRebaseAttempts {
		t.Fatalf("rebases = %d, want the cap %d", d.rebases, maxRebaseAttempts)
	}
	if !strings.Contains(strings.ToLower(out.Reason), "conflict") {
		t.Fatalf("reason %q should name the merge conflict", out.Reason)
	}
}

func TestWatchSurfacesRebaseError(t *testing.T) {
	// The auto-rebase/re-push errored (a gh/git failure, not a content conflict):
	// surface it and keep the PR for a human rather than silently passing.
	d := &fakeDriver{
		polls:      []pollResult{{v: Passed}},
		mergeState: MergeConflicting,
		rebaseErr:  errors.New("force-with-lease push rejected"),
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK when the auto-rebase errors, got %+v", out)
	}
	if !strings.Contains(out.Reason, "force-with-lease push rejected") {
		t.Fatalf("reason %q should surface the rebase error", out.Reason)
	}
}

func TestWatchReportsCIRedAfterRebase(t *testing.T) {
	// A stale-base conflict rebases cleanly, but CI comes back RED on the rebased
	// commit (the new base genuinely broke the build). That is now a real failure to
	// report, distinct from the merge-conflict outcome.
	d := &fakeDriver{
		polls: []pollResult{
			{v: Passed},                       // initial green that triggers greenOutcome
			{v: Failed, checks: failChecks()}, // post-rebase re-poll is red
		},
		mergeState:    MergeConflicting,
		rebaseVerdict: RebaseClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK when CI is red on the rebased commit, got %+v", out)
	}
	if d.rebases != 1 {
		t.Fatalf("rebases = %d, want 1", d.rebases)
	}
	if len(out.Failing) == 0 {
		t.Fatal("expected the failing checks reported for the operator")
	}
}

func TestWatchGreenCIWithCleanMergePasses(t *testing.T) {
	// Green checks and a clean merge → the existing pass, unchanged.
	d := &fakeDriver{
		polls:      []pollResult{{v: Passed}},
		mergeState: MergeClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK on green CI + clean merge, got %+v", out)
	}
}

func TestWatchGreenCIDegradesOnMergeStateError(t *testing.T) {
	// An unreadable merge state must not fail an otherwise-green PR — it degrades
	// to the green pass (mirrors the checks-unobservable degrade philosophy).
	d := &fakeDriver{
		polls:    []pollResult{{v: Passed}},
		mergeErr: errors.New("gh pr view: boom"),
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK (merge state unreadable, CI green), got %+v", out)
	}
}

func TestWatchFlakeResolvedByRerun(t *testing.T) {
	// Fail, then green after the single flake re-run — no code fix should happen.
	d := &fakeDriver{polls: []pollResult{
		{v: Failed, checks: failChecks()},
		{v: Passed},
	}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK after flake re-run, got %+v", out)
	}
	if d.reruns != 1 {
		t.Fatalf("reruns = %d, want exactly 1 flake re-run", d.reruns)
	}
	if d.fixes != 0 {
		t.Fatalf("fixes = %d, want 0 (re-run resolved it)", d.fixes)
	}
}

// #357: a flake the re-run washes out must still be named, or the retrospective
// reading run.jsonl cannot tell a one-off infra blip from a check that flakes on
// every PR. The first poll's failed checks land in the outcome's Reason, which
// every caller writes to the run log; a passing check on that poll is not named.
func TestWatchFlakeResolvedByRerunNamesTheFlakedChecks(t *testing.T) {
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: []Check{
				{Name: "lint", Bucket: BucketFail},
				{Name: "build", Bucket: BucketPass},
				{Name: "e2e (chromium)", Bucket: BucketFail},
			}},
			{v: Passed},
		},
		mergeState: MergeClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	want := "CI green after re-running the failed checks (flake: lint, e2e (chromium))"
	if !out.OK || out.Reason != want {
		t.Fatalf("outcome = %+v, want OK with reason %q", out, want)
	}
}

// #357: the flake stays named when the green-after-re-run pass is then sunk by a
// merge conflict with base, since that reason replaces the green one.
func TestWatchFlakeThenMergeConflictStillNamesTheFlakedChecks(t *testing.T) {
	d := &fakeDriver{
		polls:         []pollResult{{v: Failed, checks: failChecks()}, {v: Passed}},
		mergeState:    MergeConflicting,
		rebaseVerdict: RebaseConflict,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK || !strings.HasPrefix(out.Reason, mergeConflictReason) || !strings.Contains(out.Reason, "flake: lint") {
		t.Fatalf("outcome = %+v, want the merge conflict with the flaked check named", out)
	}
}

// #371: a washed-out flake is recorded before the watch reports green, and the
// flake: reason names each check's failing step, so a retrospective that cannot
// reach the remote can tell a network blip from a flaky test. A check whose step
// the record could not find is still named on its own.
func TestWatchFlakeResolvedByRerunNamesTheFailingStep(t *testing.T) {
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: []Check{
				{Name: "lint", Bucket: BucketFail},
				{Name: "build", Bucket: BucketPass},
				{Name: "e2e (chromium)", Bucket: BucketFail},
			}},
			{v: Passed},
		},
		mergeState: MergeClean,
		flakeSteps: map[string]string{"lint": "Run golangci-lint"},
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	want := "CI green after re-running the failed checks (flake: lint / Run golangci-lint, e2e (chromium))"
	if !out.OK || out.Reason != want {
		t.Fatalf("outcome = %+v, want OK with reason %q", out, want)
	}
	if d.flakeRecords != 1 || len(d.flakeRecorded) != 2 {
		t.Fatalf("RecordFlake calls = %d over %v, want one call over the two failed checks", d.flakeRecords, d.flakeRecorded)
	}
}

// #371: only a re-run that washes the red out is a flake to record. A red that
// survives the re-run goes to the fix loop, and a first-poll green has nothing to
// record.
func TestWatchRecordsNoFlakeWhenNothingWashedOut(t *testing.T) {
	for name, polls := range map[string][]pollResult{
		"green first poll":    {{v: Passed}},
		"red after the rerun": {{v: Failed, checks: failChecks()}, {v: Failed, checks: failChecks()}, {v: Passed}},
	} {
		d := &fakeDriver{polls: polls, mergeState: MergeClean}
		WatchAndFix(d, testWatchCfg(), newFakeClock().now)
		if d.flakeRecords != 0 {
			t.Errorf("%s: RecordFlake calls = %d, want 0", name, d.flakeRecords)
		}
	}
}

// #397: a red the flake re-run did not wash out went from "watching CI" straight to
// "launching auto-fix session 1" in the run log, and the fix session never learned
// the check had failed twice on the same commit. The watch narrates the re-run checks
// and tells each fix over that commit so; a fix after a pushed one answers CI on a
// new commit, which no re-run touched. A refused fix pushes nothing, so the next
// attempt still answers the re-run commit.
func TestWatchNarratesARedRerunAndTellsTheFixItFailedTwice(t *testing.T) {
	lint := Check{Name: "lint", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/100/job/2"}
	e2e := Check{Name: "e2e (chromium)", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/101/job/7"}
	build := Check{Name: "build", Bucket: BucketPass, Link: "https://github.com/o/r/actions/runs/100/job/3"}
	refused := fmt.Errorf("%w: merge gate red", ErrFixRefused)
	for name, tc := range map[string]struct {
		fixErrs []error
		want    []bool
	}{
		"pushed fix":  {fixErrs: []error{nil}, want: []bool{true, false}},
		"refused fix": {fixErrs: []error{refused, nil}, want: []bool{true, true, false}},
	} {
		d := &fakeDriver{
			polls: []pollResult{
				{v: Failed, checks: []Check{lint, build, e2e}},
				{v: Failed, checks: []Check{lint, build, e2e}},
				{v: Failed, checks: []Check{lint, build}},
				{v: Passed},
			},
			fixErrs:    tc.fixErrs,
			mergeState: MergeClean,
		}
		WatchAndFix(d, Config{MaxFixAttempts: 3, Budget: time.Hour}, newFakeClock().now)
		want := "CI still red after re-running the failed checks (lint, e2e (chromium)) — treating as real"
		if len(d.narrated) != 1 || d.narrated[0] != want {
			t.Errorf("%s: narrated %q, want just %q", name, d.narrated, want)
		}
		if fmt.Sprint(d.fixRedOnRerun) != fmt.Sprint(tc.want) {
			t.Errorf("%s: Fix redOnRerun = %v, want %v", name, d.fixRedOnRerun, tc.want)
		}
	}
}

// #397: a re-run check that went green washed out, so the narration names only the
// check that failed twice, not every check the watch re-ran.
func TestWatchNarratesOnlyTheChecksRedOnTheRerun(t *testing.T) {
	lint := Check{Name: "lint", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/100/job/2"}
	e2e := Check{Name: "e2e", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/101/job/7"}
	lintGreen := Check{Name: "lint", Bucket: BucketPass, Link: lint.Link}
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: []Check{lint, e2e}},
			{v: Failed, checks: []Check{lintGreen, e2e}},
			{v: Passed},
		},
		mergeState: MergeClean,
	}
	WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	want := "CI still red after re-running the failed checks (e2e) — treating as real"
	if len(d.narrated) != 1 || d.narrated[0] != want {
		t.Errorf("narrated %q, want just %q", d.narrated, want)
	}
	if fmt.Sprint(d.fixRedOnRerun) != "[true]" {
		t.Errorf("Fix redOnRerun = %v, want [true]", d.fixRedOnRerun)
	}
}

// #397: a failed check with no Actions run behind it cannot be re-run, so a red
// second poll says nothing about a re-run: nothing is narrated and the fix is not
// told the check failed twice.
func TestWatchClaimsNoRedRerunWhenNothingCouldBeRerun(t *testing.T) {
	d := &fakeDriver{
		polls:      []pollResult{{v: Failed, checks: failChecks()}, {v: Failed, checks: failChecks()}, {v: Passed}},
		mergeState: MergeClean,
	}
	WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if len(d.narrated) != 0 {
		t.Errorf("narrated %q for checks with no Actions run, want nothing", d.narrated)
	}
	if fmt.Sprint(d.fixRedOnRerun) != "[false]" {
		t.Errorf("Fix redOnRerun = %v, want [false]", d.fixRedOnRerun)
	}
}

func TestWatchRealFailureFixedOnFirstAttempt(t *testing.T) {
	// Fail, still fail after re-run (real), then green after one fix+push.
	d := &fakeDriver{polls: []pollResult{
		{v: Failed, checks: failChecks()},
		{v: Failed, checks: failChecks()},
		{v: Passed},
	}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK after fix, got %+v", out)
	}
	if d.reruns != 1 {
		t.Fatalf("reruns = %d, want 1", d.reruns)
	}
	if d.fixes != 1 || d.pushes != 1 {
		t.Fatalf("fix=%d push=%d, want 1/1", d.fixes, d.pushes)
	}
}

func TestWatchExhaustsAttemptsAndReportsFailing(t *testing.T) {
	// Never recovers — fix loop runs MaxFixAttempts then gives up, keeping the PR.
	d := &fakeDriver{polls: []pollResult{{v: Failed, checks: failChecks()}}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK on exhaustion, got %+v", out)
	}
	if d.fixes != 2 {
		t.Fatalf("fixes = %d, want MaxFixAttempts (2)", d.fixes)
	}
	if len(out.Failing) == 0 {
		t.Fatal("expected the last failing checks reported for the operator")
	}
}

func TestWatchStopsFixingWhenBudgetSpent(t *testing.T) {
	// Budget only fits one fix attempt even though MaxFixAttempts is 5.
	clock := newFakeClock()
	d := &fakeDriver{
		polls:   []pollResult{{v: Failed, checks: failChecks()}},
		clock:   clock,
		fixCost: 40 * time.Minute, // one fix overshoots the 30-min budget
	}
	out := WatchAndFix(d, Config{MaxFixAttempts: 5, Budget: 30 * time.Minute}, clock.now)
	if out.OK {
		t.Fatalf("expected non-OK, got %+v", out)
	}
	if d.fixes != 1 {
		t.Fatalf("fixes = %d, want 1 (budget cut it short)", d.fixes)
	}
}

func TestWatchReportsPollTimeout(t *testing.T) {
	d := &fakeDriver{polls: []pollResult{{v: Pending, checks: []Check{{Name: "build", Bucket: BucketPending}}, err: ErrPollTimeout}}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK on poll timeout, got %+v", out)
	}
	if !strings.Contains(strings.ToLower(out.Reason), "terminal") && !strings.Contains(strings.ToLower(out.Reason), "settle") {
		t.Fatalf("reason %q should explain CI never settled", out.Reason)
	}
}

func TestWatchReportsPollStalled(t *testing.T) {
	d := &fakeDriver{polls: []pollResult{{v: Pending, checks: []Check{{Name: "deploy", Bucket: BucketPending}}, err: ErrPollStalled}}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK on a stalled poll, got %+v", out)
	}
	if !strings.Contains(strings.ToLower(out.Reason), "stall") {
		t.Fatalf("reason %q should explain CI stalled while pending", out.Reason)
	}
	// The detector cannot actually distinguish a wedge from a slow run, so the message
	// must hedge ("may") rather than assert a wedge as fact (BEH-620).
	if !strings.Contains(strings.ToLower(out.Reason), "may") {
		t.Fatalf("reason %q should hedge (a wedge is possible, not confirmed)", out.Reason)
	}
	if len(out.Failing) == 0 {
		t.Fatal("expected the wedged checks carried for the operator report")
	}
}

// A wedged-ready poll (real gates green, only a merge-queue/main-only EXPECTED context
// pending) is a SUCCESS, not a stall: the PR has validated everything that will run on
// it and is ready for the merge queue. WatchAndFix must report OK with a distinct
// ready-for-merge-queue reason, never code-fix it, and still confirm mergeability
// (the merge-state gate runs) (BEH-614).
func TestWatchPassesWedgedReadyAsReadyForMergeQueue(t *testing.T) {
	checks := []Check{
		{Name: "lint", Bucket: BucketPass},
		{Name: "merge-queue-gate", Bucket: BucketPending, State: StateExpected},
	}
	d := &fakeDriver{
		polls:      []pollResult{{v: Pending, checks: checks, err: ErrWedgedReadyForMergeQueue}},
		mergeState: MergeClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("a wedged-ready PR is a green ship; want OK, got %+v", out)
	}
	if d.fixes != 0 || d.reruns != 0 {
		t.Fatalf("must not fix/rerun a wedged-ready PR; got fix=%d rerun=%d", d.fixes, d.reruns)
	}
	low := strings.ToLower(out.Reason)
	if !strings.Contains(low, "merge queue") {
		t.Fatalf("reason %q should name the ready-for-merge-queue disposition", out.Reason)
	}
}

// The wedged-ready pass is still gated on mergeability: if main moved underneath the
// branch into a genuine content conflict, it must NOT be reported as a clean ship.
func TestWatchWedgedReadyStillGatesOnMergeConflict(t *testing.T) {
	checks := []Check{
		{Name: "lint", Bucket: BucketPass},
		{Name: "merge-queue-gate", Bucket: BucketPending, State: StateExpected},
	}
	d := &fakeDriver{
		polls:         []pollResult{{v: Pending, checks: checks, err: ErrWedgedReadyForMergeQueue}},
		mergeState:    MergeConflicting,
		rebaseVerdict: RebaseConflict,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("a wedged-ready PR with a genuine merge conflict is not shippable; got %+v", out)
	}
}

// The wedged-ready sentinel is honoured INSIDE the auto-rebase loop too: a stale-base
// wedged-ready PR rebases cleanly, comes back wedged-ready on the rebased HEAD, and
// once the merge re-reads clean it still ships — the sentinel must not be mistaken for
// "CI red after rebase" (BEH-614 × BEH-570).
func TestWatchWedgedReadyHonouredAfterAutoRebase(t *testing.T) {
	checks := []Check{
		{Name: "lint", Bucket: BucketPass},
		{Name: "merge-queue-gate", Bucket: BucketPending, State: StateExpected},
	}
	wedged := pollResult{v: Pending, checks: checks, err: ErrWedgedReadyForMergeQueue}
	d := &fakeDriver{
		polls:         []pollResult{wedged, wedged},
		merges:        []MergeVerdict{MergeConflicting, MergeClean},
		rebaseVerdict: RebaseClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("wedged-ready after a clean auto-rebase is a ship; got %+v", out)
	}
	if d.rebases != 1 {
		t.Fatalf("rebases = %d, want exactly 1", d.rebases)
	}
	if d.awaits != 1 {
		t.Fatalf("awaits = %d, want 1 (must confirm CI re-ran on the rebased HEAD)", d.awaits)
	}
	if d.fixes != 0 {
		t.Fatalf("fixes = %d, want 0 (a wedged-ready PR is never code-fixed)", d.fixes)
	}
}

func TestWatchSurfacesRerunError(t *testing.T) {
	boom := errors.New("gh run rerun: not found")
	d := &fakeDriver{
		polls:    []pollResult{{v: Failed, checks: failChecks()}},
		rerunErr: boom,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK, got %+v", out)
	}
	if d.fixes != 0 {
		t.Fatalf("fixes = %d, want 0 (re-run errored before any fix)", d.fixes)
	}
	if len(out.Failing) == 0 {
		t.Fatal("expected the failing checks reported")
	}
}

// #466: GitHub refused the checks poll's credentials, with a 403 (a token that
// cannot read check runs, BEH-476) or a 401 (bad credentials, BEH-627). The watch
// read no CI state at all, so it is no pass: it ends not OK and AuthFailed, with
// no re-run and no fix, and a reason that names the refusal.
func TestWatchFailsWhenGitHubRefusesTheChecksPoll(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"403 resource not accessible": {errChecksUnobservable, "unobservable"},
		"401 bad credentials":         {errChecksUnauthenticated, "not authenticated"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := &fakeDriver{polls: []pollResult{{v: Pending, err: tc.err}}}
			out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
			if out.OK || !out.AuthFailed || out.PollFault || out.Pending {
				t.Fatalf("want a non-OK AuthFailed outcome, got %+v", out)
			}
			if d.reruns != 0 || d.fixes != 0 {
				t.Fatalf("a refused poll must not re-run or fix; got rerun=%d fix=%d", d.reruns, d.fixes)
			}
			if !strings.Contains(out.Reason, tc.want) || strings.Contains(out.Reason, "PR was pushed OK") {
				t.Fatalf("reason %q should contain %q and not read as a pass", out.Reason, tc.want)
			}
		})
	}
}

// badCredentialsStderr is gh's stderr when GitHub answers the checks poll with
// HTTP 401, as in BEH-627 and #466.
const badCredentialsStderr = "Try authenticating with: gh auth login -h github.com: HTTP 401: Bad credentials (https://api.github.com/graphql)"

// refusedChecksRunner is a `gh pr checks` runner that GitHub answers with a 401
// for the first n calls (n < 0: forever), then green checks JSON. It counts its
// calls.
func refusedChecksRunner(n int, calls *int) func() ([]byte, []byte, error) {
	return func() ([]byte, []byte, error) {
		*calls++
		if n < 0 || *calls <= n {
			return nil, []byte(badCredentialsStderr), errors.New("exit status 1")
		}
		return []byte(`[{"name":"check","bucket":"pass","state":"SUCCESS","link":""}]`), nil, nil
	}
}

// #466, replaying the incident: the first checks poll was refused with a 401,
// and a run ten minutes later authenticated. The watch polls once more before it
// gives up, gh reading its credentials afresh, so a refusal that has cleared reads
// CI's verdict in the same run.
func TestWatchRetriesARefusedChecksPollOnce(t *testing.T) {
	calls := 0
	d := newGhPollDriver(refusedChecksRunner(1, &calls))
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK || out.Reason != "CI is green" || calls != 2 {
		t.Fatalf("outcome = %+v after %d polls, want OK with \"CI is green\" on the retry", out, calls)
	}

	calls = 0
	d = newGhPollDriver(refusedChecksRunner(-1, &calls))
	out = WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK || !out.AuthFailed || calls != 2 {
		t.Fatalf("outcome = %+v after %d polls, want AuthFailed after one retry", out, calls)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("a refused poll must not re-run or fix; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
}

func TestWatchSurfacesFixError(t *testing.T) {
	boom := errors.New("sandbox fix session crashed")
	d := &fakeDriver{
		polls:  []pollResult{{v: Failed, checks: failChecks()}, {v: Failed, checks: failChecks()}},
		fixErr: boom,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK, got %+v", out)
	}
	if !strings.Contains(out.Reason, "sandbox fix session crashed") {
		t.Fatalf("reason %q should surface the fix error", out.Reason)
	}
}

// #259: a fix the caller refused before the push (the harness's own gate over its
// merge with origin/main went red) pushes nothing, polls nothing, and spends its
// attempt; the next attempt runs at once, and the one after it is pushed.
func TestWatchRetriesARefusedFixWithoutPushingIt(t *testing.T) {
	refused := fmt.Errorf("gate red over the merge: %w", ErrFixRefused)
	d := &fakeDriver{
		polls:   []pollResult{{v: Failed, checks: failChecks()}, {v: Failed, checks: failChecks()}, {v: Passed}},
		fixErrs: []error{refused, nil},
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("the second, accepted fix goes green, got %+v", out)
	}
	if d.fixes != 2 || d.pushes != 1 || d.awaits != 1 {
		t.Fatalf("fixes=%d pushes=%d awaits=%d, want 2/1/1: the refused fix is never pushed", d.fixes, d.pushes, d.awaits)
	}
	if d.pollCalls != 3 {
		t.Errorf("polls = %d, want 3: nothing is polled after a refused fix", d.pollCalls)
	}
}

// A refused fix spends an attempt, and a watch whose last attempt was refused
// says why it pushed nothing.
func TestWatchRefusedOnEveryAttemptPushesNothing(t *testing.T) {
	refused := fmt.Errorf("gate red over the merge: %w", ErrFixRefused)
	d := &fakeDriver{
		polls:   []pollResult{{v: Failed, checks: failChecks()}},
		fixErrs: []error{refused},
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK || d.pushes != 0 || d.fixes != 2 {
		t.Fatalf("want !OK with 2 fixes and no push, got %+v fixes=%d pushes=%d", out, d.fixes, d.pushes)
	}
	if !strings.Contains(out.Reason, "gate red over the merge") || len(out.Failing) == 0 {
		t.Errorf("the reason names the refusal and the failing checks are kept, got %+v", out)
	}
}

// #508: a fix accepted over a PR that already conflicts with origin/main is
// pushed, but GitHub runs no CI on a conflicting PR, so the watch waits for no CI
// run and polls nothing: it ends with the fix pushed and says why.
func TestWatchPushesAnUnwatchedFixAndStops(t *testing.T) {
	unwatched := fmt.Errorf("the PR head already conflicts with origin/main: %w", ErrPushUnwatched)
	d := &fakeDriver{
		polls:   []pollResult{{v: Failed, checks: failChecks()}, {v: Failed, checks: failChecks()}},
		fixErrs: []error{unwatched},
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("an unwatched fix is no green CI, got %+v", out)
	}
	if d.fixes != 1 || d.pushes != 1 || d.awaits != 0 || d.pollCalls != 2 {
		t.Fatalf("fixes=%d pushes=%d awaits=%d polls=%d, want 1/1/0/2: pushed, and CI neither awaited nor polled", d.fixes, d.pushes, d.awaits, d.pollCalls)
	}
	if !strings.Contains(out.Reason, "already conflicts with origin/main") || len(out.Failing) == 0 {
		t.Errorf("the reason says why the fix went unwatched and the failing checks are kept, got %+v", out)
	}
}

func TestWatchDefersOnSpendingCapAbort(t *testing.T) {
	// The auto-fix session died on an active spending cap (BEH-571): it could not
	// run, so the red is not a code defect or unfixable CI — the cap resets and a
	// re-dispatch would proceed. WatchAndFix must surface this as its own
	// retry-after-reset class (SpendingCapAbort + a distinct reason), NOT as a
	// generic "auto-fix session failed", and must not push a non-existent fix.
	d := &fakeDriver{
		polls:  []pollResult{{v: Failed, checks: failChecks()}, {v: Failed, checks: failChecks()}},
		fixErr: ErrSpendingCapActive,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK on a spending-cap abort, got %+v", out)
	}
	if !out.SpendingCapAbort {
		t.Fatalf("expected SpendingCapAbort=true, got %+v", out)
	}
	if !strings.Contains(out.Reason, "spending cap") || !strings.Contains(out.Reason, "retry after reset") {
		t.Fatalf("reason %q should name the retry-after-reset class", out.Reason)
	}
	if strings.Contains(out.Reason, "auto-fix session failed") {
		t.Fatalf("reason %q must not be the generic fix-failure wording", out.Reason)
	}
	if d.pushes != 0 {
		t.Fatalf("pushes = %d, want 0 (nothing was fixed to push)", d.pushes)
	}
}

func TestWatchDoesNotRefixWhileCIRunPredatesFix(t *testing.T) {
	// Real failure → fix → push, but CI hasn't started a run for the new commit yet
	// (AwaitHeadRun times out → the only red still showing is the prior run's stale
	// one). The loop must NOT launch a second fix against that stale failure; it stops
	// and keeps the PR for a human. This is the BEH-493 regression: a fast fix landing
	// before CI re-evaluates used to burn a whole no-op fix session.
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: failChecks()}, // initial
			{v: Failed, checks: failChecks()}, // still red after the flake re-run → real
		},
		awaitErr: ErrCIRerunTimeout,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK when CI hasn't re-run for the fix, got %+v", out)
	}
	if d.fixes != 1 {
		t.Fatalf("fixes = %d, want 1 (must not re-fix against a stale CI run)", d.fixes)
	}
	if d.awaits != 1 {
		t.Fatalf("awaits = %d, want 1 (loop must wait for CI to re-run after pushing)", d.awaits)
	}
}

func TestWatchWaitsForCIRerunThenPasses(t *testing.T) {
	// Real failure → fix → push → wait for CI to start the run for the new commit →
	// re-poll green. The wait must happen (awaits == 1) before the post-push poll.
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: failChecks()},
			{v: Failed, checks: failChecks()},
			{v: Passed},
		},
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK after waiting for the re-run, got %+v", out)
	}
	if d.fixes != 1 || d.pushes != 1 {
		t.Fatalf("fix=%d push=%d, want 1/1", d.fixes, d.pushes)
	}
	if d.awaits != 1 {
		t.Fatalf("awaits = %d, want 1 (must wait for CI before the post-push poll)", d.awaits)
	}
}

func TestWatchSurfacesAwaitHeadRunError(t *testing.T) {
	// A non-timeout AwaitHeadRun failure (a real gh/git failure while confirming the
	// re-run, not ErrCIRerunTimeout) is surfaced verbatim — the non-timeout branch of
	// ciRerunErrOutcome, distinct from the "CI never started a run" outcome.
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: failChecks()}, // initial
			{v: Failed, checks: failChecks()}, // still red after the flake re-run → real
		},
		awaitErr: errors.New("git rev-parse: boom"),
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("expected non-OK when confirming the re-run errors, got %+v", out)
	}
	if d.fixes != 1 {
		t.Fatalf("fixes = %d, want 1 (must not re-fix when the re-run check errors)", d.fixes)
	}
	if !strings.Contains(out.Reason, "boom") {
		t.Fatalf("reason %q should surface the await error", out.Reason)
	}
}

// #101: a poll that ends in ErrNoCIApplies (no workflow's `paths` filter matches the
// diff, so nothing ever registered) is a green ship with a reason that says why — not
// the "CI never reached a terminal state" failure the budget timeout reports. It never
// re-runs or fixes, and it still confirms mergeability.
func TestWatchPassesWhenNoCIApplies(t *testing.T) {
	noCI := fmt.Errorf("%w (no checks registered for abc123)", ErrNoCIApplies)
	d := &fakeDriver{
		polls:      []pollResult{{v: Passed, err: noCI}},
		mergeState: MergeClean,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("a PR no CI workflow applies to has nothing to fail; want OK, got %+v", out)
	}
	if !strings.Contains(out.Reason, "no CI workflow applies") || !strings.Contains(out.Reason, "abc123") {
		t.Fatalf("reason %q should say no CI applies and name the SHA", out.Reason)
	}
	if d.fixes != 0 || d.reruns != 0 {
		t.Fatalf("must not fix/rerun a PR with no CI; got fix=%d rerun=%d", d.fixes, d.reruns)
	}
}

// The no-CI pass is still gated on mergeability, like every other green.
func TestWatchNoCIAppliesStillGatesOnMergeConflict(t *testing.T) {
	d := &fakeDriver{
		polls:         []pollResult{{v: Passed, err: ErrNoCIApplies}},
		mergeState:    MergeConflicting,
		rebaseVerdict: RebaseConflict,
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK {
		t.Fatalf("a no-CI PR with a genuine merge conflict is not shippable; got %+v", out)
	}
}

// ghPollDriver runs the production GhDriver.Poll (classification + poll loop) over a
// scripted `gh pr checks` runner, with fakeDriver's scripted effects for the rest.
type ghPollDriver struct {
	*fakeDriver
	gh *GhDriver
}

func (d ghPollDriver) Poll() (Verdict, []Check, error) { return d.gh.Poll() }

// scriptedChecksRunner returns a `gh pr checks` runner that fails with the #194
// incident's dial timeout for the first n calls (n < 0: forever), then prints green
// checks JSON.
func scriptedChecksRunner(n int) func() ([]byte, []byte, error) {
	calls := 0
	return func() ([]byte, []byte, error) {
		calls++
		if n < 0 || calls <= n {
			return nil, []byte(`Post "https://api.github.com/graphql": dial tcp 140.82.112.6:443: connect: operation timed out`), errors.New("exit status 1")
		}
		return []byte(`[{"name":"check","bucket":"pass","state":"SUCCESS","link":""}]`), nil, nil
	}
}

func newGhPollDriver(runChecks func() ([]byte, []byte, error)) ghPollDriver {
	clock := newFakeClock()
	return ghPollDriver{
		fakeDriver: &fakeDriver{mergeState: MergeClean},
		gh: &GhDriver{
			pollCfg:   pollConfig{interval: 30 * time.Second, budget: 15 * time.Minute},
			runChecks: runChecks,
			localHead: func() (string, error) { return "c0ffee", nil },
			viewPR: func(string) ([]byte, []byte, error) {
				return []byte(`{"headRefOid":"c0ffee"}`), nil, nil
			},
			sleep: clock.sleep,
			now:   clock.now,
		},
	}
}

func TestWatchRetriesADialTimeoutThenPassesOnGreen(t *testing.T) {
	// #194: one `gh pr checks` poll timed out dialling GitHub, then CI answered
	// green. The blip must not end the watch as "CI did not go green".
	d := newGhPollDriver(scriptedChecksRunner(1))
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK || out.Reason != "CI is green" {
		t.Fatalf("outcome = %+v, want OK with \"CI is green\"", out)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("a network blip must not trigger rerun/fix; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
}

// graphQLServerErrorStderr is the one-off error GitHub's GraphQL API answered the
// #471 re-poll with: a server-side fault, not a verdict on CI.
const graphQLServerErrorStderr = "GraphQL: Something went wrong while executing your query. Please include `C3A4:2B1F:1D2E3F:1E2F3A:6745B2C1` when reporting this issue."

// #471, replayed: the PR's CI was red, a flake re-run left it red, and the fix
// session committed and was pushed. The re-poll got GitHub's GraphQL "Something
// went wrong" error once, then CI answered green. The server fault must be retried,
// so the pushed fix is watched to its green result rather than ending the run as
// "could not poll CI".
func TestWatchRetriesAGraphQLServerErrorOnTheRePollAfterAFix(t *testing.T) {
	calls := 0
	d := newGhPollDriver(func() ([]byte, []byte, error) {
		calls++
		switch calls {
		case 1, 2:
			return []byte(`[{"name":"check","bucket":"fail","state":"FAILURE","link":""}]`), nil, errors.New("exit status 8")
		case 3:
			return nil, []byte(graphQLServerErrorStderr), errors.New("exit status 1")
		}
		return []byte(`[{"name":"check","bucket":"pass","state":"SUCCESS","link":""}]`), nil, nil
	})
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.PollFault {
		t.Fatalf("outcome = %+v: a GraphQL server error must be retried, not end the watch as a poll fault", out)
	}
	if !out.OK || out.Reason == "" || strings.HasPrefix(out.Reason, "CI watch unavailable") {
		t.Fatalf("outcome = %+v, want OK on the green re-poll", out)
	}
	if d.fixes != 1 || calls != 4 {
		t.Fatalf("fixes=%d polls=%d, want one fix and the re-poll retried once", d.fixes, calls)
	}
}

func TestWatchFailsSoftWhenGitHubStaysUnreachable(t *testing.T) {
	// The network errors never clear. The PR is pushed and gate-green and no check
	// was seen to fail, so fail soft: OK, no rerun/fix, and a
	// reason that says CI could not be reached rather than that it went red.
	d := newGhPollDriver(scriptedChecksRunner(-1))
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK {
		t.Fatalf("expected OK (PR pushed, GitHub unreachable), got %+v", out)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("unreachable CI must not trigger rerun/fix; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
	if !strings.HasPrefix(out.Reason, "CI watch unavailable: network or server errors reaching GitHub") {
		t.Fatalf("reason %q should say CI watch is unavailable over network errors", out.Reason)
	}
	if !strings.Contains(out.Reason, "operation timed out") {
		t.Fatalf("reason %q should carry the last network error", out.Reason)
	}
}

func TestWatchFailsSoftWhenGhReportsTheHostOffline(t *testing.T) {
	// #266: the host lost its network right after a push, and every `gh pr checks`
	// poll printed gh's own offline message. That is CI unreachable, not CI red.
	d := newGhPollDriver(func() ([]byte, []byte, error) {
		return nil, []byte(ghOfflineStderr), errors.New("exit status 1")
	})
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.OK || !strings.HasPrefix(out.Reason, "CI watch unavailable: network or server errors reaching GitHub") {
		t.Fatalf("outcome = %+v, want OK with \"CI watch unavailable: network or server errors …\"", out)
	}
	if d.reruns != 0 || d.fixes != 0 {
		t.Fatalf("an offline host must not trigger rerun/fix; got rerun=%d fix=%d", d.reruns, d.fixes)
	}
}

// #383: the watch that could not run gh at all, and the one whose gh call failed
// for any other reason, never read CI's verdict. Both end as a poll fault — no
// re-run, no fix, and a reason that does not read as a red CI — so the operator can
// tell a tooling fault from a red build. A missing gh names the fix.
func TestWatchReportsAPollFaultApartFromARedCI(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"gh not on PATH": {fmt.Errorf("%w: %v", errGhMissing, `exec: "gh": executable file not found in $PATH`), "install gh"},
		"gh failed":      {errors.New("gh pr checks failed: exit status 1: HTTP 500"), "polling CI failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := &fakeDriver{polls: []pollResult{{v: Pending, err: tc.err}}}
			out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
			if out.OK || !out.PollFault {
				t.Fatalf("want a non-OK poll fault, got %+v", out)
			}
			if d.reruns != 0 || d.fixes != 0 {
				t.Fatalf("a poll fault must not re-run or fix; got rerun=%d fix=%d", d.reruns, d.fixes)
			}
			if !strings.Contains(out.Reason, tc.want) {
				t.Fatalf("reason %q should contain %q", out.Reason, tc.want)
			}
		})
	}

	// A red CI the auto-fix could not turn green is not a poll fault.
	d := &fakeDriver{polls: []pollResult{{v: Failed, checks: failChecks()}}}
	cfg := testWatchCfg()
	cfg.MaxFixAttempts = 0
	if out := WatchAndFix(d, cfg, newFakeClock().now); out.OK || out.PollFault {
		t.Fatalf("a red CI must be non-OK and not a poll fault, got %+v", out)
	}
}

// #421: the auto-fix passed every local gate and was pushed, and its CI was still
// running when the poll budget ran out. The verdict is unknown, not red, so the
// outcome says so as its own class: Pending, apart from a red CI and a poll fault.
func TestWatchReportsCIPendingPastThePollBudgetApartFromARedCI(t *testing.T) {
	pending := []Check{{Name: "linting_and_tests", Bucket: BucketPending}, {Name: "build", Bucket: BucketPass}}
	d := &fakeDriver{polls: []pollResult{
		{v: Failed, checks: failChecks()},
		{v: Failed, checks: failChecks()},
		{v: Pending, checks: pending, err: ErrPollTimeout},
	}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK || !out.Pending || out.PollFault {
		t.Fatalf("want a non-OK Pending outcome, not a poll fault, got %+v", out)
	}
	if d.pushes != 1 || d.fixes != 1 {
		t.Fatalf("pushes=%d fixes=%d, want the one pushed fix and no second session", d.pushes, d.fixes)
	}
	if len(out.Failing) != 1 || out.Failing[0].Name != "linting_and_tests" {
		t.Fatalf("Failing = %+v, want the still-pending check", out.Failing)
	}

	// Nothing else is Pending: a red CI past the fix budget, a stalled poll and a
	// poll fault each read a verdict, or failed to, in a way of their own.
	others := map[string][]pollResult{
		"red":        {{v: Failed, checks: failChecks()}},
		"stalled":    {{v: Pending, checks: pending, err: ErrPollStalled}},
		"poll fault": {{v: Pending, err: errors.New("gh pr checks failed: exit status 1: HTTP 500")}},
	}
	for name, polls := range others {
		cfg := testWatchCfg()
		cfg.MaxFixAttempts = 0
		if out := WatchAndFix(&fakeDriver{polls: polls}, cfg, newFakeClock().now); out.Pending {
			t.Errorf("%s: want not Pending, got %+v", name, out)
		}
	}
}

// #424: a poll timeout's run-log line names how long the watch polled and the two
// budgets it ran to, so an operator whose CI graph outlasts them knows what to raise,
// and still never reads as a red CI.
func TestWatchPendingNarrationNamesTheBudgetUsed(t *testing.T) {
	timeout := &pollTimeoutError{spend: PollSpend{Waited: 24*time.Minute + 45*time.Second, Budget: 12 * time.Minute, MaxBudget: 25 * time.Minute}}
	d := &fakeDriver{polls: []pollResult{{v: Pending, checks: []Check{{Name: "storybook", Bucket: BucketPending}}, err: timeout}}}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if !out.Pending {
		t.Fatalf("expected a Pending outcome, got %+v", out)
	}
	line := PendingNarration(out)
	for _, want := range []string{"not a red CI", "storybook", "after 24m45s", "CI_POLL_BUDGET_MS=12m0s", "CI_POLL_MAX_BUDGET_MS=25m0s"} {
		if !strings.Contains(line, want) {
			t.Errorf("narration %q does not contain %q", line, want)
		}
	}
	if strings.Contains(line, "did not go green") {
		t.Errorf("narration %q reads as a red CI", line)
	}
}

// #517: GitHub stayed unreachable while the watch confirmed CI re-ran for a pushed
// fix. CI never failed and its result was never read, so the outcome is CI state
// unknown, for the next poll to re-read, not a red CI.
func TestWatchUnreachableAfterAFixPushIsUnknownNotRed(t *testing.T) {
	d := &fakeDriver{
		polls: []pollResult{
			{v: Failed, checks: failChecks()},
			{v: Failed, checks: failChecks()},
		},
		awaitErr: fmt.Errorf("%w: gh run list: %s", errPollTransient, runListReadTimeout),
	}
	out := WatchAndFix(d, testWatchCfg(), newFakeClock().now)
	if out.OK || !out.Pending || !out.Unreachable {
		t.Fatalf("outcome = %+v, want a not-OK Pending, Unreachable outcome", out)
	}
	line := PendingNarration(out)
	for _, want := range []string{"CI state unknown", "not a red CI", "operation timed out"} {
		if !strings.Contains(line, want) {
			t.Errorf("narration %q does not contain %q", line, want)
		}
	}
	if strings.Contains(line, "poll budget") {
		t.Errorf("narration %q blames the poll budget for an unreachable GitHub", line)
	}
}

// #538: a static check's red cannot wash out on a re-run, so the watch skips the
// flake re-run, narrates why, and tells the first fix the red is deterministic and
// not that it failed twice. The fix after a pushed one answers a new commit whose
// log was never read.
func TestWatchSkipsTheFlakeRerunForADeterministicRed(t *testing.T) {
	check := Check{Name: "Check, build", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/100/job/1"}
	why := "Check, build: make target `check-adr` is a static check"
	d := &fakeDriver{
		polls:         []pollResult{{v: Failed, checks: []Check{check}}, {v: Failed, checks: []Check{check}}, {v: Passed}},
		deterministic: why,
		mergeState:    MergeClean,
	}
	out := WatchAndFix(d, Config{MaxFixAttempts: 3, Budget: time.Hour}, newFakeClock().now)
	if !out.OK {
		t.Fatalf("outcome = %+v, want green after the fixes", out)
	}
	if d.reruns != 0 {
		t.Errorf("re-ran the failed checks %d time(s), want none for a deterministic red", d.reruns)
	}
	want := "CI red on a deterministic check (" + why + ") — skipping the flake re-run"
	if len(d.narrated) != 1 || d.narrated[0] != want {
		t.Errorf("narrated %q, want just %q", d.narrated, want)
	}
	if fmt.Sprint(d.fixRedOnRerun) != "[false false]" || fmt.Sprint(d.fixDeterministic) != fmt.Sprint([]string{why, ""}) {
		t.Errorf("Fix got redOnRerun %v, deterministic %q; want [false false], [%q \"\"]", d.fixRedOnRerun, d.fixDeterministic, why)
	}
}
