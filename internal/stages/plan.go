package stages

import (
	"fmt"
	"strings"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/fix"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/sentry"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// Subject is what a Stage plans its runs against: the ticket, where its worktree
// and branch live, and its log dir (where the findings dropboxes sit).
type Subject struct {
	Ticket       ticket.Ticket
	Slug         string
	WorktreePath string
	Branch       string
	LogDir       string
	// Base is the commit the branch was cut from or last rebased onto, resolved
	// host-side when the Stage runs; the review and retrospective prompts scope
	// their diff to it (#86). A plan built before then leaves it empty.
	Base string
	// Sentry is what the host fetched of the Sentry issues the ticket cites, for
	// the implementation and review prompts (#211); nil when the feature is off.
	Sentry *sentry.Snapshot
	// GreenBase is the base SHA this run's implementation stage gated green.
	// The implementation stage sets it only for a base-repair ticket, whose
	// envelope names it (#278); the retrospective leaves the base-gates-red class
	// unsettled on it (#311). Empty otherwise.
	GreenBase string
	// Landed is the commits that reached main after the ticket was filed and
	// changed a file it names, for the implementation prompt (#335).
	Landed []prompt.Landed
	// PriorResolved is the verdict of the ticket's last run, when it found the
	// ticket already resolved on main, for the implementation prompt (#480).
	PriorResolved *prompt.PriorResolved
	// FiledFollowUps are the titles of the open follow-ups already filed for the
	// ticket, for the implementation prompt (#491).
	FiledFollowUps []string
	// MissingADRs are the numbers of the ADRs the ticket cites that origin/main has
	// no file for, for the implementation and review prompts (#502).
	MissingADRs []string
	// Unhanded is the recovery checkpoint at the branch tip that review is told to
	// take on as unhanded-off work (#431); nil when the tip was handed off.
	Unhanded *prompt.Unhanded
	// WorktreeGone marks a retrospective whose worktree is not on disk at launch
	// while origin still has the branch: its prompt reads the change from the
	// remote-tracking ref instead of the absent worktree (#467).
	WorktreeGone bool
}

// NewSubject resolves identifier's worktree and branch through p — the run's Host,
// or a dry-run's hostio.NewPreview, either bound to identifier's ticket — so a plan
// never re-derives either.
func NewSubject(p hostio.Planner, identifier, logDir string, t ticket.Ticket) Subject {
	wt := p.Worktree()
	return Subject{Ticket: t, Slug: ticket.Slug(identifier), WorktreePath: wt.Path(), Branch: wt.Branch(), LogDir: logDir}
}

// Step is one entry in a Stage's plan: a container the Stage launches (exactly one
// of Agent or Shell), or a Note for a host-side step with no container — or for a
// container the Stage deliberately skips, so the plan says so rather than omit it.
type Step struct {
	Title string
	Agent *hostio.AgentRun
	Shell *hostio.ShellRun
	Note  string
}

// StagePlan is a Stage's runs, in launch order, described once as the specs it
// hands the Runner. The Stage launches them; a dry-run renders them through the
// Runner's previews. Retry schedules are attached at launch, not planned: they are
// how a run is retried, not what it runs, and a retry launches the same spec.
type StagePlan struct {
	Stage string
	Steps []Step
}

// Agents is the plan's agent sessions, in order.
func (p StagePlan) Agents() []hostio.AgentRun {
	var out []hostio.AgentRun
	for _, s := range p.Steps {
		if s.Agent != nil {
			out = append(out, *s.Agent)
		}
	}
	return out
}

// Shells is the plan's worktree shell containers, in order.
func (p StagePlan) Shells() []hostio.ShellRun {
	var out []hostio.ShellRun
	for _, s := range p.Steps {
		if s.Shell != nil {
			out = append(out, *s.Shell)
		}
	}
	return out
}

// Render prints the plan for --dry-run: each agent's resolved prompt and every
// container's argv, previewed through pr so the Runner — never the Stage — names
// the container.
func (p StagePlan) Render(pr hostio.Planner) string {
	var b strings.Builder
	for _, s := range p.Steps {
		switch {
		case s.Agent != nil:
			fmt.Fprintf(&b, "\n--- %s prompt ---\n%s\n", s.Title, s.Agent.Prompt)
			fmt.Fprintf(&b, "\n--- %s docker command ---\ndocker %s\n", s.Title, strings.Join(pr.AgentPreview(*s.Agent), " "))
		case s.Shell != nil:
			fmt.Fprintf(&b, "\n--- %s docker command ---\ndocker %s\n", s.Title, strings.Join(pr.ShellPreview(*s.Shell), " "))
		default:
			fmt.Fprintf(&b, "\n--- %s ---\n%s\n", s.Title, s.Note)
		}
	}
	return b.String()
}

// ImplementationPlan is what [Implementation] launches for s: the host-side
// worktree creation, the Consumer's post_create hook, the Gates over the untouched
// base (#125), then the /tdd session.
// resume picks the Implement prompt variant (the host chooses it from the branch).
func ImplementationPlan(cfg config.Config, s Subject, resume prompt.Resume) StagePlan {
	steps := []Step{{
		Title: "worktree creation",
		Note:  fmt.Sprintf("host-side: git worktree add -b %s %s (based on origin/main), unless it already exists", s.Branch, s.WorktreePath),
	}}
	if cfg.PostCreate != "" {
		run := postCreateRun(cfg, s.WorktreePath)
		steps = append(steps, Step{Title: "post_create hook", Shell: &run})
	} else {
		steps = append(steps, Step{Title: "post_create hook", Note: "(none — no post_create hook configured)"})
	}
	for _, g := range cfg.Gates {
		run := fix.GateRun(cfg, s.WorktreePath, baseGateStep, g)
		steps = append(steps, Step{Title: fmt.Sprintf("base gate %q (once per base SHA; a red base holds the ticket — #125)", g.Name), Shell: &run})
	}
	run := implementationRun(cfg, s, resume)
	steps = append(steps, Step{Title: implementationSession, Agent: &run})
	return StagePlan{Stage: implementationSession, Steps: steps}
}

// ReviewPlan is what [Review] launches for s: the post_create re-provision, the
// cold review session, then one container per declared Gate, in order (BEH-634).
// prior is the verdict a previous review emitted over the same HEAD (#44), or nil.
func ReviewPlan(cfg config.Config, s Subject, prior *prompt.PriorReview) StagePlan {
	var steps []Step
	if cfg.PostCreate != "" {
		run := prepRun(cfg, s.WorktreePath)
		steps = append(steps, Step{Title: prepStep, Shell: &run})
	} else {
		steps = append(steps, Step{Title: prepStep, Note: "(none — the Consumer declares no post_create)"})
	}
	run := reviewRun(cfg, s, prior, nil)
	steps = append(steps, Step{Title: reviewSession, Agent: &run})
	for _, g := range cfg.Gates {
		run := fix.GateRun(cfg, s.WorktreePath, gateStep, g)
		steps = append(steps, Step{Title: fmt.Sprintf("gate %q", g.Name), Shell: &run})
	}
	return StagePlan{Stage: reviewSession, Steps: steps}
}

// RetrospectivePlan is what [Retrospective] launches for s: one session.
func RetrospectivePlan(cfg config.Config, s Subject, filed []prompt.FiledFinding) StagePlan {
	run := retrospectiveRun(cfg, s, filed)
	return StagePlan{Stage: retrospectiveSession, Steps: []Step{{Title: retrospectiveSession, Agent: &run}}}
}

// The run builders below are the one description of each container. The plans
// above compose them and the Stage bodies launch them, so a dry-run cannot show a
// run the Stage would not launch.

// postCreateRun runs the Consumer's post_create hook in the fresh worktree.
func postCreateRun(cfg config.Config, worktreePath string) hostio.ShellRun {
	return hostio.ShellRun{Label: postCreateStep, Command: cfg.PostCreate, WorktreePath: worktreePath, Cap: cfg.TddTimeout}
}

// implementationRun is the /tdd session. A multi-file extract-and-rewire
// refactor gets a larger active-time cap (tddCap, BEH-441/BEH-688). Like every
// ticket session it starts in the worktree (#245), so the envelope names the
// worktree by its absolute path.
func implementationRun(cfg config.Config, s Subject, resume prompt.Resume) hostio.AgentRun {
	pctx := prompt.Context{Ticket: s.Ticket, Slug: s.Slug, BranchPrefix: cfg.BranchPrefix, Tracker: cfg.Tracker.Kind, WorktreePath: s.WorktreePath, Body: cfg.Prompts.Implement, Resume: resume, Sentry: s.Sentry, GreenBase: s.GreenBase, Landed: s.Landed, PriorResolved: s.PriorResolved, FiledFollowUps: s.FiledFollowUps, MissingADRs: s.MissingADRs, Gates: promptGates(cfg)}
	return hostio.AgentRun{
		Label:       implementationSession,
		Role:        sandbox.RoleImplementation,
		Model:       cfg.ImplementationModel,
		Prompt:      prompt.For(prompt.Implement, pctx),
		Warnings:    prompt.BodyWarnings(pctx),
		FindingsDir: runlog.FindingsDir(s.LogDir, implementationSession),
		Cap:         tddCap(cfg, s.Ticket),
		WorkDir:     s.WorktreePath,
	}
}

// prepRun re-provisions the worktree (post_create) before the cold review (BEH-490).
func prepRun(cfg config.Config, worktreePath string) hostio.ShellRun {
	return hostio.ShellRun{Label: prepStep, Command: cfg.PostCreate, WorktreePath: worktreePath, Cap: cfg.ReviewTimeout}
}

// reviewRun is the cold /review-worktree session. Review emits no findings
// (retrospective owns them), so it mounts no dropbox. A non-nil redGate is the
// re-launch over a host gate that went red after the session (#111, #400).
func reviewRun(cfg config.Config, s Subject, prior *prompt.PriorReview, redGate *prompt.RedGate) hostio.AgentRun {
	pctx := prompt.Context{
		Ticket: s.Ticket, Slug: s.Slug, BranchPrefix: cfg.BranchPrefix, Branch: s.Branch, Tracker: cfg.Tracker.Kind, WorktreePath: s.WorktreePath, Body: cfg.Prompts.Review,
		PriorReview: prior, RedGate: redGate, Base: s.Base, Sentry: s.Sentry, Unhanded: s.Unhanded, MissingADRs: s.MissingADRs, Gates: promptGates(cfg),
	}
	return hostio.AgentRun{
		Label:    reviewSession,
		Role:     sandbox.RoleReview,
		Model:    cfg.ReviewModel,
		Prompt:   prompt.For(prompt.Review, pctx),
		Warnings: prompt.BodyWarnings(pctx),
		Cap:      cfg.ReviewTimeout,
		WorkDir:  s.WorktreePath,
	}
}

// resolutionReviewRun is the scoped review of what a pre-push conflict resolution
// wrote beyond the conflicted files (#114). Its base is the one the branch now
// sits on, so the envelope's range is the resolved branch.
func resolutionReviewRun(cfg config.Config, s Subject, base string, r *prompt.Resolution) hostio.AgentRun {
	s.Base = base
	run := reviewRun(cfg, s, nil, nil)
	run.Label = reviewSession + "-resolution"
	pctx := prompt.Context{
		Ticket: s.Ticket, Slug: s.Slug, BranchPrefix: cfg.BranchPrefix, Branch: s.Branch, Tracker: cfg.Tracker.Kind, WorktreePath: s.WorktreePath, Body: cfg.Prompts.Review,
		Base: s.Base, Resolution: r, Sentry: s.Sentry, MissingADRs: s.MissingADRs, Gates: promptGates(cfg),
	}
	run.Prompt = prompt.For(prompt.Review, pctx)
	run.Warnings = prompt.BodyWarnings(pctx)
	return run
}

// promptGates is the Consumer's gates as a session prompt names them; the
// Implement and Review envelopes hand on each one's list command (#496).
func promptGates(cfg config.Config) []prompt.Gate {
	gates := make([]prompt.Gate, len(cfg.Gates))
	for i, g := range cfg.Gates {
		gates[i] = prompt.Gate{Name: g.Name, Command: g.Command, ListCommand: g.ListCommand}
	}
	return gates
}

// retrospectiveRun is the retrospective session, handed the finding classes a
// prior run already filed as settled context (BEH-539). A run that left no
// transcripts gives it nothing to study, which its launch says (#219). It starts
// in the worktree (#245), so the log dir it is pointed at is absolute: the logs
// live under the checkout, not under the worktree.
func retrospectiveRun(cfg config.Config, s Subject, filed []prompt.FiledFinding) hostio.AgentRun {
	pctx := prompt.Context{
		Ticket: s.Ticket, Slug: s.Slug, BranchPrefix: cfg.BranchPrefix, Branch: s.Branch, Tracker: cfg.Tracker.Kind, WorktreePath: s.WorktreePath, WorktreeGone: s.WorktreeGone, Body: cfg.Prompts.Retro, Filed: filed, Base: s.Base,
		LogDir: s.LogDir, Transcripts: runLogs(s.LogDir),
	}
	warnings := prompt.BodyWarnings(pctx)
	if len(pctx.Transcripts) == 0 {
		warnings = append(warnings, "no transcripts under "+s.LogDir+" — the retrospective has no session to study and can find little (#219)")
	}
	return hostio.AgentRun{
		Label:       retrospectiveSession,
		Role:        sandbox.RoleRetrospective,
		Model:       cfg.RetrospectiveModel,
		Prompt:      prompt.For(prompt.Retrospective, pctx),
		Warnings:    warnings,
		FindingsDir: runlog.FindingsDir(s.LogDir, retrospectiveSession),
		Cap:         cfg.RetrospectiveTimeout,
		WorkDir:     s.WorktreePath,
	}
}
