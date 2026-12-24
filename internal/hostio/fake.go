package hostio

import (
	"fmt"
	"time"

	"github.com/danoleary/agent-harness/internal/ci"
	"github.com/danoleary/agent-harness/internal/filing"
	"github.com/danoleary/agent-harness/internal/findings"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/sentry"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ticket"
	"github.com/danoleary/agent-harness/internal/tracker"
)

// Fake is the scripted [Host] the stage tests drive. It is the second adapter
// that makes [Host] a real seam rather than a hypothetical one: the three Stage
// bodies hold the harness's entire policy, and before it existed the only way to
// reach a single line of them was a live Docker daemon and a live tracker.
//
// [NewFake] returns a *healthy* host — preflight green, sessions exiting 0 with a
// review verdict emitted, fetches and pushes succeeding, gh answering — so a test
// overrides only the one signal it is about and every other field stays out of its
// way.
//
// Git is not scripted. The Fake is built over a real [gitpkg.Checkout] — a temp
// repo with a local bare origin, in a test (internal/gittest) — and its Worktree is
// that checkout's real worktree for the ticket. A worktree that exists, is clean,
// is ahead, is disjoint or has collapsed is one git made so, and a session that
// "commits" does so with git from inside AgentFn. Boolean flags could state
// impossible combinations (no worktree, yet clean) and could not change mid-run
// without a per-test subclass; real git can do neither (#28, ADR-0025).
//
// Fake is deliberately in the non-test build: internal/stages, internal/pipeline
// and (later) internal/loop all need it, and a _test.go fake is importable by
// none of them.
type Fake struct {
	// --- sandbox ---

	// PreflightErr is what Preflight returns (nil = a launchable host).
	PreflightErr error
	// AgentOutcome / ShellOutcome are returned by every Agent / Shell call unless
	// the matching Fn below is set.
	AgentOutcome session.Outcome
	ShellOutcome session.Outcome
	// AgentFn / ShellFn script per-call outcomes — the 1-based call index lets a
	// test make attempt 2 differ from attempt 1 (the retry paths).
	//
	// Neither honours AgentRun.Retry: a fake that re-ran a scripted outcome would
	// be testing the Runner's retry loop through two layers of pretend. That loop
	// is tested directly, against the Runner, in runner_test.go.
	AgentFn func(call int, run AgentRun) session.Outcome
	ShellFn func(call int, run ShellRun) session.Outcome

	// --- repo ---

	co   gitpkg.Checkout
	slug string
	// Branch, when set, is the branch the worktree carries in place of
	// `<branch_prefix>/<slug>` — a PR's head branch, as for [NewOnBranch].
	Branch string
	// Resolved is what ResolvedAdvisory returns: the advisory scans the Consumer's
	// source roots, not git.
	Resolved string

	// --- remote ---

	// FetchErr, PushErr and ForcePushErr fail the matching remote call. Unset, the
	// call really runs against the checkout's origin — a local bare repo in a test —
	// so a push reaches origin and BranchPushed reads true after it.
	FetchErr     error
	PushErr      error
	ForcePushErr error
	PRURL        string
	CreatePRErr  error
	LabelErr     error
	EditPRErr    error
	CommentPRErr error
	PRThere      bool
	OpenPRThere  bool
	ChecksOK     bool
	ChecksDetail string
	CI           ci.Outcome
	// CIFn, when set, is called with the watch so a test can drive the Fix
	// callback (the sandboxed auto-fix session) and return a scripted outcome.
	CIFn func(CIWatch) ci.Outcome
	// SentryIssues are the Sentry issues SentryIssue answers, keyed by the ref's
	// String (`HERD-3P`, `issue 4504`); an unlisted ref is a 404. SentryErr, when
	// set, fails every read, as a missing token does.
	SentryIssues map[string]sentry.Issue
	SentryErr    error
	// APIErr is what AwaitAPI returns (nil = the API host resolves).
	APIErr error

	// --- tracker ---

	Trk        *FakeTracker
	TrackerErr error
	Prior      []filing.PriorFinding
	// FollowUps are the titles FiledFollowUps answers.
	FollowUps []string

	// --- recorded ---

	Agents  []AgentRun
	Shells  []ShellRun
	Watches []CIWatch
	Filed   []string
	Routed  []string
	// RoutedTeams are the team ids each RouteFindings filed project findings into.
	RoutedTeams []string
	// Unsettled are the unsettled keys each AlreadyFiled and RouteFindings call
	// was handed, in call order (#311).
	Unsettled [][]string
	Calls     []string
	// PRBodies are the bodies of every `gh pr create`, in order.
	PRBodies []string
	// PRLabels are the labels LabelPR added, in order.
	PRLabels []string
	// PREdits are the PR titles and descriptions EditPR wrote, in order.
	PREdits []PREdit
	// PRComments are the comments CommentPR posted, in order.
	PRComments []PRComment
}

// PRComment is one CommentPR call.
type PRComment struct {
	Number int
	Body   string
}

// PREdit is one EditPR call.
type PREdit struct {
	Number      int
	Title, Body string
}

var _ Host = (*Fake)(nil)

// NewFake returns a Fake scripted as a healthy host on the happy path, bound to the
// ticket slug over co.
func NewFake(co gitpkg.Checkout, slug string) *Fake {
	return &Fake{
		AgentOutcome: session.Outcome{ReviewVerdictEmitted: true},
		co:           co,
		slug:         slug,
		PRURL:        "https://github.com/acme/widgets/pull/1",
		PRThere:      true,
		OpenPRThere:  true,
		ChecksOK:     true,
		CI:           ci.Outcome{OK: true, Reason: "all checks green"},
		Trk:          NewFakeTracker(),
	}
}

// RunID is the fake run id every scripted name is stamped with.
func (f *Fake) RunID() string { return "fakerun" }

func (f *Fake) record(format string, a ...any) { f.Calls = append(f.Calls, fmt.Sprintf(format, a...)) }

// --- sandbox ---

func (f *Fake) Preflight() error { f.record("preflight"); return f.PreflightErr }

func (f *Fake) Agent(a AgentRun) Result {
	f.Agents = append(f.Agents, a)
	f.record("agent %s", a.Label)
	out := f.AgentOutcome
	if f.AgentFn != nil {
		out = f.AgentFn(len(f.Agents), a)
	}
	return Result{Outcome: out, Container: "fake-" + a.Label, Transcript: a.Label + ".jsonl", Attempts: 1}
}

func (f *Fake) Shell(s ShellRun) Result {
	f.Shells = append(f.Shells, s)
	f.record("shell %s", s.Label)
	out := f.ShellOutcome
	if f.ShellFn != nil {
		out = f.ShellFn(len(f.Shells), s)
	}
	return Result{Outcome: out, Container: "fake-" + s.Label, Transcript: s.Label + ".log", Attempts: 1}
}

func (f *Fake) AgentPreview(a AgentRun) []string {
	return []string{"run", "--name", "fake-" + a.Label, "claude", "-p", a.Prompt}
}

func (f *Fake) ShellPreview(s ShellRun) []string {
	return []string{"run", "--name", "fake-" + s.Label, "bash", "-c", s.Command}
}

// --- repo ---

// Worktree is the ticket's real worktree in the Fake's checkout.
func (f *Fake) Worktree() gitpkg.Worktree {
	if f.Branch != "" {
		return f.co.WorktreeOn(f.slug, f.Branch)
	}
	return f.co.Worktree(f.slug)
}

func (f *Fake) TicketAlreadyOnMain(key string) (gitpkg.Landed, bool) {
	return f.co.TicketAlreadyOnMain(key)
}
func (f *Fake) LandedSince(since time.Time) []gitpkg.Landed { return f.co.LandedSince(since) }
func (f *Fake) MissingADRs(nums []string) []string          { return f.co.MissingADRs(nums) }
func (f *Fake) ResolvedAdvisory(string, string) string      { return f.Resolved }

// --- remote ---

func (f *Fake) FetchMain() error {
	f.record("fetch-main")
	if f.FetchErr != nil {
		return f.FetchErr
	}
	return f.co.FetchMain()
}

func (f *Fake) Push() error {
	f.record("push")
	if f.PushErr != nil {
		return f.PushErr
	}
	return f.Worktree().Push()
}

func (f *Fake) PushForceWithLease() error {
	f.record("push-force")
	if f.ForcePushErr != nil {
		return f.ForcePushErr
	}
	return f.Worktree().PushForceWithLease()
}

func (f *Fake) CreatePR(title, body string) (string, error) {
	f.record("create-pr %s", title)
	f.PRBodies = append(f.PRBodies, body)
	if f.CreatePRErr != nil {
		return "", f.CreatePRErr
	}
	return f.PRURL, nil
}

func (f *Fake) LabelPR(url, label string) error {
	f.record("label-pr %s", label)
	if f.LabelErr != nil {
		return f.LabelErr
	}
	f.PRLabels = append(f.PRLabels, label)
	return nil
}

func (f *Fake) EditPR(number int, title, body string) error {
	f.record("edit-pr %d", number)
	if f.EditPRErr != nil {
		return f.EditPRErr
	}
	f.PREdits = append(f.PREdits, PREdit{Number: number, Title: title, Body: body})
	return nil
}

func (f *Fake) CommentPR(number int, body string) error {
	f.record("comment-pr %d", number)
	if f.CommentPRErr != nil {
		return f.CommentPRErr
	}
	f.PRComments = append(f.PRComments, PRComment{Number: number, Body: body})
	return nil
}

func (f *Fake) AwaitAPI() error {
	f.record("await-api")
	return f.APIErr
}

func (f *Fake) PRExists() bool                 { f.record("pr-exists"); return f.PRThere }
func (f *Fake) OpenPRExists() bool             { f.record("open-pr-exists"); return f.OpenPRThere }
func (f *Fake) ChecksReadable() (bool, string) { return f.ChecksOK, f.ChecksDetail }

func (f *Fake) WatchCI(w CIWatch) ci.Outcome {
	f.Watches = append(f.Watches, w)
	f.record("watch-ci")
	if f.CIFn != nil {
		return f.CIFn(w)
	}
	return f.CI
}

// --- tracker + findings ---

func (f *Fake) SentryIssue(r sentry.Ref) (sentry.Issue, error) {
	f.record("sentry %s", r)
	if f.SentryErr != nil {
		return sentry.Issue{}, f.SentryErr
	}
	i, ok := f.SentryIssues[r.String()]
	if !ok {
		return sentry.Issue{}, fmt.Errorf("Sentry answered HTTP 404 for %s", r)
	}
	return i, nil
}

func (f *Fake) Tracker() (tracker.Tracker, error) {
	if f.TrackerErr != nil {
		return nil, f.TrackerErr
	}
	return f.Trk, nil
}

func (f *Fake) AlreadyFiled(_, _ string, unsettled []string) []filing.PriorFinding {
	f.Unsettled = append(f.Unsettled, unsettled)
	return f.Prior
}

func (f *Fake) FiledFollowUps(_, _ string) []string { return f.FollowUps }

func (f *Fake) FileFindings(findingsDir, teamID, key string) {
	f.Filed = append(f.Filed, key)
	f.record("file-findings %s", key)
}

func (f *Fake) RouteFindings(findingsDir, teamID, key string, unsettled []string) {
	f.Unsettled = append(f.Unsettled, unsettled)
	f.Routed = append(f.Routed, key)
	f.RoutedTeams = append(f.RoutedTeams, teamID)
	f.record("route-findings %s", key)
}

// FakeTracker is the scripted tracker.Tracker behind [Fake]. Every mutation is
// recorded so a test can assert the claim/release choreography (ADR-0003) without
// a live tracker.
type FakeTracker struct {
	Ticket ticket.Ticket
	// Team is the findings team FindingsTeam resolves.
	Team      string
	TeamErr   error
	FetchErr  error
	ClaimErr  error
	ReleErr   error
	CancelErr error
	BlockErr  error
	CommentEr error
	ReadyErr  error

	Fetched  []string
	Claimed  []string
	Released []string
	Canceled []string
	Blocked  []string
	Comments []string
	// CommentedOn are the keys AddComment wrote Comments to, in the same order.
	CommentedOn []string
	// Findings are the filed findings SearchFindings lists (#311).
	Findings  []tracker.ExistingFinding
	SearchErr error
}

var _ tracker.Tracker = (*FakeTracker)(nil)

// NewFakeTracker returns a tracker that resolves one ordinary ticket.
func NewFakeTracker() *FakeTracker {
	return &FakeTracker{Ticket: ticket.Ticket{Identifier: "PROJ-1", Title: "a ticket", TeamID: "team"}, Team: "team"}
}

func (t *FakeTracker) FetchTicket(key tracker.Key) (ticket.Ticket, error) {
	t.Fetched = append(t.Fetched, key)
	if t.FetchErr != nil {
		return ticket.Ticket{}, t.FetchErr
	}
	tk := t.Ticket
	if tk.Identifier == "" {
		tk.Identifier = key
	}
	return tk, nil
}

func (t *FakeTracker) SelectNextTicket(...tracker.Key) (ticket.Ticket, bool, error) {
	return ticket.Ticket{}, false, nil
}

func (t *FakeTracker) MoveToInProgress(key tracker.Key) error {
	t.Claimed = append(t.Claimed, key)
	return t.ClaimErr
}

// StillReady reports a ticket claimed and not since released as taken, so a
// test that claims twice sees the second claim lost.
func (t *FakeTracker) StillReady(key tracker.Key) (bool, error) {
	held := 0
	for _, k := range t.Claimed {
		if k == key {
			held++
		}
	}
	for _, k := range t.Released {
		if k == key {
			held--
		}
	}
	return held <= 0, t.ReadyErr
}

func (t *FakeTracker) ReleaseToTodo(key tracker.Key) error {
	t.Released = append(t.Released, key)
	return t.ReleErr
}

func (t *FakeTracker) MoveToCanceled(key tracker.Key) error {
	t.Canceled = append(t.Canceled, key)
	return t.CancelErr
}

func (t *FakeTracker) MarkBlocked(key tracker.Key) error {
	t.Blocked = append(t.Blocked, key)
	return t.BlockErr
}

func (t *FakeTracker) ListInProgressClaims() ([]tracker.InProgressClaim, error) { return nil, nil }

func (t *FakeTracker) FileFinding(findings.Finding, tracker.FileFindingOptions) (tracker.CreatedIssue, error) {
	return tracker.CreatedIssue{}, nil
}

func (t *FakeTracker) SearchFindings(string) ([]tracker.ExistingFinding, error) {
	return t.Findings, t.SearchErr
}

func (t *FakeTracker) FindingsTeam() (string, error) { return t.Team, t.TeamErr }

func (t *FakeTracker) RecordOccurrence(tracker.Key, tracker.Key) (int, error) { return 0, nil }

func (t *FakeTracker) AddComment(key tracker.Key, body string) error {
	t.Comments = append(t.Comments, body)
	t.CommentedOn = append(t.CommentedOn, key)
	return t.CommentEr
}
