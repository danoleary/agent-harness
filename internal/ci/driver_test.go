package ci

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/danoleary/agent-harness/internal/proc"
)

func TestRerunWithoutActionsRunsDoesNotWait(t *testing.T) {
	// A non-Actions check (external status, no /actions/runs/<id> link) has no run
	// id, so there is nothing to re-trigger and nothing to wait for: Rerun must not
	// sleep and must not shell out to gh. (The has-run-id path waits one poll
	// interval to let GitHub flip the checks back to pending before the re-poll.)
	slept := 0
	d := &GhDriver{
		pollCfg: pollConfig{interval: 30 * time.Second},
		sleep:   func(time.Duration) { slept++ },
	}
	if err := d.Rerun([]Check{{Name: "external", Bucket: BucketFail, Link: "https://example.com/status"}}); err != nil {
		t.Fatalf("Rerun: %v", err)
	}
	if slept != 0 {
		t.Fatalf("slept %d times, want 0 when there are no Actions runs to re-trigger", slept)
	}
}

func TestFetchFailedLogsReportsUnavailableWhenNoRunIDs(t *testing.T) {
	// No backing Actions run (e.g. an external status check failed) — there is no
	// log to fetch, so the driver must report the log as unavailable (BEH-558).
	d := &GhDriver{logTailBytes: defaultLogTailBytes}
	_, available := d.fetchFailedLogs(nil)
	if available {
		t.Fatal("fetchFailedLogs reported the log as available when there were no run IDs")
	}
}

func TestFetchFailedLogsReportsUnavailableWhenGhErrors(t *testing.T) {
	// `gh run view --log-failed` errors with "log not found: <id>" when the step
	// log expired or the step was an infra-level kill — the exact BEH-558 case. With
	// no usable log retrieved, the driver must report it unavailable and still fold
	// gh's error into the text so the agent sees what happened.
	d := &GhDriver{
		logTailBytes: defaultLogTailBytes,
		fetchRunLog: func(id string) ([]byte, error) {
			return nil, errors.New("log not found: " + id)
		},
	}
	logs, available := d.fetchFailedLogs([]string{"83755977095"})
	if available {
		t.Fatal("fetchFailedLogs reported the log as available even though gh errored with 'log not found'")
	}
	if !strings.Contains(logs, "log not found") {
		t.Errorf("fetchFailedLogs dropped gh's error from the log text: %q", logs)
	}
}

func TestFetchFailedLogsReportsAvailableWhenLogFetched(t *testing.T) {
	d := &GhDriver{
		logTailBytes: defaultLogTailBytes,
		fetchRunLog: func(id string) ([]byte, error) {
			return []byte("FAIL src/foo.test.ts\n##[error]exit code 1"), nil
		},
	}
	logs, available := d.fetchFailedLogs([]string{"42"})
	if !available {
		t.Fatal("fetchFailedLogs reported the log as unavailable despite a successful fetch")
	}
	if !strings.Contains(logs, "FAIL src/foo.test.ts") {
		t.Errorf("fetchFailedLogs dropped the fetched log content: %q", logs)
	}
}

func TestFetchFailedLogsReportsUnavailableWhenFetchSucceedsButEmpty(t *testing.T) {
	// gh can exit 0 yet return no usable log (an infra-level kill leaves no failed
	// step output) — a successful-but-empty fetch must still count as unavailable,
	// not be treated as a real log to diagnose (BEH-558).
	d := &GhDriver{
		logTailBytes: defaultLogTailBytes,
		fetchRunLog:  func(id string) ([]byte, error) { return []byte("   \n"), nil },
	}
	_, available := d.fetchFailedLogs([]string{"42"})
	if available {
		t.Fatal("fetchFailedLogs reported the log as available despite an empty (whitespace-only) successful fetch")
	}
}

func TestFixForwardsLogAvailabilityToRunFix(t *testing.T) {
	// Fix must hand the runFix callback whether the log was fetchable, so the fix
	// prompt can warn the agent when it was not (BEH-558).
	var gotAvailable bool
	called := false
	d := &GhDriver{
		logTailBytes: defaultLogTailBytes,
		fetchRunLog:  func(id string) ([]byte, error) { return nil, errors.New("log not found: " + id) },
		runFix: func(in FixInput) error {
			called = true
			gotAvailable = in.LogAvailable
			return nil
		},
	}
	failed := []Check{{Name: "build", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/83755977095/job/1"}}
	if err := d.Fix(failed, Red{}); err != nil {
		t.Fatalf("Fix: %v", err)
	}
	if !called {
		t.Fatal("Fix did not invoke runFix")
	}
	if gotAvailable {
		t.Error("Fix told runFix the log was available when gh could not fetch it")
	}
}

// #397, #538: Fix hands runFix what the watch knows of the red, which the CIFix
// prompt turns into "this check already failed twice on CI" or "this failure is
// deterministic".
func TestFixForwardsTheRedToRunFix(t *testing.T) {
	for _, want := range []Red{{OnRerun: true}, {}, {Deterministic: "make target `check-adr` is a static check"}} {
		var got FixInput
		d := &GhDriver{
			logTailBytes: defaultLogTailBytes,
			fetchRunLog:  func(string) ([]byte, error) { return []byte("FAIL TestRace"), nil },
			runFix:       func(in FixInput) error { got = in; return nil },
		}
		failed := []Check{{Name: "test", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/100/job/1"}}
		if err := d.Fix(failed, want); err != nil {
			t.Fatalf("Fix: %v", err)
		}
		if got.RedOnRerun != want.OnRerun || got.Deterministic != want.Deterministic || !got.LogAvailable {
			t.Errorf("red=%+v: runFix got %+v", want, got)
		}
	}
}

// DiffEmpty must delegate to the injected callback (gitpkg.BranchDiffEmpty over the
// worktree), so the zero-net-diff watch short-circuit reads real git ground truth
// rather than a hardcoded value (BEH-602).
func TestDiffEmptyDelegatesToCallback(t *testing.T) {
	for _, want := range []bool{true, false} {
		called := false
		d := &GhDriver{diffEmpty: func() bool { called = true; return want }}
		if got := d.DiffEmpty(); got != want {
			t.Errorf("DiffEmpty() = %v, want %v", got, want)
		}
		if !called {
			t.Error("DiffEmpty did not invoke the injected callback")
		}
	}
}

// DocsOnly must delegate to the injected callback (gitpkg.BranchDocsOnly over the
// worktree), so the docs-only watch short-circuit reads real git ground truth rather
// than a hardcoded value (BEH-687).
func TestDocsOnlyDelegatesToCallback(t *testing.T) {
	for _, want := range []bool{true, false} {
		called := false
		d := &GhDriver{docsOnly: func() bool { called = true; return want }}
		if got := d.DocsOnly(); got != want {
			t.Errorf("DocsOnly() = %v, want %v", got, want)
		}
		if !called {
			t.Error("DocsOnly did not invoke the injected callback")
		}
	}
}

func TestInterpretChecksOutputParsesDespiteNonZeroExit(t *testing.T) {
	// gh pr checks exits non-zero when checks fail, but the JSON is on stdout.
	stdout := []byte(`[{"name":"lint","bucket":"fail"}]`)
	exitErr := errors.New("exit status 1")
	checks, err := interpretChecksOutput(stdout, nil, exitErr)
	if err != nil {
		t.Fatalf("expected the JSON to win over the benign non-zero exit, got %v", err)
	}
	if len(checks) != 1 || checks[0].Bucket != BucketFail {
		t.Fatalf("checks = %+v, want one fail", checks)
	}
}

func TestInterpretChecksOutputSurfacesRealGhFailure(t *testing.T) {
	// No parseable JSON on stdout → a real gh failure; surface the error + stderr.
	_, err := interpretChecksOutput([]byte(""), []byte("gh: authentication required"), errors.New("exit status 4"))
	if err == nil {
		t.Fatal("expected an error when stdout has no JSON")
	}
	if !strings.Contains(err.Error(), "authentication required") {
		t.Fatalf("error should surface gh's stderr, got %q", err.Error())
	}
}

func TestInterpretChecksOutputTreatsNoChecksYetAsTransient(t *testing.T) {
	// Right after the PR opens, Actions may not have registered checks yet: gh
	// exits non-zero with "no checks reported" and no JSON. That is a transient
	// pending state to wait through, not a hard failure that aborts the watch.
	_, err := interpretChecksOutput([]byte(""), []byte("no checks reported on the 'feat/x' branch"), errors.New("exit status 8"))
	if !errors.Is(err, errNoChecksYet) {
		t.Fatalf("err = %v, want errNoChecksYet", err)
	}
}

func TestInterpretChecksOutputFlagsUnreadableChecksAsUnobservable(t *testing.T) {
	// A fine-grained PAT can fetch/push/open the PR but cannot read check runs:
	// `gh pr checks` 403s with "Resource not accessible by personal access token".
	// That is a *permission* failure (the token will never see CI), distinct from
	// a real gh failure (auth required, bad branch) or a transient pending window —
	// it must surface as errChecksUnobservable so the watch can degrade, not abort.
	stderr := []byte("GraphQL: Resource not accessible by personal access token (repository.pullRequest.statusCheckRollup.contexts)")
	_, err := interpretChecksOutput([]byte(""), stderr, errors.New("exit status 1"))
	if !errors.Is(err, errChecksUnobservable) {
		t.Fatalf("err = %v, want errChecksUnobservable", err)
	}
}

func TestInterpretChecksOutputFlagsBadCredentialsAsUnauthenticated(t *testing.T) {
	// The exact 401 the watch died on in BEH-625/BEH-627: git push + gh pr create
	// succeeded with the harness auth, but moments later `gh pr checks`'s GraphQL
	// poll was rejected with HTTP 401 Bad credentials. That is a credential/
	// environment problem (a stale/wrong token on the poll path), NOT a red build —
	// it must surface as errChecksUnauthenticated so the watch fails soft rather
	// than reporting the pushed, gate-green PR as "CI did not go green".
	stderr := []byte("Try authenticating with: gh auth login -h github.com: HTTP 401: Bad credentials (https://api.github.com/graphql)")
	_, err := interpretChecksOutput([]byte(""), stderr, errors.New("exit status 1"))
	if !errors.Is(err, errChecksUnauthenticated) {
		t.Fatalf("err = %v, want errChecksUnauthenticated", err)
	}
}

func TestTruncateLogsKeepsTailWhenOverLimit(t *testing.T) {
	// CI failures show at the end of the log, so truncation keeps the tail.
	body := strings.Repeat("x", 100) + "THE ACTUAL ERROR"
	got := truncateLogs(body, 32)
	if !strings.Contains(got, "THE ACTUAL ERROR") {
		t.Fatalf("truncated logs dropped the trailing error: %q", got)
	}
	if !strings.Contains(got, "truncated") {
		t.Fatalf("truncation should leave a marker, got %q", got)
	}
	if len(got) > 32+64 { // limit + a short marker line
		t.Fatalf("truncated logs too long (%d): %q", len(got), got)
	}
}

func TestTruncateLogsLeavesShortLogsUntouched(t *testing.T) {
	body := "short log"
	if got := truncateLogs(body, 1000); got != body {
		t.Fatalf("short logs should pass through unchanged, got %q", got)
	}
}

// The producers must emit the exported marker constants the tests and prompt
// fixtures assert against, so an uncoordinated literal change here goes red
// instead of silently desyncing the payload format (BEH-563).
func TestFetchFailedLogsNoRunsEmitsSentinel(t *testing.T) {
	d := &GhDriver{}
	got, available := d.fetchFailedLogs(nil)
	if got != NoRunsSentinel {
		t.Fatalf("fetchFailedLogs(nil) = %q, want NoRunsSentinel %q", got, NoRunsSentinel)
	}
	if available {
		t.Fatal("fetchFailedLogs(nil) reported the log as available with no run IDs")
	}
}

func TestTruncateLogsNoticeUsesMarkerConstants(t *testing.T) {
	got := truncateLogs(strings.Repeat("x", 100), 16)
	if !strings.HasPrefix(got, TruncationHeadMarker) {
		t.Fatalf("truncation notice does not start with TruncationHeadMarker %q: %q", TruncationHeadMarker, got)
	}
	if !strings.Contains(got, TruncationWord) {
		t.Fatalf("truncation notice missing TruncationWord %q: %q", TruncationWord, got)
	}
}

// ghOfflineStderr is what gh prints when the host has no network at all (#266): its
// own wording, with none of Go's transport errors (dial tcp, no such host, …) in it.
const ghOfflineStderr = "error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com"

func TestInterpretChecksOutputFlagsNetworkFailuresAsTransient(t *testing.T) {
	// A `gh pr checks` poll that failed at the transport layer never reached GitHub,
	// so it says nothing about CI. It must surface as errPollTransient so the poll
	// retries it, not as the catch-all "gh pr checks failed" that ends the watch as
	// "CI did not go green" (#194). The first case is the incident's own stderr.
	cases := map[string]struct {
		stderr string
		runErr error
	}{
		"incident dial timeout": {`Post "https://api.github.com/graphql": dial tcp 140.82.112.6:443: connect: operation timed out`, errors.New("exit status 1")},
		"i/o timeout":           {`Post "https://api.github.com/graphql": read tcp 10.0.0.2:50122->140.82.112.6:443: i/o timeout`, errors.New("exit status 1")},
		"connection reset":      {`Post "https://api.github.com/graphql": read tcp 10.0.0.2:50122->140.82.112.6:443: read: connection reset by peer`, errors.New("exit status 1")},
		"tls handshake":         {`Post "https://api.github.com/graphql": net/http: TLS handshake timeout`, errors.New("exit status 1")},
		"no such host":          {`Post "https://api.github.com/graphql": dial tcp: lookup api.github.com: no such host`, errors.New("exit status 1")},
		"http 502":              {`HTTP 502: Bad Gateway (https://api.github.com/graphql)`, errors.New("exit status 1")},
		"http 503":              {`HTTP 503: Service Unavailable (https://api.github.com/graphql)`, errors.New("exit status 1")},
		"http 504":              {`HTTP 504: Gateway Timeout (https://api.github.com/graphql)`, errors.New("exit status 1")},
		// GitHub answered, but with a server-side fault that says nothing about CI (#471).
		"http 500":                     {`HTTP 500: Internal Server Error (https://api.github.com/graphql)`, errors.New("exit status 1")},
		"graphql something went wrong": {graphQLServerErrorStderr, errors.New("exit status 1")},
		"graphql timed out":            {"GraphQL: We couldn't respond to your request in time. Sorry about that. Please try resubmitting your request and contact us if the problem persists.", errors.New("exit status 1")},
		"gh offline (#266)":            {ghOfflineStderr, errors.New("exit status 1")},
		"gh call hung":                 {"", fmt.Errorf(`"gh" did not respond within 1m0s: %w`, proc.ErrTimeout)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := interpretChecksOutput([]byte(""), []byte(tc.stderr), tc.runErr)
			if !errors.Is(err, errPollTransient) {
				t.Fatalf("err = %v, want errPollTransient", err)
			}
			if tc.stderr != "" && !strings.Contains(err.Error(), tc.stderr) {
				t.Fatalf("err %q should carry gh's stderr for the operator", err.Error())
			}
		})
	}
}

func TestInterpretChecksOutputKeepsRealFailuresNonTransient(t *testing.T) {
	// A PR gh cannot find, or a request GitHub rejected, is an answer, not a
	// server fault: more polling does not change it, so it stops the watch at once.
	// A branch named for a timeout must not read as one (#471).
	for _, stderr := range []string{
		"no pull requests found for branch \"feat/x\"",
		"no pull requests found for branch \"fix/poll-timeout\"",
		"GraphQL: Could not resolve to a PullRequest with the number of 999. (repository.pullRequest)",
		"HTTP 404: Not Found (https://api.github.com/graphql)",
		"HTTP 422: Validation Failed (https://api.github.com/graphql)",
	} {
		_, err := interpretChecksOutput([]byte(""), []byte(stderr), errors.New("exit status 1"))
		if err == nil || errors.Is(err, errPollTransient) {
			t.Fatalf("stderr %q: err = %v, want a non-transient gh failure", stderr, err)
		}
	}
}

// #383, replayed: the host had no gh on its PATH, so the checks poll failed with
// exec's own lookup error and no stderr. A missing binary is a permanent
// configuration fault: the poll must stop at the first call, without a sleep or a
// retry, and say gh is missing rather than read as a red CI or a network blip.
func TestPollStopsAtOnceWhenGhIsNotOnPath(t *testing.T) {
	// The incident's own error: `exec: "gh": executable file not found in $PATH`.
	missing := &exec.Error{Name: "gh", Err: exec.ErrNotFound}
	clock := newFakeClock()
	calls, slept := 0, 0
	d := &GhDriver{
		pollCfg: pollConfig{interval: 30 * time.Second, budget: 16 * time.Minute, noChecksGrace: 2 * time.Minute},
		sleep:   func(time.Duration) { slept++ },
		now:     clock.now,
		// The PR head read is the poll's first gh call (#515).
		localHead: func() (string, error) { return "c0ffee", nil },
		viewPR: func(string) ([]byte, []byte, error) {
			calls++
			return nil, nil, missing
		},
		runChecks: func() ([]byte, []byte, error) {
			calls++
			return nil, nil, missing
		},
	}

	_, _, err := d.Poll()

	if !errors.Is(err, errGhMissing) {
		t.Fatalf("err = %v, want errGhMissing", err)
	}
	if errors.Is(err, errPollTransient) {
		t.Fatalf("err = %v: a missing gh must not be retried as a network error", err)
	}
	if calls != 1 || slept != 0 {
		t.Fatalf("polled %d times and slept %d, want one call and no sleep", calls, slept)
	}
	if !strings.Contains(err.Error(), missing.Error()) {
		t.Fatalf("err %q should carry exec's lookup error for the operator", err.Error())
	}
}

// The same lookup failure through proc, the way the production runChecks meets
// it: a binary that is not on PATH is classified as a missing gh, not a gh failure.
func TestInterpretChecksOutputFlagsAMissingBinaryThroughProc(t *testing.T) {
	stdout, stderr, runErr := proc.OutputInDir(time.Second, "", "agent-harness-no-such-gh-383", "pr", "checks")
	if _, err := interpretChecksOutput(stdout, stderr, runErr); !errors.Is(err, errGhMissing) {
		t.Fatalf("err = %v, want errGhMissing", err)
	}
}

// incidentRunLog replays #516's run: two red jobs in one Actions run, a build job
// whose typecheck error is a few lines long and a unit-test job that prints about
// 430 KB. gh prefixes every `--log-failed` line "<job>\t<step>\t".
func incidentRunLog() string {
	var b strings.Builder
	b.WriteString("build\tRun pnpm build\t2026-11-02T10:00:00Z > tsc -p .\n")
	b.WriteString("build\tRun pnpm build\t2026-11-02T10:00:01Z src/app.ts(12,5): error TS2345: Argument of type 'string' is not assignable to parameter of type 'number'.\n")
	b.WriteString("build\tRun pnpm build\t2026-11-02T10:00:01Z ELIFECYCLE  Command failed with exit code 2.\n")
	b.WriteString("build\tRun pnpm build\t2026-11-02T10:00:01Z ##[error]Process completed with exit code 2.\n")
	for i := 0; b.Len() < 430_000; i++ {
		fmt.Fprintf(&b, "unit\tRun pnpm test\t2026-11-02T10:01:00Z ✓ src/case%05d.test.ts (3 tests) 12ms\n", i)
	}
	b.WriteString("unit\tRun pnpm test\t2026-11-02T10:02:00Z FAIL src/cart.test.ts > totals the cart\n")
	b.WriteString("unit\tRun pnpm test\t2026-11-02T10:02:00Z ##[error]Process completed with exit code 1.\n")
	return b.String()
}

// #516: one cut over the combined log kept only the unit job's tail, so the build
// job's error never reached the fix session. Each failed job keeps its own tail,
// and the payload opens by naming every failed job and what was cut from it.
func TestFetchFailedLogsKeepsEveryFailedJobsTail(t *testing.T) {
	d := &GhDriver{
		logTailBytes: defaultLogTailBytes,
		fetchRunLog:  func(string) ([]byte, error) { return []byte(incidentRunLog()), nil },
	}
	logs, available := d.fetchFailedLogs([]string{"100"})
	if !available {
		t.Fatal("fetchFailedLogs reported the log as unavailable despite a successful fetch")
	}
	for _, want := range []string{"error TS2345", "ELIFECYCLE", "FAIL src/cart.test.ts"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs dropped %q", want)
		}
	}
	if len(logs) > defaultLogTailBytes+2000 {
		t.Errorf("logs are %d bytes, want about the %d-byte budget", len(logs), defaultLogTailBytes)
	}
	head, _, _ := strings.Cut(logs, RunHeaderMarker)
	if !strings.Contains(head, "build") || !strings.Contains(head, "unit") {
		t.Fatalf("payload does not open by naming both failed jobs: %.400q", head)
	}
	var buildLine, unitLine string
	for _, l := range strings.Split(head, "\n") {
		switch {
		case strings.Contains(l, "build"):
			buildLine = l
		case strings.Contains(l, "unit"):
			unitLine = l
		}
	}
	if strings.Contains(buildLine, "cut") {
		t.Errorf("build job's whole log was kept, but its line says it was cut: %q", buildLine)
	}
	if !strings.Contains(unitLine, "cut") || !strings.Contains(unitLine, "of 4") {
		t.Errorf("unit job's line does not say it was cut and from how many bytes: %q", unitLine)
	}
}

// A run's log with no job prefix (an older gh, or a fetch error's partial text)
// is still kept, under its run, within the budget.
func TestFetchFailedLogsKeepsUnprefixedLogTail(t *testing.T) {
	d := &GhDriver{
		logTailBytes: 64,
		fetchRunLog: func(string) ([]byte, error) {
			return []byte(strings.Repeat("noise\n", 100) + "THE ACTUAL ERROR\n"), nil
		},
	}
	logs, _ := d.fetchFailedLogs([]string{"7"})
	if !strings.Contains(logs, "THE ACTUAL ERROR") || !strings.Contains(logs, TruncationWord) {
		t.Fatalf("unprefixed log lost its tail or its truncation marker: %q", logs)
	}
}

// Two noisy jobs share the budget, so the payload stays about one budget long
// while each keeps the tail that holds its failure.
func TestFetchFailedLogsSharesBudgetBetweenNoisyJobs(t *testing.T) {
	var b strings.Builder
	for _, job := range []string{"unit", "e2e"} {
		for start := b.Len(); b.Len()-start < 100_000; {
			fmt.Fprintf(&b, "%s\tRun tests\t2026-11-02T10:01:00Z ok\n", job)
		}
		fmt.Fprintf(&b, "%s\tRun tests\t2026-11-02T10:02:00Z FAIL in %s\n", job, job)
	}
	d := &GhDriver{
		logTailBytes: defaultLogTailBytes,
		fetchRunLog:  func(string) ([]byte, error) { return []byte(b.String()), nil },
	}
	logs, _ := d.fetchFailedLogs([]string{"100"})
	for _, want := range []string{"FAIL in unit", "FAIL in e2e"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs dropped %q", want)
		}
	}
	if len(logs) > defaultLogTailBytes+1000 {
		t.Errorf("logs are %d bytes, want the two jobs to share the %d-byte budget", len(logs), defaultLogTailBytes)
	}
}

// A cut job's section holds exactly the tail its header and the job list count:
// a tail that already opens on a whole line is not trimmed by a further line.
func TestFetchFailedLogsCutJobKeepsTheBytesItReports(t *testing.T) {
	log := strings.Repeat("unit\tRun tests\tok\n", 50) + "unit\tRun tests\tFAIL here\n"
	d := &GhDriver{
		logTailBytes: 200,
		fetchRunLog:  func(string) ([]byte, error) { return []byte(log), nil },
	}
	logs, _ := d.fetchFailedLogs([]string{"1"})
	var kept, total int
	_, section, _ := strings.Cut(logs, "----- unit: ")
	if _, err := fmt.Sscanf(section, "last %d of %d bytes", &kept, &total); err != nil {
		t.Fatalf("no cut header for the unit job: %v\n%s", err, logs)
	}
	if want := log[len(log)-kept:]; !strings.Contains(logs, fmt.Sprintf("%d earlier bytes %s …]\n%s", total-kept, TruncationWord, want)) {
		t.Fatalf("section does not hold the last %d of %d bytes it reports:\n%s", kept, total, logs)
	}
}

func TestTailAtLineKeepsALineStartingAtTheCut(t *testing.T) {
	if got := tailAtLine("aaa\nbbb\nccc\n", 8); got != "bbb\nccc\n" {
		t.Fatalf("tailAtLine dropped a whole line at the cut: %q", got)
	}
}
