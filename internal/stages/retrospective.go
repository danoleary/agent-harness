package stages

import (
	"errors"
	"fmt"
	"net"

	"github.com/danoleary/agent-harness/internal/basegate"
	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/filing"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/verify"
)

// retrospectiveSession prefixes this stage's transcript + findings dir under the
// ticket's log dir.
const retrospectiveSession = "retrospective"

// toPromptFindings maps the filing layer's already-filed finding classes to the
// prompt layer's shape, keeping the two packages decoupled (neither imports the
// other's type).
func toPromptFindings(prior []filing.PriorFinding) []prompt.FiledFinding {
	if len(prior) == 0 {
		return nil
	}
	out := make([]prompt.FiledFinding, len(prior))
	for i, p := range prior {
		out[i] = prompt.FiledFinding{Key: p.Key, Title: p.Title}
	}
	return out
}

// Retrospective runs the third and terminal stage: the /retrospective skill over
// a ticket's prior session transcripts, then routes whatever harness-improvement
// findings the session dropped by audience. Ground truth is the *presence* of
// /findings/out.json (an empty `[]` is success; absent means it never ran). On a
// fully clean ticket (branch pushed + findings filed) it tears the worktree down.
// Every host-side effect goes through h, so the whole body is reachable from a
// test with hostio.NewFake over a temp repo.
func Retrospective(h hostio.Host, cfg config.Config, log *runlog.Logger, args Args) Result {
	wt := h.Worktree()
	f := newFrame(h, log, retrospectiveSession, args.Identifier)
	f.start(args.DryRun)

	// Skip a misscheduled retrospective host-side, before the tracker fetch and the
	// sandbox cap: a ticket whose upstream /tdd + /review steps produced neither a
	// feature branch nor any session transcript has nothing to retrospect, so the
	// session could only emit an empty [] that masks the misscheduling or manufacture
	// a self-referential finding about the missing inputs (BEH-553). The skip is
	// BOTH-absent, deliberately not either-absent: the pipeline runs the retrospective
	// even on a *failed* slice ("exactly the run worth mining"), which routinely has
	// transcripts but no branch — one real input is enough to proceed. A skip is a
	// clean no-op, not a failure — return OK so it never reds the pipeline.
	if pre := verify.RetrospectivePreconditions(wt, hasUpstreamTranscripts(log.Dir)); !pre.OK {
		log.Event(fmt.Sprintf("retrospective ⊘ skipped %s — %s", args.Identifier, pre.Reason))
		return Result{OK: true}
	}

	// The ticket is fetched for its team id (findings are filed back into it) and
	// for narration. Retrospective runs *last* and never claims the ticket — the
	// implementation tool already moved it to In Progress.
	//
	// A fetch that never reached the tracker — the host's DNS or network is down,
	// as it was when the review before it lost the API (#486) — defers the step
	// rather than ending the run on a hard error: a session could not file its
	// findings anyway, and the transcripts stay under the ticket's logs for the
	// next run's retrospective.
	_, t, err := f.fetch()
	if Unreachable(err) {
		log.Event(fmt.Sprintf("retrospective ⏸ deferred %s — the tracker is unreachable (%v); no session launched, and the transcripts stay for the next run's retrospective (#486)", args.Identifier, err))
		return Result{OK: true}
	}
	if err != nil {
		return Result{Err: err}
	}

	if !args.DryRun {
		restoreWorktree(wt, log)
	}
	subject := NewSubject(h, args.Identifier, log.Dir, t)
	subject.GreenBase = args.GreenBase
	inWorktree := !args.DryRun && wt.Exists()
	res := RetrospectiveOver(h, cfg, log, subject, args.DryRun)
	// The session reads the branch's change in the worktree, and nothing in the run
	// removes it before the reap below. One gone when the session ends was removed
	// from under it by something outside the run, which the session met only as an
	// opaque deleted cwd; it is named here, in the run's own log (#404).
	if inWorktree && !wt.Exists() {
		log.Event(fmt.Sprintf("retrospective ⚠ the worktree %s was removed while the retrospective session ran in it — something outside the run removed it; %s still has the change (#404)", wt.Path(), wt.Branch()))
	}
	if !res.OK || args.DryRun {
		return res
	}

	// Reap the worktree only once the work has escaped it — retrospective filed AND
	// the branch has reached a PR (verify.WorktreeReap owns the rule and the why).
	// The worktree tears down host-side; the real-path mount makes its .git pointer
	// resolve from the main checkout.
	// WorktreeReap checks the push first and returns, so an unpushed branch never
	// spends the gh round-trip PRExists costs. A run that never made a worktree has
	// none to reap, and asking git to remove one only logs a failed removal (#331).
	if !wt.Exists() {
		return Result{OK: true}
	}
	reap := verify.WorktreeReap(wt, h.PRExists)
	if !reap.OK {
		log.Event("worktree kept — " + reap.Reason)
		return Result{OK: true}
	}
	// The run's own occupancy lock, or a killed run's, would refuse the removal
	// (#481).
	Vacate(wt, log)
	if err := wt.Remove(); err != nil {
		log.Event("worktree kept — removal failed: " + err.Error())
	} else {
		log.Event("worktree removed — " + reap.Reason)
	}

	return Result{OK: true}
}

// restoreWorktree re-creates the run's worktree from its branch when the worktree
// is gone but the branch is not (#384). The stages before keep the worktree for
// the retrospective, so one missing here was removed from under the run, and the
// session would start in the host checkout: with that checkout's skills and rules,
// not the branch's, and with the worktree its prompt names absent. The branch is
// re-attached as it stands, so nothing on it is lost. A run with no branch has no
// worktree to restore, and a failed re-creation leaves the session to the host
// checkout, as before, saying why.
func restoreWorktree(wt gitpkg.Worktree, log *runlog.Logger) {
	if wt.Exists() || !wt.BranchExists() {
		return
	}
	if err := wt.Create(); err != nil {
		log.Event(fmt.Sprintf("retrospective ⚠ worktree %s is gone and could not be re-created from %s (%v) — the session starts in the host checkout (#384)", wt.Path(), wt.Branch(), err))
		return
	}
	log.Event(fmt.Sprintf("retrospective ↺ worktree %s was gone — re-created it from %s, so the session reads the branch there, not in the host checkout (#384)", wt.Path(), wt.Branch()))
	occupy(wt, log)
}

// worktreeGone reports whether the retrospective must read the branch's change
// from its remote-tracking ref: the worktree is not on disk, so the session starts
// in the host checkout, where a `git -C` on the worktree fails and the local branch
// may be gone too (#467). A branch origin does not have either keeps the prompt as
// it was: there is no ref to point the session at.
func worktreeGone(wt gitpkg.Worktree, log *runlog.Logger) bool {
	if wt.Exists() {
		return false
	}
	tracking := "refs/remotes/origin/" + wt.Branch()
	if _, err := wt.RefSHA(tracking); err != nil {
		return false
	}
	log.Event(fmt.Sprintf("retrospective ⚠ worktree %s is not on disk — the session starts in the host checkout and reads the change from origin/%s (#467)", wt.Path(), wt.Branch()))
	return true
}

// FindingsTeam is where a retrospective over a Work item no ticket names files
// its project findings: the tracker's findings team — the configured repo,
// project or team (ADR-0038). The PR loop and the security-alerts loop ask for
// it. A tracker that cannot name one leaves it empty, with one warning line in
// who's voice, and only harness findings are routed.
func FindingsTeam(h hostio.Host, log *runlog.Logger, who, key string) string {
	trk, err := h.Tracker()
	if err != nil {
		log.Event(fmt.Sprintf("%s … warning: no tracker for %s's project findings: %v", who, key, err))
		return ""
	}
	team, err := trk.FindingsTeam()
	if err != nil {
		log.Event(fmt.Sprintf("%s … warning: no tracker team for %s's project findings: %v", who, key, err))
	}
	return team
}

// RetrospectiveOver runs the retrospective session over subject's transcripts
// (everything under its log dir) and routes the findings it drops by audience. It
// is the part of the stage that needs no tracker ticket: the ticket pipeline runs
// it over the ticket it fetched, the PR loop over the PR it fixed (ADR-0019), and
// the security-alerts loop over the package it fixed (ADR-0040).
// Ground truth is the *presence* of /findings/out.json (an empty `[]` is success;
// absent means it never ran). A dry-run prints the plan and launches nothing.
func RetrospectiveOver(h hostio.Host, cfg config.Config, log *runlog.Logger, subject Subject, dryRun bool) Result {
	t := subject.Ticket
	subject.Base, _ = h.Worktree().BaseSHA()
	f := newFrame(h, log, retrospectiveSession, t.Identifier)
	findingsDir := runlog.FindingsDir(subject.LogDir, retrospectiveSession)
	// Gather the finding classes already filed (the team's open findings, every
	// open harness finding across all tickets, and this ticket's prior dropbox) so
	// the session treats them as settled and reuses their keys instead of
	// re-deriving them under new ones (BEH-539, #65). MUST run before the dropbox
	// is readied, which wipes that prior dropbox.
	//
	// On a run whose base gated green, an open base-gates-red finding is stale:
	// it is neither settled nor a dedup target, so a real red the session reports
	// files fresh instead of recurring on it (#311). A human closes the stale one.
	var unsettled []string
	if subject.GreenBase != "" {
		unsettled = []string{basegate.FindingKey}
	}
	prior := h.AlreadyFiled(findingsDir, t.TeamID, unsettled)
	if len(prior) > 0 {
		log.Event(fmt.Sprintf("retrospective: %d already-filed finding class(es) passed to the session as settled context", len(prior)))
	}
	if res, ok := f.dropbox(findingsDir); !ok {
		return res
	}

	filed := toPromptFindings(prior)
	if dryRun {
		log.Event("dry-run — not launching the container")
		fmt.Print(RetrospectivePlan(cfg, subject, filed).Render(h))
		return Result{OK: true}
	}

	// Fail fast if Docker can't run the container before launching the session.
	if err := h.Preflight(); err != nil {
		return Result{Err: err}
	}

	subject.WorktreeGone = worktreeGone(h.Worktree(), log)
	outcome := f.launch(retrospectiveRun(cfg, subject, filed), "").Outcome
	if res, ok := f.interrupted(outcome); ok {
		return res
	}

	// A spending-cap abort can fire after the skill wrote its up-front default `[]`
	// (BEH-536's incremental write), leaving an empty dropbox that the ground-truth
	// check below would read as "ran, found nothing" — masking the abort and
	// suppressing the retry-after-reset. Drop that empty default so the "absent file
	// = never ran" contract holds and the abort routes to ↻ retry; any real findings
	// written before the cap fired are preserved and still filed (BEH-568).
	if outcome.SpendingCapAbort {
		if removed, err := filing.ClearEmptyDropbox(findingsDir); err != nil {
			log.Event("retrospective ⚠ could not clear empty dropbox after spending-cap abort: " + err.Error())
		} else if removed {
			log.Event("retrospective — cleared the default empty dropbox left by the spending-cap abort (preserving the 'never ran' contract)")
		}
	}

	// Ground truth, never self-report: the retrospective ran iff it wrote the
	// findings dropbox. An empty `[]` is still present → success; an absent file
	// means the step never ran (DESIGN.md "Success is ground-truth"). Three
	// absent-dropbox cases aren't the agent's fault and get the retry class (↻),
	// not the misleading generic "never ran" (✗): a spending-cap abort (BEH-494),
	// a 137 kill — OOM or wall-clock cap — that struck after the read-heavy
	// analysis but before the write (BEH-536), and a turn-0 no-op whose prompt
	// crashed the session before any work (BEH-709).
	result := verify.Retrospective(filing.DropboxExists(findingsDir), outcome)
	switch {
	case result.OK:
		log.Event("retrospective ✓ " + result.Reason)
	case outcome.SpendingCapAbort, outcome.ExitCode == sandbox.ExitOOMKill, outcome.TurnZeroNoOp:
		// A turn-0 no-op joins the cap-abort and OOM as a not-the-agent's-fault retry
		// class (↻): its `!`+backtick trigger is content/parse nondeterministic, so a
		// re-run may well succeed — unlike a genuine "never ran" skip (BEH-709).
		log.Event("retrospective ↻ " + result.Reason)
	default:
		log.Event("retrospective ✗ " + result.Reason)
	}

	// Route whatever the session dropped by audience (ADR-0011): project findings
	// file to the tracker (one issue per finding; `[]`/absent files nothing). Harness
	// findings write to the local artifact dir by default, or — when the Consumer opts
	// in with feedback.upstream = github — to the public harness repo (BEH-640), with
	// cross-project key dedup and project-tagged recurrences. Safe to call even on
	// failure — an absent dropbox routes nothing. Tracker dedup runs exact-match first,
	// then a best-effort semantic pass; a match is recorded as a recurrence on the
	// existing issue instead of re-filed (BEH-573).
	h.RouteFindings(findingsDir, t.TeamID, t.Identifier, unsettled)

	if !result.OK {
		// Keep the worktree as a recoverable breadcrumb (DESIGN.md failure matrix).
		// Surface a spending-cap abort so the loop reads retry-after-reset; a
		// retrospective-only failure never blocks shipping (the PR already exists), so
		// the breaker keys off the run's Disposition (review's ship), not this OK.
		return capFailure(outcome)
	}
	return Result{OK: true}
}

// Unreachable reports whether err is a request that never got an answer: a DNS
// lookup, a dial or a timeout failed under it (#486). An error the remote
// answered with (a 404, a rejected token) is not one. The pipeline reads it on a
// review's hard error too, to end the slice before a retrospective that would
// make the same tracker read (#495).
func Unreachable(err error) bool {
	var dns *net.DNSError
	var op *net.OpError
	var nerr net.Error
	return errors.As(err, &dns) || errors.As(err, &op) || (errors.As(err, &nerr) && nerr.Timeout())
}
