// Package tracker is the host-side issue-tracker port (ADR-0010, supersedes
// ADR-0001). The harness owns all tracker I/O on the host; no tracker credential
// or MCP ever enters the sandbox. The port is the lowest common denominator of the
// three layers the harness uses — ticket source, queue+claim/release, findings
// sink — so Linear, Jira, and GitHub Issues each sit behind it as one adapter.
//
// The interface stays LCD by design: capabilities unique to one tracker (Linear
// sub-issues vs Jira sub-tasks vs GitHub task-lists) are normalized to "children"
// or dropped, never leaked into the port.
package tracker

import (
	"time"

	"github.com/danoleary/agent-harness/internal/findings"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// Key is the tracker-agnostic ticket identifier (`BEH-123`, `PROJ-123`, `#123`)
// the harness slugs branches from and greps `main` history with (CONTEXT.md). The
// harness treats it as an opaque string the adapter produces — nothing downstream
// may assume the `BEH-` shape. It is a string alias, not a distinct type, so the
// identifier threaded through the existing git/prompt/stage plumbing keeps flowing
// unchanged; the type exists to name the concept at the port boundary.
type Key = string

// FileFindingOptions parameterises filing one finding into the sink.
type FileFindingOptions struct {
	// TeamID is the tracker-native container the finding is created in (a Linear
	// team UUID; a Jira project; a GitHub repo). Opaque to the harness.
	TeamID string
	// RelatedKey is the Key of the ticket whose session surfaced this finding.
	RelatedKey Key
	// Ready asks the sink to file the finding agent-ready too (ADR-0033): the
	// router sets it unless the finding needs a human or reads as a probable
	// duplicate. A sink with no ready marker configured ignores it.
	Ready bool
}

// CreatedIssue is the result of filing a finding: the new issue's Key and URL.
type CreatedIssue struct {
	Identifier string `json:"identifier"`
	URL        string `json:"url"`
}

// ExistingFinding is an already-filed finding, returned by the sink so filing can
// skip duplicates. Key is the dedup fingerprint recovered from the issue body's
// marker (empty when the issue carries none). Closed is true when the issue is in
// a terminal state — a closed match must NOT suppress a re-file, so a wontfix
// can't permanently mask a real regression. FollowUpOf is the worked ticket a
// follow-up was filed for, read from its body's footer
// (findings.ExtractFollowUpOf); empty for any other finding (#491).
type ExistingFinding struct {
	Identifier string
	Title      string
	Key        string
	Closed     bool
	FollowUpOf string
}

// TicketSource resolves a Key to the ticket context the harness injects into a
// session (ADR-0010 layer 1). Children (Linear sub-issues / Jira sub-tasks) arrive
// normalized on the ticket, per the LCD constraint.
type TicketSource interface {
	FetchTicket(key Key) (ticket.Ticket, error)
}

// InProgressClaim is one agent-claimed In Progress ticket, carrying the raw signals
// the stale-claim reaper needs to decide abandonment (BEH-677): when it was claimed
// (StartedAt) and whether it has anything to show for the claim (HasLinkedPR). A
// claim past the grace TTL with no linked PR (and no branch, checked separately) is
// a dead claim to release back to Todo.
type InProgressClaim struct {
	Identifier  string
	StartedAt   time.Time
	HasLinkedPR bool
}

// Queue is the select + claim/release layer (ADR-0010 layer 2): pick the next
// ready ticket and move it to/from an in-progress state. SelectNextTicket is a
// pure read (ok=false means the queue is empty) so claim-on-select (ADR-0003) is
// the caller composing it with MoveToInProgress; ReleaseToTodo undoes a claim that
// yielded nothing. ListInProgressClaims is the reaper's read: the agent-claimed
// In Progress set, so a claim stranded by a dead agent (no branch/PR past the TTL)
// can be released back to Todo (BEH-677).
type Queue interface {
	// SelectNextTicket passes over any Key in skip: a ticket selection deferred
	// this poll (#97), so the next ready ticket gets its turn.
	SelectNextTicket(skip ...Key) (ticket.Ticket, bool, error)
	MoveToInProgress(key Key) error
	// StillReady re-reads one selected ticket and reports whether it is still
	// unclaimed. Selection reads a queue that can lag a claim another loop instance
	// made a moment ago; this read goes to the ticket itself, so claim-on-select
	// can confirm it before claiming (#89).
	StillReady(key Key) (bool, error)
	ReleaseToTodo(key Key) error
	// MoveToCanceled moves a ticket into the tracker's terminal canceled state,
	// consuming a recommend-close verdict (BEH-682): a run that found the branch
	// makes zero net change is a superseded/duplicate ticket, closed rather than
	// left claimed. Terminal, so the ticket leaves both the select and reap pools —
	// unlike ReleaseToTodo, which returns it to the queue for a later run.
	MoveToCanceled(key Key) error
	// MarkBlocked adds the configured blocked label to a ticket, handing it to a
	// human: selection screens a blocked ticket out until a person removes the label
	// (#230). It leaves the ticket's state alone. With no blocked label configured
	// it returns an error and changes nothing.
	MarkBlocked(key Key) error
	ListInProgressClaims() ([]InProgressClaim, error)
}

// FindingsSink files and dedups findings (ADR-0010 layer 3). SearchFindings lists
// the open filed findings so File can skip duplicates; RecordOccurrence bumps an
// already-tracked finding instead of filing a duplicate. FindingsTeam is the
// container a finding files into when no ticket names one — a PR loop's run works
// a PR, not a ticket (ADR-0038). Best-effort by contract (ADR-0001): callers
// degrade every failure to narration, never a crash.
type FindingsSink interface {
	FileFinding(f findings.Finding, opts FileFindingOptions) (CreatedIssue, error)
	SearchFindings(teamID string) ([]ExistingFinding, error)
	FindingsTeam() (string, error)
	RecordOccurrence(key, relatedKey Key) (count int, err error)
}

// Tracker is the full host-side port: the three ADR-0010 layers plus AddComment, a
// cross-cutting breadcrumb the harness leaves on a worked ticket when a reviewed
// branch can't be auto-rebased (BEH-581). One adapter — Linear, Jira, or GitHub
// Issues — implements it, selected by `.agent-harness/config` (ADR-0008).
type Tracker interface {
	TicketSource
	Queue
	FindingsSink
	AddComment(key Key, body string) error
}

// Backlog is the triage layer (ADR-0045): the tickets a human has not yet marked
// ready for an agent, and the one write that marks one. It is a capability apart
// from [Tracker] rather than a fourth layer of it, because only the trackers whose
// readiness is a label have it: Linear and GitHub Issues. Jira's ready queue is a
// JQL query the harness cannot add a ticket to, so its adapter does not implement
// it, and a triage loop over Jira is refused when it starts.
type Backlog interface {
	// Untriaged lists the open, unassigned tickets that do not carry the ready
	// label and are neither blocked nor claimed: on Linear, the team's issues in a
	// backlog or unstarted state; on GitHub, the repo's open issues. Each carries
	// its Labels. Highest priority first where the tracker has one, else oldest
	// first.
	Untriaged() ([]ticket.Ticket, error)
	// MarkReady adds the ready label, which puts the ticket in the ready queue. On
	// Linear it also moves a ticket in a backlog state to the team's unstarted
	// "Todo" state, which is where selection reads; a ticket a human has meanwhile
	// moved anywhere else keeps its state.
	MarkReady(key Key) error
}
