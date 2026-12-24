package ci

import (
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/proc"
)

// errNoChecksYet marks the transient window right after a PR opens when Actions
// has not registered any checks: `gh pr checks` exits non-zero with "no checks
// reported" and no JSON. The poller treats it as pending (keep waiting), not as
// the hard failure a real gh error (auth, bad branch) would be.
var errNoChecksYet = errors.New("no CI checks reported yet")

// errChecksUnobservable marks the case where the GH_TOKEN can fetch/push/open the
// PR but cannot read the Checks API — a fine-grained PAT has no "Checks"
// permission, so `gh pr checks` 403s with "Resource not accessible by personal
// access token". This is a permission ceiling, not a real CI failure, but the
// watch read no CI state either: it ends AuthFailed, with no auto-fix (#466).
// Only a classic `repo`-scoped PAT can read check runs (BEH-476).
var errChecksUnobservable = errors.New("CI checks not observable with this token (needs a classic repo-scoped PAT)")

// errChecksUnauthenticated marks the case where `gh pr checks` is rejected with an
// HTTP 401 / "Bad credentials" — the poll path's token is missing, stale, or wrong
// even though `git push` + `gh pr create` succeeded moments earlier with the harness
// auth (BEH-627, the BEH-625 false-negative). Like errChecksUnobservable this is an
// environment/credentials problem, NOT a red build: the diff is pushed and gate-green,
// the harness simply can't authenticate to *read* CI status. The watch polls once
// more, then ends AuthFailed rather than report "CI did not go green" or pass (#466).
var errChecksUnauthenticated = errors.New("CI checks not readable: gh not authenticated (HTTP 401 / bad credentials) — PR was pushed, check CI manually")

// errPollTransient marks a `gh pr checks` call that got no answer about CI: a TCP
// dial or read timed out, the connection was reset, DNS failed, gh found the host
// offline (#194), or GitHub failed server-side, with an HTTP 500/502/503/504 or a
// GraphQL "Something went wrong" (#471). It says nothing about whether a check
// failed. The poller retries it, and only a run of them in a row ends the watch,
// failing soft to "CI watch unavailable".
var errPollTransient = errors.New("CI checks poll got no answer from GitHub (network or server error)")

// errGhMissing marks a poll that could not run gh at all: the binary is not on the
// harness PATH. That is a permanent configuration fault, not a network blip, so the
// poller stops at the first call instead of retrying, and the watch reports it as a
// poll fault rather than a red CI (#383).
var errGhMissing = errors.New("the gh CLI is not on the harness PATH")

// errHeadNotReady marks a checks poll that read GitHub before it had caught up
// with the pushed head: the PR still points at the commit before the push, whose
// checks and mergeability say nothing about the pushed one, or a check the push
// answers has not registered on the new head yet. The poller treats it as pending,
// never as the verdict it read (#515).
var errHeadNotReady = errors.New("GitHub has not caught up with the pushed head yet")

// transientSignatures are lower-cased fragments of gh's stderr that mark a network
// failure (#194) or a GitHub server fault (#471) rather than an answer about CI.
// There is no bare "timeout": gh echoes the branch name in a not-found error, and
// a branch named for a timeout must still stop the watch at once.
var transientSignatures = []string{
	"dial tcp",
	"i/o timeout",
	"operation timed out",
	"connection reset",
	"tls handshake timeout",
	"no such host",
	"http 502",
	"http 503",
	"http 504",
	// gh's own wording when the host has no network at all, which carries none of
	// Go's transport errors above (#266).
	"error connecting to",
	"check your internet connection",
	// GitHub's own server-side faults: a REST 500, and the GraphQL API's
	// "Something went wrong while executing your query" and query timeout (#471).
	"http 500",
	"something went wrong while executing your query",
	"couldn't respond to your request in time",
}

// isTransientErr reports whether a failed gh call never got an answer about CI:
// its stderr carries a transport-level failure or a GitHub server fault, or the
// call hung past its timeout (proc.ErrTimeout) — a stalled connection, not a verdict.
func isTransientErr(stderr string, runErr error) bool {
	if errors.Is(runErr, proc.ErrTimeout) {
		return true
	}
	s := strings.ToLower(stderr)
	for _, sig := range transientSignatures {
		if strings.Contains(s, sig) {
			return true
		}
	}
	return false
}

// isUnobservableErr reports whether gh's stderr carries GitHub's permission-denied
// signature for the Checks API. GitHub returns "Resource not accessible by …" for
// a token lacking the permission — distinct from "authentication required" / "Bad
// credentials" (a missing/invalid token) or "no checks reported" (transient).
func isUnobservableErr(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "resource not accessible")
}

// isUnauthenticatedErr reports whether gh's stderr carries GitHub's bad-credentials
// signature: an HTTP 401, the literal "Bad credentials", or gh's "gh auth login"
// re-auth hint. Distinct from isUnobservableErr (a token that authenticates but lacks
// the Checks permission — a 403 "resource not accessible") and from a transient "no
// checks reported": this is a token that GitHub rejected outright (BEH-627).
func isUnauthenticatedErr(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "bad credentials") ||
		strings.Contains(s, "http 401") ||
		strings.Contains(s, "gh auth login")
}

// isAuthRefusal reports whether err is a checks poll GitHub refused the
// credentials of: a 403 the token cannot read check runs with, or a 401.
func isAuthRefusal(err error) bool {
	return errors.Is(err, errChecksUnobservable) || errors.Is(err, errChecksUnauthenticated)
}

// checksJSONFields is the `gh pr checks --json` field set the driver reads: the
// name + coarse bucket to classify, plus state/link for diagnostics and run-id
// extraction.
const checksJSONFields = "name,bucket,state,link"

// defaultLogTailBytes bounds the failed-job logs injected into the fix prompt.
// CI logs can be enormous; the failure is at the tail, so the driver keeps the
// last chunk of each failed job, the jobs sharing this budget, and drops the
// rest with a marker (#516).
const defaultLogTailBytes = 16000

// Marker prefixes that fetchFailedLogs / truncateLogs emit as the *only* content
// when no real step output was retrievable (run cancelled/superseded/expired, no
// Actions runs at all, or a fetch error folded into the text). fetchFailedLogs now
// reports unfetchability directly via its second return, so the prompt no longer
// re-parses these — but they remain the single source of truth for the payload
// format the driver emits and its tests assert against, exported so a marker rename
// here moves the producer and those fixtures together (BEH-560/BEH-563).
const (
	// RunHeaderMarker begins each run's section: "===== run <id> (failed steps) =====".
	RunHeaderMarker = "===== run "
	// FetchErrorMarker begins the folded-in gh error when a run's logs could not
	// be retrieved: "(could not fully fetch logs for run <id>: <err>)".
	FetchErrorMarker = "(could not fully fetch logs for run "
	// NoRunsSentinel is the entire payload when there were no Actions run ids.
	NoRunsSentinel = "(no GitHub Actions run logs available for the failing checks)"
	// TruncationHeadMarker begins truncateLogs's dropped-head notice; TruncationWord
	// also appears within it: "[… <n> earlier bytes truncated …]".
	TruncationHeadMarker = "[…"
	TruncationWord       = "truncated"
)

// FixInput is what the watch hands a fix session about the red it answers.
type FixInput struct {
	// Logs is the failing jobs' log: a list of the failed jobs, then each job's
	// own tail (#516).
	Logs string
	// LogAvailable says whether Logs holds a usable log or only an error marker.
	// An unfetchable log is the strongest flake signal (BEH-558).
	LogAvailable bool
	// RedOnRerun says the checks already failed on a CI re-run of the same
	// commit, so a pass in the sandbox does not make the red a one-off (#397).
	RedOnRerun bool
	// Deterministic says why the red is a static check's: the watch skipped the
	// flake re-run, and the failure reproduces locally (#538). "" when it may not be.
	Deterministic string
}

// GhDriver is the production Driver. Host-side `gh` (through internal/proc, per
// ADR-0002) does the poll / re-run / log-fetch; the sandbox fix and the git push
// are injected as callbacks so this package needn't import internal/session or
// internal/git (the cmd wires those, where the rest of the harness plumbing
// lives).
type GhDriver struct {
	herdPath     string
	branch       string // feat/<slug> — the PR head gh keys checks off
	pollCfg      pollConfig
	ghTimeout    time.Duration
	logTailBytes int

	// runFix launches the sandboxed Claude session over the worktree to diagnose
	// + fix + commit, given what the watch knows of the red (FixInput). Returns
	// non-nil on session failure.
	runFix func(FixInput) error
	// push pushes the new fix commit to the PR branch (gitpkg.Push).
	push func() error
	// rebase rebases the branch onto the latest origin/main and, if clean, re-pushes
	// (force-with-lease) — the host-side git effect wired by the stages layer. It is a
	// callback for the same reason push/runFix are: so this package needn't import
	// internal/git (BEH-570).
	rebase func() (RebaseVerdict, error)
	// diffEmpty reports whether the pushed branch makes zero net change against
	// origin/main (gitpkg.BranchDiffEmpty over the worktree). Injected like the
	// others so this package needn't import internal/git; powers the zero-net-diff
	// watch short-circuit (BEH-602).
	diffEmpty func() bool
	// docsOnly reports whether the pushed branch's net diff touches ONLY docs/prose
	// paths no gate or CI job reads (gitpkg.BranchDocsOnly over the worktree). Injected
	// like diffEmpty; powers the docs-only watch short-circuit (BEH-687).
	docsOnly func() bool

	// runChecks runs `gh pr checks <branch> --json …`, returning its stdout, stderr
	// and error. Injected so the poll's classification and retry are testable
	// against scripted gh output without shelling out.
	runChecks func() (stdout, stderr []byte, err error)
	// viewPR runs `gh pr view <branch> --json <fields>`: the PR's head commit, and
	// its mergeability. Injected like runChecks (#515).
	viewPR func(fields string) (stdout, stderr []byte, err error)
	// localHead resolves the branch's local HEAD, the commit last pushed, which
	// every read of the PR is pinned to (#515). Nil reads it with git (branchHead).
	localHead func() (string, error)
	// expect names the checks the last fix session answered. A green on the fix's
	// head counts only once each of them is back on it (#515).
	expect []string

	// fetchRunLog fetches one failing run's log (`gh run view <id> --log-failed`).
	// Injected so the log-availability logic is unit-testable without shelling out.
	fetchRunLog func(id string) ([]byte, error)

	// viewRun runs `gh run view <args>`, returning its stdout. RecordFlake reads a
	// washed-out flake's failed attempt through it; injected so the record is
	// unit-testable against scripted gh output (#371).
	viewRun func(args ...string) ([]byte, error)
	// keepFlakeLog appends a flake record to the ticket's log dir, where the
	// retrospective reads it (#371). Nil keeps nothing.
	keepFlakeLog func(content string)
	// narrate writes a line to the run log (#397). Nil writes nothing.
	narrate func(line string)

	sleep func(time.Duration)
	now   func() time.Time
}

// NewGhDriver builds the production Driver. ghTimeout bounds each individual gh
// call; cfg supplies the poll cadence/budget; runFix and push are the sandbox +
// remote effects the cmd provides; keepFlakeLog writes a washed-out flake's
// record to the ticket's log dir; narrate writes a line to the run log.
func NewGhDriver(herdPath, branch string, cfg Config, ghTimeout time.Duration, runFix func(FixInput) error, push func() error, rebase func() (RebaseVerdict, error), diffEmpty func() bool, docsOnly func() bool, keepFlakeLog func(content string), narrate func(line string)) *GhDriver {
	d := &GhDriver{
		herdPath:     herdPath,
		branch:       branch,
		pollCfg:      pollConfig{interval: cfg.PollInterval, budget: cfg.PollBudget, maxBudget: cfg.PollMaxBudget, stall: cfg.PollStall, noChecksGrace: cfg.NoChecksGrace},
		ghTimeout:    ghTimeout,
		logTailBytes: defaultLogTailBytes,
		runFix:       runFix,
		push:         push,
		rebase:       rebase,
		diffEmpty:    diffEmpty,
		docsOnly:     docsOnly,
		keepFlakeLog: keepFlakeLog,
		narrate:      narrate,
		sleep:        time.Sleep,
		now:          time.Now,
	}
	d.runChecks = func() ([]byte, []byte, error) {
		return proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", "pr", "checks", d.branch, "--json", checksJSONFields)
	}
	d.viewPR = func(fields string) ([]byte, []byte, error) {
		return proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", "pr", "view", d.branch, "--json", fields)
	}
	d.fetchRunLog = func(id string) ([]byte, error) {
		stdout, _, err := proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", "run", "view", id, "--log-failed")
		return stdout, err
	}
	d.viewRun = func(args ...string) ([]byte, error) {
		stdout, _, err := proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", append([]string{"run", "view"}, args...)...)
		return stdout, err
	}
	return d
}

// Poll runs `gh pr checks <branch> --json …` until the checks reach a terminal
// verdict or the poll budget is spent. Each read is pinned to the branch's local
// HEAD, the commit last pushed: until `gh pr view` shows the PR at that commit, gh
// answers for the head before the push, and the poll keeps waiting (#515). If no
// check has registered by the end of the no-checks grace, it asks `gh run list
// --branch <branch> --commit <head>` whether Actions started any run for the head;
// none means no workflow applies (#101).
func (d *GhDriver) Poll() (Verdict, []Check, error) {
	read := func() ([]Check, error) {
		checks, err := interpretChecksOutput(d.runChecks())
		if !isAuthRefusal(err) {
			return checks, err
		}
		// GitHub refused the poll's credentials. gh reads them afresh on every call,
		// and a refusal has cleared within minutes (#466), so poll once more before
		// the watch ends with no CI state.
		d.Narrate(fmt.Sprintf("↻ GitHub refused the checks poll (%v) — retrying it once (#466)", err))
		d.sleep(d.pollCfg.interval)
		return interpretChecksOutput(d.runChecks())
	}
	fetch := func() ([]Check, error) {
		if err := d.atPushedHead(); err != nil {
			return nil, err
		}
		checks, err := read()
		if err != nil {
			return checks, err
		}
		if missing := missingChecks(checks, d.expect); len(missing) > 0 && Classify(checks) != Failed {
			return checks, fmt.Errorf("%w: %s not registered on it yet", errHeadNotReady, strings.Join(missing, ", "))
		}
		return checks, nil
	}
	headRuns := func() (string, bool, error) {
		head, err := d.head()
		if err != nil {
			return "", false, err
		}
		stdout, stderr, err := proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", "run", "list", "--branch", d.branch, "--commit", head, "-L", "1", "--json", runHeadJSONField)
		runHead, err := interpretRunHead(stdout, stderr, err)
		return head, runHead != "", err
	}
	return poll(fetch, headRuns, d.pollCfg, d.sleep, d.now)
}

// Rerun re-triggers the failed jobs of each backing Actions run (the flake wash),
// then waits one poll interval before returning so GitHub can flip those checks
// back to pending. Without the wait, WatchAndFix's immediate re-poll can observe
// the *stale* failed bucket — the rerun has not registered yet — and mistake a
// flake for a real failure, jumping straight into an expensive sandboxed fix
// session. The wait only runs when something was actually re-triggered (non-Actions
// checks have no run id and can't be re-run, so there is nothing to wait for).
func (d *GhDriver) Rerun(failed []Check) error {
	ids := RunIDs(failed)
	for _, id := range ids {
		if _, _, err := proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", "run", "rerun", id, "--failed"); err != nil {
			return fmt.Errorf("gh run rerun %s: %w", id, err)
		}
	}
	if len(ids) > 0 {
		d.sleep(d.pollCfg.interval)
	}
	return nil
}

// atPushedHead reports, as errHeadNotReady, a PR whose head on GitHub is not yet
// the branch's local HEAD, the commit last pushed (#515).
func (d *GhDriver) atPushedHead() error {
	local, err := d.head()
	if err != nil {
		return err
	}
	remote, err := interpretPRHead(d.viewPR(prHeadJSONField))
	if err != nil {
		return err
	}
	if remote != local {
		return fmt.Errorf("%w: the PR is still at %s, not the pushed %s", errHeadNotReady, shortSHA(remote), shortSHA(local))
	}
	return nil
}

// head is the branch's local HEAD, the commit every read of the PR is pinned to.
func (d *GhDriver) head() (string, error) {
	if d.localHead != nil {
		return d.localHead()
	}
	return d.branchHead()
}

// missingChecks returns the expected check names checks does not carry.
func missingChecks(checks []Check, expect []string) []string {
	have := map[string]bool{}
	for _, c := range checks {
		have[c.Name] = true
	}
	var missing []string
	for _, name := range expect {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Fix fetches the failed-job logs host-side and hands them — plus whether they
// were actually fetchable, and what the watch knows of the red (Red) —
// to the sandbox session. The failing checks' names are what the poll of the
// fix's head then waits to see again (#515).
func (d *GhDriver) Fix(failed []Check, red Red) error {
	d.expect = nil
	for _, c := range failed {
		d.expect = append(d.expect, c.Name)
	}
	logs, available := d.fetchFailedLogs(RunIDs(failed))
	return d.runFix(FixInput{Logs: logs, LogAvailable: available, RedOnRerun: red.OnRerun, Deterministic: red.Deterministic})
}

// Narrate writes line to the run log through the injected callback (#397).
func (d *GhDriver) Narrate(line string) {
	if d.narrate != nil {
		d.narrate(line)
	}
}

// Push pushes the fix commit (delegated to the injected gitpkg.Push).
func (d *GhDriver) Push() error { return d.push() }

// RebaseOntoBase rebases the branch onto the latest origin/main and re-pushes a
// clean replay (delegated to the injected host-side git effect, BEH-570).
func (d *GhDriver) RebaseOntoBase() (RebaseVerdict, error) { return d.rebase() }

// DiffEmpty reports whether the pushed branch makes zero net change against
// origin/main (delegated to the injected gitpkg.BranchDiffEmpty, BEH-602).
func (d *GhDriver) DiffEmpty() bool { return d.diffEmpty() }

// DocsOnly reports whether the pushed branch's net diff touches only docs/prose
// paths no gate or CI job reads (delegated to the injected gitpkg.BranchDocsOnly,
// BEH-687).
func (d *GhDriver) DocsOnly() bool { return d.docsOnly() }

// AwaitHeadRun polls `gh run list --branch <branch> -L 1 --json headSha` until the
// latest run's head commit matches the branch HEAD (resolved with git rev-parse) —
// i.e. CI has actually started a run for the commit the just-pushed fix produced.
// This stops the loop re-acting on the prior run's stale red when a fix lands before
// CI re-evaluates (BEH-493). The branch ref + objects live in the shared .git visible
// from the main checkout, so both reads run against herdPath, never inside a worktree.
func (d *GhDriver) AwaitHeadRun() error {
	head, err := d.head()
	if err != nil {
		return err
	}
	ciHead := func() (string, error) {
		stdout, stderr, err := proc.OutputInDir(d.ghTimeout, d.herdPath, "gh", "run", "list", "--branch", d.branch, "-L", "1", "--json", runHeadJSONField)
		return interpretRunHead(stdout, stderr, err)
	}
	return awaitHeadRun(head, ciHead, d.pollCfg, d.sleep, d.now)
}

// branchHead resolves the PR branch's local HEAD commit — the fix the sandbox just
// committed and Push pushed — via `git rev-parse <branch>` against the main checkout.
func (d *GhDriver) branchHead() (string, error) {
	argv, err := git.HostArgs("-C", d.herdPath, "rev-parse", d.branch)
	if err != nil {
		return "", err
	}
	stdout, stderr, err := proc.Output(d.ghTimeout, "git", argv...)
	if err != nil {
		if s := strings.TrimSpace(string(stderr)); s != "" {
			return "", fmt.Errorf("git rev-parse %s: %w: %s", d.branch, err, s)
		}
		return "", fmt.Errorf("git rev-parse %s: %w", d.branch, err)
	}
	return strings.TrimSpace(string(stdout)), nil
}

// MergeState polls `gh pr view <branch> --json mergeable,mergeStateStatus,headRefOid`
// until GitHub's async mergeability computation settles, returning the verdict.
// UNKNOWN is retried within the poll budget (not treated as terminal); a
// persistently UNKNOWN window returns MergeUnknown so the watch degrades rather
// than blocking a green PR (BEH-484). A verdict for a head other than the branch's
// local HEAD, the commit last pushed, is GitHub not yet caught up with the push,
// so it reads as UNKNOWN too (#515).
func (d *GhDriver) MergeState() (MergeVerdict, error) {
	local, err := d.head()
	if err != nil {
		return MergeUnknown, err
	}
	fetch := func() (MergeVerdict, error) {
		stdout, stderr, err := d.viewPR(mergeJSONFields)
		return interpretMergeOutputAt(local, stdout, stderr, err)
	}
	return pollMergeState(fetch, d.pollCfg, d.sleep, d.now)
}

// fetchFailedLogs concatenates `gh run view <id> --log-failed` for each failing
// run. gh's own error is folded into the text (rather than aborting) so the agent
// still gets whatever logs were retrievable — a partial log beats no log when
// diagnosing. The second return reports whether any usable log was actually
// fetched: false when there is no backing Actions run, or when every fetch errored
// (the log expired / the step was an infra-level kill). That flag is the strongest
// flake signal the fix prompt has (BEH-558). The payload is built from the
// exported marker constants (run header, no-runs sentinel, folded-in fetch error)
// so a rename moves the producer and its test fixtures together (BEH-563).
//
// Each failed job keeps its own tail of the byte budget (jobBudgets), and the
// payload opens by listing every failed job and what was cut from it. One cut
// over the combined log kept only the noisiest job's tail, so a unit-test job
// crowded a build job's error out of the prompt (#516).
func (d *GhDriver) fetchFailedLogs(runIDs []string) (string, bool) {
	if len(runIDs) == 0 {
		return NoRunsSentinel, false
	}
	type runLog struct {
		id   string
		jobs []jobLog
		err  error
	}
	var runs []runLog
	var sizes []int
	available := false
	for _, id := range runIDs {
		stdout, err := d.fetchRunLog(id)
		if err == nil && len(strings.TrimSpace(string(stdout))) > 0 {
			available = true
		}
		jobs := splitJobLogs(string(stdout))
		for _, j := range jobs {
			sizes = append(sizes, len(j.log))
		}
		runs = append(runs, runLog{id: id, jobs: jobs, err: err})
	}
	budgets := jobBudgets(sizes, d.logTailBytes)
	for r, i := 0, 0; r < len(runs); r++ {
		for j := range runs[r].jobs {
			runs[r].jobs[j].tail = tailAtLine(runs[r].jobs[j].log, budgets[i])
			i++
		}
	}

	var b strings.Builder
	if len(sizes) > 0 {
		fmt.Fprintf(&b, "Failed jobs (%d), each with its own tail of the log:\n", len(sizes))
		for _, run := range runs {
			for _, j := range run.jobs {
				if j.cut() {
					fmt.Fprintf(&b, "- %s (run %s): cut, kept the last %d of %d bytes; reproduce this job locally for anything earlier\n", j.displayName(), run.id, len(j.tail), len(j.log))
				} else {
					fmt.Fprintf(&b, "- %s (run %s): whole failed log, %d bytes\n", j.displayName(), run.id, len(j.log))
				}
			}
		}
		b.WriteString("\n")
	}
	for _, run := range runs {
		fmt.Fprintf(&b, RunHeaderMarker+"%s (failed steps) =====\n", run.id)
		for _, j := range run.jobs {
			if j.cut() {
				fmt.Fprintf(&b, "----- %s: last %d of %d bytes -----\n", j.displayName(), len(j.tail), len(j.log))
				b.WriteString(truncateLogs(j.log, len(j.tail)))
			} else {
				fmt.Fprintf(&b, "----- %s -----\n", j.displayName())
				b.WriteString(j.log)
			}
		}
		if run.err != nil {
			fmt.Fprintf(&b, "\n"+FetchErrorMarker+"%s: %v)\n", run.id, run.err)
		}
		b.WriteString("\n")
	}
	return b.String(), available
}

// minJobLogTailBytes is the least tail a failed job keeps, however many jobs
// share the budget, so a wide matrix still shows each job's last lines.
const minJobLogTailBytes = 2000

// jobLog is one job's lines of a run's `--log-failed` output. gh prefixes each
// line "<job>\t<step>\t…"; name is that job, empty for a log with no prefix.
// tail is the part of log the fix prompt keeps.
type jobLog struct {
	name string
	log  string
	tail string
}

func (j jobLog) cut() bool { return len(j.tail) < len(j.log) }

func (j jobLog) displayName() string {
	if j.name == "" {
		return "(job not named in the log)"
	}
	return j.name
}

// splitJobLogs groups a `--log-failed` log's lines by job, in first-seen order.
// A line with no tab stays with the job before it, so a wrapped line or gh's
// unprefixed text is not mistaken for a job of its own.
func splitJobLogs(log string) []jobLog {
	if strings.TrimSpace(log) == "" {
		return nil
	}
	var order []string
	lines := make(map[string]*strings.Builder)
	current := ""
	for _, line := range strings.SplitAfter(log, "\n") {
		if line == "" {
			continue
		}
		if job, _, ok := strings.Cut(line, "\t"); ok {
			current = job
		}
		if _, seen := lines[current]; !seen {
			order = append(order, current)
			lines[current] = &strings.Builder{}
		}
		lines[current].WriteString(line)
	}
	jobs := make([]jobLog, 0, len(order))
	for _, name := range order {
		jobs = append(jobs, jobLog{name: name, log: lines[name].String()})
	}
	return jobs
}

// jobBudgets shares total bytes between failed jobs of the given sizes, returning
// each job's budget in the same order: a job shorter than its even share keeps
// all of it and leaves the rest to the longer jobs, and no job gets less than
// minJobLogTailBytes (or total, if that is smaller).
func jobBudgets(sizes []int, total int) []int {
	order := make([]int, len(sizes))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return sizes[order[a]] < sizes[order[b]] })
	budgets := make([]int, len(sizes))
	floor := min(minJobLogTailBytes, total)
	left := total
	for n, i := range order {
		share := min(max(left/(len(order)-n), floor), sizes[i])
		budgets[i] = share
		left -= share
	}
	return budgets
}

// interpretChecksOutput turns a `gh pr checks --json` invocation into checks.
// gh exits non-zero when checks fail but still prints the JSON to stdout, so a
// parseable stdout wins regardless of the exit code; gh's error is surfaced only
// when stdout has no usable JSON (a real gh failure — auth, bad branch).
func interpretChecksOutput(stdout, stderr []byte, runErr error) ([]Check, error) {
	if checks, err := ParseChecks(stdout); err == nil {
		// An empty list is a head nothing has registered on yet, not a green one.
		if len(checks) == 0 {
			return nil, errNoChecksYet
		}
		return checks, nil
	}
	if runErr != nil {
		// exec could not find gh: nothing ran, so there is no stderr to read and
		// no retry that helps (#383).
		if errors.Is(runErr, exec.ErrNotFound) {
			return nil, fmt.Errorf("%w: %v", errGhMissing, runErr)
		}
		s := strings.TrimSpace(string(stderr))
		// gh exits non-zero with this message in the brief window before Actions
		// registers the run — transient, not a real failure.
		if strings.Contains(strings.ToLower(s), "no checks reported") {
			return nil, errNoChecksYet
		}
		// A 403 "Resource not accessible" means the token cannot read check runs
		// at all (fine-grained PAT) — no CI state, not a red CI (#466).
		if isUnobservableErr(s) {
			return nil, errChecksUnobservable
		}
		// An HTTP 401 / "Bad credentials" means the poll path's token was rejected
		// outright (missing/stale/wrong) even though push + PR create just succeeded —
		// a credentials/environment problem, not a red build (BEH-627), and no CI
		// state either (#466).
		if isUnauthenticatedErr(s) {
			return nil, errChecksUnauthenticated
		}
		// A transport-level failure (dial/read timeout, reset, DNS, gh offline) or a
		// GitHub server fault (a 5xx, GraphQL's "Something went wrong") never read
		// CI — the poller retries it (#194, #471).
		if isTransientErr(s, runErr) {
			if s != "" {
				return nil, fmt.Errorf("%w: %s", errPollTransient, s)
			}
			return nil, fmt.Errorf("%w: %v", errPollTransient, runErr)
		}
		if s != "" {
			return nil, fmt.Errorf("gh pr checks failed: %w: %s", runErr, s)
		}
		return nil, fmt.Errorf("gh pr checks failed: %w", runErr)
	}
	return nil, fmt.Errorf("gh pr checks returned no parseable JSON: %q", strings.TrimSpace(string(stdout)))
}

// truncateLogs keeps at most the last `limit` bytes of s (where CI failures
// surface), from the first line start within them, prefixed with a marker noting
// the head was dropped. Short logs pass through unchanged.
func truncateLogs(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	tail := tailAtLine(s, limit)
	return fmt.Sprintf(TruncationHeadMarker+" %d earlier bytes "+TruncationWord+" …]\n%s", len(s)-len(tail), tail)
}

// tailAtLine returns at most the last limit bytes of s, starting at the first
// line start within them so the tail opens on a whole line, not mid-rune.
func tailAtLine(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	tail := s[len(s)-limit:]
	if s[len(s)-limit-1] == '\n' {
		return tail
	}
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
		tail = tail[i+1:]
	}
	return tail
}
