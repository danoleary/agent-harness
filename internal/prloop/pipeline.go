package prloop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/basegate"
	"github.com/danoleary/agent-harness/internal/ci"
	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/filing"
	"github.com/danoleary/agent-harness/internal/findings"
	"github.com/danoleary/agent-harness/internal/fix"
	"github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/github"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/lease"
	"github.com/danoleary/agent-harness/internal/loop"
	"github.com/danoleary/agent-harness/internal/loopstream"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/stages"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// who is the name the PR loop's narration speaks in.
const who = "pr-fix"

// LogsRoot is where a PR loop keeps its per-PR log dirs and its own loop.jsonl
// (config.Loop.LogsDir), beside (not inside) the ticket loop's, so the daemons can
// run side by side and the viewer can follow either.
func LogsRoot(cfg config.Config, l config.Loop) string {
	return filepath.Join(cfg.ProjectPath, l.LogsDir())
}

// Pipeline is a PR loop's [loop.Pipeline]: [Fix] over one PR with the loop's
// Steps, on a Host bound to the PR's head branch, with its own per-PR log dir and
// run id.
type Pipeline struct {
	Loop config.Loop
	// Source is the loop's Source, which takes back the attempt it recorded when
	// git refuses the checkout on local state (#247), the sandbox preflight
	// refuses (#232), CI is still pending past the poll budget (#421) or GitHub
	// refused the checks poll (#466), and hands the PR to a human when a run's leftover work could
	// not be saved (#246). Nil leaves the attempt spent and the PR unlabelled.
	Source *Source
	// RunLock is held for the whole fix, checkout to cleanup, the retrospective
	// included, so another loop's merged-worktree prune leaves the worktree while
	// the run is in it (#416). Nil holds none.
	RunLock loop.RunLock
}

var _ loop.Pipeline = Pipeline{}

// Run fixes one held PR. It always gives the lease back when it is done — unlike a
// ticket, a PR is never kept: the label is the lease for this run only, and the
// next poll judges the PR afresh.
func (p Pipeline) Run(item loop.WorkItem, claim *lease.Lease) stages.Result {
	defer func() { _ = claim.Release() }()
	it, ok := item.Context.(Item)
	if !ok {
		fmt.Fprintf(os.Stderr, "prloop: %s carries no PR context\n", item.Key)
		return stages.Result{}
	}
	cfg, err := stages.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return stages.Result{}
	}
	log, err := runlog.New(LogsRoot(cfg, p.Loop), item.Key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return stages.Result{}
	}
	runID := runlog.MakeRunID(time.Now())
	h := hostio.NewOnBranch(cfg, log, runID, false, ticket.Slug(item.Key), item.Branch)
	out := p.RunLock.Under(item.Key, runID, func() stages.Result { return Fix(h, cfg, log, it, p.Loop) })
	// Before the deferred release, so settling the lease sees the PR handed off.
	if p.Source != nil {
		var unsaved *UnsavedError
		switch {
		case out.Disposition == stages.CheckoutBlocked:
			p.Source.Withdraw(it, out.Err)
		case out.Disposition == stages.PreflightAborted:
			p.Source.TakeBack(it, out.Err)
		case out.Disposition == stages.BaseRed:
			p.Source.HoldOnBase(it, out.HeldBase, out.HeldGate)
		case out.Disposition == stages.CIPending:
			p.Source.AwaitCI(it)
		case out.Disposition == stages.CIAuthFailed:
			p.Source.Requeue(it)
		case out.InfraGate != "":
			p.Source.CoolDown(it, out.InfraGate)
		case errors.As(out.Err, &unsaved):
			p.Source.HandOver(it, unsaved)
		}
	}
	return out
}

// Recover finds nothing to recover: a PR run either pushed or left the branch as
// it found it, and the next poll judges the PR afresh.
func (Pipeline) Recover(loop.WorkItem) (stages.Result, bool) { return stages.Result{}, false }

// Fix is the PR-fixer pipeline over one PR, through h, running the loop's Steps
// (ADR-0019):
//
//  1. checkout_pr: check the PR's head branch out at the polled head, or at the
//     recovery checkpoint an earlier attempt left on it (#246), and run
//     post_create;
//  2. fix, gates, push_existing: a conflict on a harness branch is first replayed
//     onto origin/main host-side; one git stops on nothing, a conflict GitHub alone
//     reports, has a clashing ADR renumbered and is gated and pushed with no session
//     (#403). Otherwise a conflict runs the RebaseFix session (rebase on a
//     harness branch, merge on a human's), checked by verify.RebaseResolution and
//     then every gate, and pushes to the existing branch — force-with-lease after a
//     rebase, plain after a merge. A resolution the gates hold back is saved, and
//     the next run at the same head, on the same origin/main, re-gates and pushes
//     it with no session (#252). One red only on a Gate the PR's pre-merge head
//     fails alone too is the PR's own red, and is pushed (#523, ADR-0096). A gate whose skip_when_only matches every path of
//     the diff against origin/main is skipped, here and over a CI fix (#221). A pushed resolution that renumbered one of the
//     branch's ADRs has the PR's title and description rewritten to the new
//     number (#267);
//  3. watch_ci: watch CI to a verdict, and a red check gets a CIFix session over
//     the failing logs whose committed fix must pass every gate before the watch
//     may push it. A fix a gate the environment failed twice held back is saved,
//     the PR is backed off, and the next run at the same head re-gates and pushes
//     it with no watch and no session (#500, ADR-0092). A loop without it stops at
//     the push, and works no red CI (config validation sees to that);
//  4. retro: the retrospective mines the run's transcripts and files findings.
//
// The loop's fix and retro prompt bodies replace the defaults.
//
// Nothing is pushed unless the ground truth and the gates agree, and no PR is
// opened: the PR exists. Uncommitted work a session leaves is saved as a local
// recovery checkpoint when the run ends; if it cannot be, the result carries an
// [UnsavedError]. A push counts as Shipped for the breaker, as a ticket's
// does, even when CI is still red after the fix budget. The worktree is locked
// from the checkout until the retrospective, the last session, has exited, and
// removed once clean after that (ADR-0076).
func Fix(h hostio.Host, cfg config.Config, log *runlog.Logger, it Item, l config.Loop) (out stages.Result) {
	l.ApplyPrompts(&cfg.Prompts)
	key := Key(it.PR.Number)
	slug := ticket.Slug(key)
	fixes := fix.Env{Host: h, Cfg: cfg, Log: log, Who: who, SkipWhenOnly: true}
	target := fix.Target{Slug: slug, Ticket: prTicket(key, it.PR), Branch: it.PR.HeadBranch}
	log.Structured(loopstream.Record{Kind: loopstream.KindStageStart, Ticket: key, Stage: who, Message: fmt.Sprintf("run %s — %s %s on %s at %s (%s)", h.RunID(), it.Kind.describe(), key, it.PR.HeadBranch, short(it.PR.HeadSHA), it.Strategy())})

	if err := h.Preflight(); err != nil {
		return stages.Result{Err: err, Disposition: stages.PreflightAborted}
	}
	if err := h.FetchMain(); err != nil {
		log.Event(who + " … warning: could not fetch origin/main: " + err.Error())
	}
	wt := h.Worktree()
	// This run holds the run lock, so an occupancy lock on the worktree is a
	// killed run's.
	if lifted, err := wt.LiftStaleOccupancy(); err != nil {
		log.Event(fmt.Sprintf("%s … warning: could not read whether a killed run left its occupancy lock on %s: %v", who, wt.Path(), err))
	} else if lifted {
		log.Event(fmt.Sprintf("%s ↺ lifted the occupancy lock a killed run left on %s (#478)", who, wt.Path()))
	}
	resumed, err := wt.CheckoutRemote()
	if err != nil {
		log.Event(fmt.Sprintf("%s ✗ could not check out %s: %v — nothing pushed", who, it.PR.HeadBranch, err))
		// git refused on the host's local state, before any session: not the PR's
		// failure, and no attempt (#247). A fetch that failed after its retries is.
		var local *git.LocalStateError
		if errors.As(err, &local) {
			return stages.Result{Err: err, Disposition: stages.CheckoutBlocked}
		}
		return stages.Result{}
	}
	r := run{h: h, cfg: cfg, log: log, fixes: fixes, target: target, it: it, watchCI: l.Has(config.StepWatchCI)}
	// The run occupies the worktree, locking it against a remover that never
	// reads the run lock while any session is in it, the retrospective included,
	// and vacates it only once the last one has exited, just before the cleanup
	// (#478).
	vacate, err := wt.Occupy()
	if err != nil {
		log.Event(fmt.Sprintf("%s ⚠ could not lock the worktree %s for the run: %v — only the run lock keeps it while the sessions run (#478)", who, wt.Path(), err))
		vacate = func() error { return nil }
	}
	// The branch on origin is the record. What a session left uncommitted is saved
	// as a local recovery checkpoint, which the next attempt at this head starts
	// from (#246). If it cannot be saved, the next checkout would refuse the dirty
	// worktree, so the PR goes to a human now rather than spend its attempts. A
	// merge, rebase or cherry-pick a session left stopped is aborted, not saved
	// (#428).
	defer func() {
		if err := vacate(); err != nil {
			log.Event(fmt.Sprintf("%s ⚠ could not lift the run's lock on the worktree %s: %v — the next run on %s lifts it (#478)", who, wt.Path(), err, key))
		}
		if err := fixes.Checkpoint(key); err != nil {
			log.Event(fmt.Sprintf("%s ✗ could not save the uncommitted work in %s as a recovery checkpoint: %v — handing %s to a human", who, wt.Path(), err, key))
			out.OK, out.Err = false, &UnsavedError{Path: wt.Path(), Err: err}
		}
		// A run whose CI watch read no CI state leaves the worktree for the next
		// run, which works the PR again on the next tick (#466).
		if out.Disposition == stages.CIAuthFailed {
			log.Event(fmt.Sprintf("%s — worktree %s kept: the CI watch read no CI state, and the next poll works %s again (#466)", who, wt.Path(), key))
			return
		}
		fixes.Cleanup()
	}()

	// Work the head that was polled or nothing: a push that landed since is a newer
	// head, which the next poll judges as a new item. A resumed checkpoint sits on
	// origin's tip, which is the head.
	head, err := wt.HeadSHA()
	if resumed.Checkpoint != "" {
		head = resumed.Base
	}
	if err != nil || head != it.PR.HeadSHA {
		log.Event(fmt.Sprintf("%s ⊘ %s moved since the poll (now %s, polled %s) — leaving it to the next poll", who, it.PR.HeadBranch, short(head), short(it.PR.HeadSHA)))
		return stages.Result{}
	}
	if resumed.Checkpoint != "" {
		log.Event(fmt.Sprintf("%s ↺ resuming from the recovery checkpoint %s an earlier attempt left on %s — unverified, and the session is told so (#246)", who, short(resumed.Checkpoint), short(resumed.Base)))
		r.target.Checkpoint = &prompt.Checkpoint{Commit: resumed.Checkpoint, Base: resumed.Base}
	}
	prep := fixes.Provision()
	if !prep.OK {
		return stages.Result{Err: prep.Err}
	}
	r.target.PostCreateFailed = prep.Failed

	out = r.repair()
	if r.sessions && l.Has(config.StepRetro) {
		t := target.Ticket
		t.TeamID = stages.FindingsTeam(h, log, who, key)
		stages.RetrospectiveOver(h, cfg, log, stages.Subject{
			Ticket: t, Slug: slug, WorktreePath: wt.Path(), Branch: wt.Branch(), LogDir: log.Dir,
		}, false)
	}
	return out
}

// UnsavedError is a run that ended with uncommitted work in its worktree at Path
// that the harness could not save as a recovery checkpoint (#246). The next
// checkout would refuse that worktree, so the PR goes to a human at once.
type UnsavedError struct {
	Path string
	Err  error
}

func (e *UnsavedError) Error() string {
	return fmt.Sprintf("worktree %s holds uncommitted work that could not be saved as a recovery checkpoint: %v", e.Path, e.Err)
}

func (e *UnsavedError) Unwrap() error { return e.Err }

// run is one PR fix in flight: what it acts through, and what it has done so far.
type run struct {
	h      hostio.Host
	cfg    config.Config
	log    *runlog.Logger
	fixes  fix.Env
	target fix.Target
	it     Item
	// watchCI is the loop's watch_ci step.
	watchCI bool

	// sessions marks a run that launched an agent session, which leaves the
	// transcripts a retrospective mines.
	sessions bool
	// pushed marks a run that changed the branch on origin.
	pushed bool
	// overlaps is what the replay's session reported the resolved branch
	// duplicates of what origin/main added under it (#255), for the PR (#344).
	overlaps []fix.Overlap
}

// repair fixes what is wrong with the PR and watches CI to a verdict.
func (r *run) repair() stages.Result {
	if r.it.Kind == Conflict {
		if out, ok := r.resolve(); !ok {
			return out
		}
		push := r.h.PushForceWithLease
		if r.it.Strategy() == fix.Merge {
			push = r.h.Push
		}
		if err := push(); err != nil {
			r.log.Event(fmt.Sprintf("%s ✗ push of %s failed: %v", who, r.it.PR.HeadBranch, err))
			return stages.Result{}
		}
		r.pushed = true
		r.h.Worktree().DropResolutions()
		r.log.Event(fmt.Sprintf("%s ✓ pushed the resolved %s (%s)", who, r.it.PR.HeadBranch, r.it.Strategy()))
		r.renumberDescription()
		r.reportOverlaps()
	}
	if !r.watchCI {
		if r.pushed {
			return stages.Result{OK: true, Disposition: stages.Shipped}
		}
		return stages.Result{}
	}
	if !r.pushed && r.target.Checkpoint == nil {
		if out, done := r.resumeFix(); done {
			return out
		}
	}
	return r.watch()
}

// InfraCooldown is how long the PR loop leaves a PR at an unchanged head after
// a run whose CI fix a gate the environment failed twice held back (#500): a run
// straight after meets the same short-of-memory host.
const InfraCooldown = 30 * time.Minute

// resumeFix re-gates the CI fix an earlier run at this head committed and saved
// when a gate the environment failed held it back (#500), with no CI watch and no
// session, and reports whether that ended the run. Green, the fix is pushed and
// the next poll judges CI on it; failed by the environment again, it stays saved
// and the PR is backed off again. One a real red shows wrong is dropped, and the
// branch goes back to the head for the watch to work afresh.
func (r *run) resumeFix() (stages.Result, bool) {
	wt := r.h.Worktree()
	head := r.it.PR.HeadSHA
	tip, found := wt.PendingFix(head)
	if !found {
		return stages.Result{}, false
	}
	r.log.Event(fmt.Sprintf("%s ↺ resuming the auto-fix %s an earlier run committed over %s, whose push a gate the environment failed held back — re-gating it instead of watching CI and launching a CIFix session (#500)", who, short(tip), short(head)))
	if err := wt.ResumeResolution(tip); err != nil {
		r.log.Event(fmt.Sprintf("%s ✗ could not move %s to the saved auto-fix %s: %v — nothing pushed", who, r.it.PR.HeadBranch, short(tip), err))
		return stages.Result{}, true
	}
	gated := r.fixes.GatedCI(r.target)
	err := gated.Regate(head)
	switch {
	case gated.Held != nil:
		return r.holdFix(gated.Held), true
	case err != nil && !errors.Is(err, ci.ErrPushUnwatched):
		r.log.Event(fmt.Sprintf("%s ✗ the saved auto-fix %s is red over its re-gate: %v — dropped; working CI afresh (#500)", who, short(tip), err))
		wt.DropPendingFixes()
		if err := wt.ResumeResolution(head); err != nil {
			r.log.Event(fmt.Sprintf("%s ✗ could not move %s back to %s: %v — nothing pushed", who, r.it.PR.HeadBranch, short(head), err))
			return stages.Result{}, true
		}
		return stages.Result{}, false
	}
	if err := r.h.Push(); err != nil {
		r.log.Event(fmt.Sprintf("%s ✗ push of the saved auto-fix %s failed: %v — it stays saved for the next run at this head", who, short(tip), err))
		return stages.Result{}, true
	}
	r.pushed = true
	wt.DropPendingFixes()
	r.reportInconclusive(gated.Inconclusive)
	r.log.Event(fmt.Sprintf("%s ✓ pushed the saved auto-fix %s — the next poll judges CI on it (#500)", who, short(tip)))
	return stages.Result{OK: true, Disposition: stages.Shipped}, true
}

// holdFix ends a run whose committed CI fix a gate the environment failed twice
// held back (#500). The fix is saved as a local ref keyed on the head it fixes,
// so removing the clean worktree loses nothing and the next run at this head
// re-gates it, and the result names the gate, so the Source backs the PR off for
// [InfraCooldown] before working it again.
func (r *run) holdFix(hold *fix.InfraHold) stages.Result {
	head := r.it.PR.HeadSHA
	switch tip, err := r.h.Worktree().SavePendingFix(head); {
	case err != nil:
		r.log.Event(fmt.Sprintf("%s … warning: could not save the committed auto-fix of %s: %v — the next run fixes CI again", who, short(head), err))
	case tip != "":
		r.log.Event(fmt.Sprintf("%s ⚑ saved the auto-fix %s of %s as a local ref, not pushed — the next run at this head re-gates it instead of watching CI and fixing it again (#500)", who, short(tip), short(head)))
	}
	failed := "is red twice with " + hold.Infra
	if hold.NeverRan {
		failed = "never ran, " + hold.Infra
	}
	r.log.Event(fmt.Sprintf("%s ⏸ gate %q over the auto-fix %s (exit %d): infra, not a test failure — nothing pushed; backing off %s before the loop works %s at %s again (#500)", who, hold.Gate, failed, hold.Exit, InfraCooldown, Key(r.it.PR.Number), short(head)))
	return stages.Result{InfraGate: hold.Gate}
}

// resolve brings the conflicting branch onto origin/main and reports whether it is
// clear to push; when it is not, out is the run's result. A resolution an earlier
// run at this head committed, whose push its red re-gate held back, is re-gated
// and pushed as it stands, with no session, while origin/main is still its base
// (#252). Once origin/main has moved past that base, the host replays the saved
// resolution onto origin/main as it stands and re-gates it, with no session; one
// whose replay git stops on is handed to the session as a prior resolution to
// reuse (#479). Otherwise the host replays a rebase onto origin/main itself, renumbers a
// clashing ADR and re-gates, with no session, when git stops on nothing (#403).
// Failing that a RebaseFix session resolves the conflict, told the paths git left
// unmerged. A resolution the ground truth accepts but the gates hold back is
// saved for the next run: the worktree is removed and the next checkout resets
// the branch to origin's tip.
func (r *run) resolve() (out stages.Result, ok bool) {
	wt := r.h.Worktree()
	head := r.it.PR.HeadSHA
	conflict := fix.Conflict{
		Target:   r.target,
		Strategy: r.it.Strategy(),
		Regate:   func(e fix.Env) fix.GateResult { return e.ResolutionGates("gate") },
		Head:     head,
	}
	// Say what became of a saved resolution, so the run log shows the reuse path
	// ran (#479).
	var replay fix.HostReplay
	switch saved, found := wt.SavedResolution(head); {
	case !found:
		r.log.Event(fmt.Sprintf("%s · no saved conflict resolution of %s — resolving it (#479)", who, short(head)))
	case r.target.Checkpoint != nil:
		r.log.Event(fmt.Sprintf("%s · found the saved conflict resolution %s of %s, not reused: the run resumes the recovery checkpoint an earlier attempt left instead (#479)", who, short(saved.Tip), short(head)))
	case !saved.Stale:
		return r.resume(saved.Tip)
	default:
		main, _ := wt.MainSHA()
		r.log.Event(fmt.Sprintf("%s ↺ found the saved conflict resolution %s of %s, resolved onto origin/main %s, which has since moved to %s — replaying it onto origin/main before any session (#479)", who, short(saved.Tip), short(head), short(saved.Base), short(main)))
		if replay = r.fixes.ReplaySaved(conflict, saved.Tip); !replay.Replayed {
			why := "git failed on it"
			if len(replay.Conflicted) > 0 {
				why = "it stops on " + strings.Join(replay.Conflicted, ", ")
			}
			r.log.Event(fmt.Sprintf("%s · the saved conflict resolution %s does not replay onto origin/main %s (%s) — set aside; the conflict-resolution session is handed it as a prior resolution to reuse (#479)", who, short(saved.Tip), short(main), why))
			conflict.Prior = &prompt.PriorResolution{Commit: saved.Tip, Base: saved.Base}
		}
	}
	// GitHub's mergeability is what selected the PR, and it ignores merge=union, so
	// a branch whose only clash with main is an ADR number reads as conflicting.
	// A recovery checkpoint is the session's to replay: the host's would reset it.
	if !replay.Replayed && r.target.Checkpoint == nil {
		replay = r.fixes.ReplayOnBase(conflict)
		conflict.Conflicted = replay.Conflicted
	}
	res := replay.Result
	if !replay.Replayed {
		r.sessions = true
		res = r.fixes.ResolveConflict(conflict)
	}
	switch {
	case res.OK:
		r.overlaps = res.Overlaps
		return stages.Result{}, true
	case res.SpendingCapAbort:
		return stages.Result{Disposition: stages.CapAborted}, false
	case res.Resolved:
		if tip, err := wt.SaveResolution(head); err != nil {
			r.log.Event(fmt.Sprintf("%s … warning: could not save the committed resolution of %s: %v — the next run resolves it again", who, short(head), err))
		} else {
			r.log.Event(fmt.Sprintf("%s ⚑ saved the committed resolution %s of %s as a local ref, not pushed — the next run at this head re-gates it instead of resolving again (#252)", who, short(tip), short(head)))
		}
		if res.BaseRed != nil {
			return r.holdOnBase(*res.BaseRed), false
		}
	}
	return stages.Result{}, false
}

// resume re-gates the resolution, tip, an earlier run at this head committed onto
// origin/main as it stands, whose push its red re-gate held back (#252), and
// reports whether it is clear to push.
func (r *run) resume(tip string) (out stages.Result, ok bool) {
	wt := r.h.Worktree()
	head := r.it.PR.HeadSHA
	r.log.Event(fmt.Sprintf("%s ↺ resuming the conflict resolution %s an earlier run committed over %s on %s — re-gating it instead of launching a conflict-resolution session (#252)", who, short(tip), short(head), git.BaseRef))
	if err := wt.ResumeResolution(tip); err != nil {
		r.log.Event(fmt.Sprintf("%s ✗ could not move %s to the saved resolution %s: %v — nothing pushed", who, r.it.PR.HeadBranch, short(tip), err))
		return stages.Result{}, false
	}
	// The worktree was provisioned at the PR's head, not at the resolution (#514).
	if reason := r.fixes.Reinstall(head, nil); reason != "" {
		return stages.Result{}, false
	}
	// The resolution stands on origin/main, so it runs the gates origin/main
	// declares now (#509).
	onBase := r.fixes.OnBase()
	if gate := onBase.ResolutionGates("gate"); !gate.Green() || !wt.Clean() {
		if gate.NeverRan() && wt.Clean() {
			r.log.Event(fmt.Sprintf("%s ⏸ gate %q over the saved resolution never ran (exit %d): %s — infra, not a test failure; nothing pushed, and the resolution stays saved for the next run at this head (#507)", who, gate.FailedGate, gate.Outcome.ExitCode, gate.Infra))
			return stages.Result{}, false
		}
		if gate.Infra != "" && wt.Clean() {
			r.log.Event(fmt.Sprintf("%s ⏸ gate %q over the saved resolution is red twice with %s (exit %d): infra, not a test failure — nothing pushed; the resolution stays saved for the next run at this head (#472)", who, gate.FailedGate, gate.Infra, gate.Outcome.ExitCode))
			return stages.Result{}, false
		}
		// A PR red at its own head before the merge fails every re-gate of its
		// saved resolution the same way: compare the head, or no run ever pushes it
		// (#523).
		if wt.Clean() {
			if red := onBase.RedHead(gate, head); red != nil {
				r.log.Event(fmt.Sprintf("%s ⚑ PR head red before merge, resolution not at fault: gate %q over the saved resolution is red (exit %d), and the PR's pre-merge head %s fails it too alone — pushing the resolution; the PR's CI judges the red it already had (#523)", who, gate.FailedGate, gate.Outcome.ExitCode, short(head)))
				return stages.Result{}, true
			}
		}
		r.log.Event(fmt.Sprintf("%s ✗ gate re-run over the saved resolution failed (exit %d) — nothing pushed; the resolution stays saved for the next run at this head (#252)", who, gate.Outcome.ExitCode))
		return stages.Result{}, false
	}
	r.log.Event(who + " ✓ gate re-run over the saved resolution is green — clear to push")
	return stages.Result{}, true
}

// renumberDescription rewrites the PR's title and description after a pushed
// resolution renumbered one of the branch's ADRs because main had merged one
// under the same number (ADR-0034). The session cannot edit the PR, so without
// this the description goes on citing a number that now names main's decision
// (#267). The branch is already pushed, so a failure is only narrated.
func (r *run) renumberDescription() {
	moved, err := r.h.Worktree().RenumberedADRs(r.it.PR.HeadSHA)
	if err != nil {
		r.log.Event(fmt.Sprintf("%s … warning: could not tell whether the resolution renumbered an ADR: %v — the PR description is unchanged", who, err))
		return
	}
	if len(moved) == 0 {
		return
	}
	title, body := git.RenumberRefs(r.it.PR.Title, moved), git.RenumberRefs(r.it.PR.Body, moved)
	if title == r.it.PR.Title && body == r.it.PR.Body {
		return
	}
	var names []string
	for _, m := range moved {
		names = append(names, "ADR-"+m.From+" → ADR-"+m.To)
	}
	if err := r.h.EditPR(r.it.PR.Number, title, body); err != nil {
		r.log.Event(fmt.Sprintf("%s ⚠ the resolution renumbered %s, but the PR description could not be updated: %v — it still cites the old number (#267)", who, strings.Join(names, ", "), err))
		return
	}
	r.it.PR.Title, r.it.PR.Body = title, body
	r.log.Event(fmt.Sprintf("%s ✓ updated the PR title and description for the renumbered %s (#267)", who, strings.Join(names, ", ")))
}

// reportOverlaps puts the overlap report the pushed resolution's session wrote
// on the open PR, as its description's `## Overlap with main` section, in place
// of one an earlier replay left (#344). The review stage's own section is out of
// reach here, since the PR is already open (ADR-0050), and the report is a
// design question for whoever merges it, not for run.jsonl alone. The branch is
// already pushed, so a failure is only narrated.
func (r *run) reportOverlaps() {
	body := fix.UpsertOverlapSection(r.it.PR.Body, fix.OverlapSection(fix.OpenPROverlapIntro, r.overlaps))
	if body == r.it.PR.Body {
		return
	}
	if err := r.h.EditPR(r.it.PR.Number, r.it.PR.Title, body); err != nil {
		r.log.Event(fmt.Sprintf("%s ⚠ could not put the conflict resolution's overlap report on the PR: %v — it is in run.jsonl only (#344)", who, err))
		return
	}
	r.it.PR.Body = body
	r.log.Event(fmt.Sprintf("%s ⚑ put the conflict resolution's overlap report on the PR description (#344)", who))
}

// holdOnBase ends a run whose resolution was red only because origin/main is
// (#250): a BaseRed run, held on that base until main moves or its red verdict
// expires (ADR-0039), which spends none of the PR's attempts. The run that
// recorded the red verdict files the base-gates-red finding, as the
// implementation stage does for a ticket (ADR-0036); one that read it leaves the
// filing to whoever recorded it.
func (r *run) holdOnBase(base fix.BaseRed) stages.Result {
	key := Key(r.it.PR.Number)
	r.log.Event(fmt.Sprintf("%s ⏸ holding %s on the red base %s until main moves — not counted as an attempt (#250)", who, key, short(base.SHA)))
	if base.Recorded {
		r.fileBaseRed(base)
	}
	return stages.Result{Disposition: stages.BaseRed, HeldBase: base.SHA, HeldUntil: base.Verdict.RecheckAt(), HeldGate: base.Verdict.Gate}
}

// fileBaseRed files the finding a red base raises (basegate.Finding) into the
// tracker's findings team.
func (r *run) fileBaseRed(base fix.BaseRed) {
	key := Key(r.it.PR.Number)
	body := fmt.Sprintf(
		"The harness resolved %s's conflict with `main` (`%s`), and its re-gate went red. Gated alone, with nothing of the branch on it, `main` at `%s` fails gate `%s` (exit %d) too, so the red is main's.\n\n"+
			"The PR loop holds until `main` moves rather than spend the PR's attempts on a red it cannot fix (#250), and the ticket loop holds every ticket cut from this base (#125).\n\n"+
			"Repair `main` directly, or dispatch this issue by hand (`agent-harness pipeline <this issue>`): an issue carrying this finding key is exempt from the hold.",
		key, r.it.PR.HeadBranch, base.SHA, base.Verdict.Gate, base.Gate.Outcome.ExitCode,
	)
	f := basegate.Finding(base.Verdict.Gate, base.Gate.Outcome.ExitCode, base.Gate.Outcome.StderrTail, body)
	dir := r.log.FindingsDir("basegate")
	err := os.MkdirAll(dir, 0o755)
	if err == nil {
		err = filing.WriteDropbox(dir, []findings.Finding{f})
	}
	if err != nil {
		r.log.Event("⚠ could not write the red-base finding (" + err.Error() + ")")
		return
	}
	r.h.FileFindings(dir, stages.FindingsTeam(r.h, r.log, who, key), key)
}

// watch watches CI to a terminal verdict. A red check gets the gated CI fix: a
// CIFix session over the failing logs, whose committed fix must pass every gate
// before the watch may push it. A branch a human opted in is never reactively
// rebased.
func (r *run) watch() stages.Result {
	gated := r.fixes.GatedCI(r.target)
	r.log.Event("watching CI for " + r.it.PR.HeadBranch + " …")
	res := r.h.WatchCI(hostio.CIWatch{Fix: gated.Fix, KeepHistory: !r.it.Harness})
	r.sessions = r.sessions || gated.Attempts > 0
	r.pushed = r.pushed || gated.Accepted > 0
	r.reportInconclusive(gated.Inconclusive)
	if gated.Held != nil && !r.pushed {
		return r.holdFix(gated.Held)
	}
	switch {
	case res.OK:
		r.log.Event(who + " ✓ " + res.Reason)
		return stages.Result{OK: true, Disposition: stages.Shipped}
	case res.SpendingCapAbort && !r.pushed:
		r.log.Event(who + " ↻ CI auto-fix deferred — spending cap reached, retry after reset")
		return stages.Result{Disposition: stages.CapAborted}
	case res.AuthFailed:
		// GitHub refused the checks poll: no CI state, so neither a pass nor a red
		// CI (#466). A run that pushed nothing is worked again on the next tick.
		r.log.Event(who + " ✗ " + stages.CIAuthFailed.String() + ": " + res.Reason)
		if !r.pushed {
			return stages.Result{Disposition: stages.CIAuthFailed}
		}
	case res.PollFault:
		// The watch never read CI's verdict: a tooling fault, not a red CI (#383).
		r.log.Event(who + " ✗ could not poll CI (not a red CI): " + res.Reason)
	case res.Pending:
		r.log.Event(who + " ⧗ " + ci.PendingNarration(res) + "; the next poll re-checks this commit's CI before it launches any fix session")
		if !r.pushed {
			return stages.Result{Disposition: stages.CIPending}
		}
	default:
		r.log.Event(who + " ✗ CI did not go green: " + res.Reason)
	}
	if r.pushed {
		return stages.Result{Disposition: stages.Shipped}
	}
	return stages.Result{}
}

// reportInconclusive says on the PR which host gates a pushed fix went without
// because they were killed twice, likely for memory (#499): the harness did not
// see them pass, so the PR's own CI is their verdict. Best-effort: a failure is
// narrated, and the run log records each gate in any case.
func (r *run) reportInconclusive(gates []fix.Inconclusive) {
	if len(gates) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString("agent-harness pushed its CI fix without the verdict of these host-side gates. Each was killed twice (likely out of memory), on its run and on its re-run, so it neither passed nor failed the fix:\n\n")
	for _, g := range gates {
		fmt.Fprintf(&b, "- %s\n", g)
	}
	b.WriteString("\nA kill says the host was short of memory, not that the fix is wrong, so the gate is inconclusive, not red. This PR's own CI runs the same checks and is their verdict.\n")
	if err := r.h.CommentPR(r.it.PR.Number, b.String()); err != nil {
		r.log.Event(fmt.Sprintf("%s … warning: could not say on %s which gates were inconclusive: %v", who, Key(r.it.PR.Number), err))
	}
}

// prTicket is the PR as the sessions' prompts see it: the intent is the PR's
// title and description.
func prTicket(key string, pr github.PullRequest) ticket.Ticket {
	return ticket.Ticket{Identifier: key, Title: pr.Title, Description: pr.Body, URL: pr.URL}
}
