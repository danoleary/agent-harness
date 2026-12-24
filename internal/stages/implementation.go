package stages

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/config"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/lease"
	"github.com/danoleary/agent-harness/internal/nowork"
	"github.com/danoleary/agent-harness/internal/overlap"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ticket"
	"github.com/danoleary/agent-harness/internal/verify"
)

// tddCap selects the active-time cap for a tdd session by ticket shape: a
// multi-file extract-and-rewire refactor gets the larger TddLargeRefactorTimeout
// (it is inherently sequential and overran the ordinary 30m cap mid-surgery —
// BEH-441, BEH-688 Symptom 2); every other ticket gets the ordinary TddTimeout.
func tddCap(cfg config.Config, t ticket.Ticket) time.Duration {
	if t.IsLargeRefactor() {
		return cfg.TddLargeRefactorTimeout
	}
	return cfg.TddTimeout
}

// implementationSession prefixes this stage's transcript + findings dir under
// the ticket's log dir (DESIGN.md "Logging": logs/BEH-NNN/<session>-<run-id>.jsonl).
const implementationSession = "implementation"

// postCreateStep labels the throwaway container that runs the Consumer's
// post_create hook after the host creates the worktree.
const postCreateStep = "postcreate"

// claimForImplementation holds the ticket for the implementation stage. On the
// hand-passed path nothing claimed it yet, so this is the claim, run after the
// Docker preflight (BEH-316). A ticket selection claimed (ADR-0003) is already held
// and costs no mutation — until a failed attempt releases it, when the pipeline's
// retry claims it again rather than work a ticket sitting in Todo (#25).
func claimForImplementation(l *lease.Lease, log *runlog.Logger) error {
	if l.Held() {
		log.Event(l.Key() + " already claimed — skipping redundant claim")
		return nil
	}
	if err := l.Hold(); err != nil {
		return err
	}
	log.Event(fmt.Sprintf("claimed %s → In Progress", l.Key()))
	return nil
}

// releaseClaim returns a held ticket to Todo after an attempt that left nothing to
// salvage, narrating why. A ticket the lease does not hold (the hand-passed path
// before its claim) is left alone. Best-effort: a tracker hiccup is warned, never
// fatal, since the failure that prompted it stays the verdict.
func releaseClaim(l *lease.Lease, why string, log *runlog.Logger) {
	if !l.Held() {
		return
	}
	if err := l.Release(); err != nil {
		log.Event("⚠ " + why + " and releasing " + l.Key() + " back to Todo failed (" + err.Error() + ") — move it out of In Progress manually")
		return
	}
	log.Event("↩ released " + l.Key() + " back to Todo — " + why)
}

// maxLanded bounds the commits the landed-commit advisory names, newest first, so
// a ticket naming a busy file does not flood the log or the prompt.
const maxLanded = 5

// landedOnNamedFiles is the commits that landed on origin/main after t was filed
// and changed a file t names, each with only those files (#335). A ticket whose
// tracker gave no filed time, or that names no file, has none.
func landedOnNamedFiles(h hostio.Host, t ticket.Ticket) []prompt.Landed {
	var out []prompt.Landed
	for _, c := range h.LandedSince(t.Created) {
		if files := overlap.Named(t, c.Files); len(files) > 0 {
			out = append(out, prompt.Landed{SHA: c.SHA, Subject: c.Subject, Files: files})
			if len(out) == maxLanded {
				break
			}
		}
	}
	return out
}

// landedAdvisory is the run-log line for the commits landedOnNamedFiles found.
func landedAdvisory(key string, landed []prompt.Landed) string {
	commits := make([]string, len(landed))
	for i, l := range landed {
		commits[i] = fmt.Sprintf("%s %s (%s)", l.SHA, l.Subject, strings.Join(l.Files, ", "))
	}
	return fmt.Sprintf(
		"⚠ %s names files that changed on main since it was filed: %s — one may already be its fix under another number; dispatching anyway, and the session is told to check them first. Close the ticket if one is its fix.",
		key, strings.Join(commits, "; "),
	)
}

// missingADRs is the number of each ADR t cites that origin/main has no file for,
// warned in the run log (#502). It reads the origin/main the stage last fetched.
func missingADRs(h hostio.Host, log *runlog.Logger, t ticket.Ticket) []string {
	missing := h.MissingADRs(t.ADRRefs())
	if len(missing) > 0 {
		refs := make([]string, len(missing))
		for i, n := range missing {
			refs[i] = "ADR-" + n
		}
		log.Event(fmt.Sprintf(
			"⚠ %s cites %s, which is not on origin/main — dispatching anyway, and the session builds to the ticket's acceptance criteria",
			t.Identifier, strings.Join(refs, ", "),
		))
	}
	return missing
}

// retryableEnvCrash reports whether a failed implementation attempt crashed
// environmentally — the in-session launch retries (125/137, oomMaxAttempts)
// exhausted, or an idle-timeout kill struck mid-session — as opposed to running
// to completion and producing no handoff commit. Only the former is worth
// re-attempting: it is the host momentarily wedging, not a code/config fault, so
// the same run usually succeeds once it recovers. It keys on the session outcome,
// NOT the worktree-exists ground truth: the harness now pre-creates the worktree host-side
// (BEH-636), so a crashed session still leaves the worktree present and the old
// worktree-existence proxy is permanently false (BEH-707). outcome.Retryable()
// already excludes a watchdog cap-kill (which ran a full session and has its own
// checkpoint handling) and a clean exit-0 no-op (which must not retry, preserving
// the pre-BEH-636 behaviour). A spending-cap abort is excluded too — it has its
// own retry-after-reset handling. The pipeline reads the resulting
// Result.Retryable to decide whether to re-attempt the whole stage (BEH-543).
func retryableEnvCrash(outcome session.Outcome, capAborted bool) bool {
	return outcome.Retryable() && !capAborted
}

// foundNothing reports whether the session ran to completion and left nothing to
// hand off: it exited 0 of its own accord after real turns, and the worktree is
// clean with no commit ahead of origin/main. That is the session concluding there
// is no work, often because the fix is already on main under another PR (#330).
// A crash, a refusal, a cap or a $0 run says nothing about the work, and a second
// run may well get further.
func foundNothing(o session.Outcome, wt gitpkg.Worktree) bool {
	if o.ExitCode != 0 || o.SpendingCapAbort || o.UsagePolicyRefusal || o.CapKilled || o.NoRealTurns || o.TurnZeroNoOp {
		return false
	}
	return wt.Exists() && wt.Clean() && wt.CommitsAhead() == 0
}

// recordNoWork keeps the record selection reads to pass over a ticket whose last
// run found nothing (#330, ADR-0053): the origin/main SHA the run worked against
// and the ticket as its selection read it, and resolvedBy, the commit the session
// found already resolving the ticket and why, if any (#453, #480). Any other end clears it, so
// a record only ever describes the latest run. A hand-passed run was not
// selected, so there is no reading of the ticket to record. Best-effort: a failed
// write costs at most one more run, as before the record existed.
func recordNoWork(cfg config.Config, log *runlog.Logger, args Args, wt gitpkg.Worktree, o session.Outcome, ok bool, resolvedBy, why string) {
	if ok || args.Selected == "" || !foundNothing(o, wt) {
		nowork.For(cfg).Clear(args.Identifier)
		return
	}
	writeNoWork(cfg, log, args, wt, resolvedBy, why)
}

// writeNoWork writes the record of a selected run that found nothing to hand off
// against the origin/main wt reads, resolved on main by resolvedBy for the
// reason why when it is set, and narrates what selection will now wait for.
func writeNoWork(cfg config.Config, log *runlog.Logger, args Args, wt gitpkg.Worktree, resolvedBy, why string) {
	base, ok := storeNoWork(cfg, log, args, wt, resolvedBy, why)
	if !ok {
		return
	}
	if resolvedBy != "" {
		log.Event("tdd · " + args.Identifier + " is already resolved on main by " + shortCommit(resolvedBy) + " — it is not dispatched again while main has that commit, until the ticket changes or a human closes it (#453)")
		return
	}
	log.Event("tdd · the session ran to completion with no work against origin/main " + base[:min(12, len(base))] + " — " + args.Identifier + " is not dispatched again until main moves or the ticket changes (#330)")
}

// storeNoWork writes the no-work record writeNoWork narrates, and returns the
// origin/main SHA it was written against; ok is false, narrated, when it could
// not be written.
func storeNoWork(cfg config.Config, log *runlog.Logger, args Args, wt gitpkg.Worktree, resolvedBy, why string) (base string, ok bool) {
	records := nowork.For(cfg)
	base, err := wt.RefSHA(gitpkg.BaseRef)
	if err != nil {
		log.Event("⚠ could not read origin/main to record that the run found no work (" + err.Error() + ") — the next poll may dispatch " + args.Identifier + " again")
		records.Clear(args.Identifier)
		return "", false
	}
	if err := records.WriteResolved(args.Identifier, base, args.Selected, resolvedBy, why); err != nil {
		log.Event("⚠ could not record that the run found no work (" + err.Error() + ") — the next poll may dispatch " + args.Identifier + " again")
		return "", false
	}
	return base, true
}

// childrenResolved is the done children's keys an umbrella's ChildrenResolved
// skip names, e.g. "#491, #492" (#498).
func childrenResolved(t ticket.Ticket) string {
	keys := make([]string, 0, len(t.SubIssues))
	for _, s := range t.SubIssues {
		keys = append(keys, s.Identifier)
	}
	return strings.Join(keys, ", ")
}

// priorResolved is the verdict of key's last run when it found the ticket
// already resolved on main, narrated, or nil (#480). The run is dispatched anyway
// (a human removed the blocked label, edited the ticket, or passed it by hand), so
// the session is told the verdict to confirm or refute rather than re-derive it.
func priorResolved(cfg config.Config, log *runlog.Logger, key string) *prompt.PriorResolved {
	rec, ok := nowork.For(cfg).Read(key)
	if !ok || rec.ResolvedBy == "" {
		return nil
	}
	log.Event("tdd · " + key + "'s last run found it already resolved on main by " + shortCommit(rec.ResolvedBy) + " — the session is told so, to confirm or refute it first (#480)")
	return &prompt.PriorResolved{SHA: rec.ResolvedBy, Why: rec.Why}
}

// provisionWorktree creates the feature worktree + canonical branch host-side and
// runs the Consumer's post_create toolchain hook in it (ADR-0008/BEH-636), retiring
// the coupling where the sandboxed agent ran new-worktree.sh and the host depended
// on its output. A worktree-creation failure is fatal (there is nothing to run the
// session against); a post_create failure is warn-only, mirroring review's install
// degradation (BEH-490): the session can still install toolchain deps itself. The
// one exception is a post_create the shell could not run at all, which returns
// errPostCreateUnrunnable (#46).
//
// Only the git creation is conditional on the worktree's absence; post_create runs
// on EVERY provisioning pass, including for a worktree that already exists. That
// existing-worktree path is not the already-provisioned state it looks like: a
// successful handoff strips the Consumer's build artifacts so the (possibly
// non-Linux) reviewer installs for their own platform (BEH-412), and an OOM-killed
// install (BEH-523) never wrote them at all — yet the tree keeps any readiness
// sentinel a prior run left, which by design means "the run finished", not "the
// install succeeded" (BEH-549). Skipping post_create there handed the session a tree
// that advertised readiness it did not have, and it only surfaced on the first failed
// test (BEH-796). Re-running is cheap and safe because a Consumer's post_create is
// required to be idempotent.
//
// provisioned reports whether the tree holds its toolchain: no post_create is
// declared, or it exited 0. Gates run over a tree whose install failed say nothing
// about the base, so the base check (#125) needs to know.
func provisionWorktree(h hostio.Host, cfg config.Config, log *runlog.Logger) (provisioned bool, err error) {
	wt := h.Worktree()
	worktreePath := wt.Path()
	if !wt.Exists() {
		if err := wt.Create(); err != nil {
			return false, fmt.Errorf("creating worktree %s: %w", worktreePath, err)
		}
		log.Event("created worktree " + worktreePath + " on " + wt.Branch() + " (host-side)")
	} else {
		reused := "reusing existing worktree " + worktreePath
		if cfg.PostCreate != "" {
			reused += " — re-running post_create so a resumed tree opens with its toolchain deps present"
		}
		log.Event(reused)
		// A reused branch with nothing ahead has nothing to preserve: move it onto
		// current origin/main before post_create and the base gate, so neither speaks
		// for a base main has left behind (#334). Best-effort — a failure leaves the
		// tree where it was, which is what reuse did before. FastForward fetches
		// origin/main first, as Create does, which is what lets the envelope tell
		// the session not to fetch it (#364).
		if from, to, err := wt.FastForward(); err != nil {
			log.Event("⚠ could not fast-forward the reused worktree onto origin/main (" + err.Error() + ") — the session starts from its old base")
		} else if from != "" {
			log.Event(fmt.Sprintf("fast-forwarded %s from %s to %s — it had no commits ahead, so it now starts from current origin/main (#334)", wt.Branch(), from[:12], to[:12]))
		}
	}
	// The run occupies the worktree from here until it ends, the retrospective
	// included (ADR-0076, #481). A second attempt provisions again, and re-takes
	// the lock.
	occupy(wt, log)
	if cfg.PostCreate != "" {
		return runPostCreate(h, cfg, log)
	}
	return true, nil
}

// errPostCreateUnrunnable is provisionWorktree's verdict when the shell could not
// find or execute post_create's command (exit 127/126). It is an environment
// failure the session cannot fix, so the stage stops before launching one (#46).
var errPostCreateUnrunnable = errors.New("post_create could not run in the worktree-command container")

// runPostCreate runs the Consumer's post_create command in the provisioned
// worktree via a secret-free container. It retries an OOM-kill (exit 137) — the
// same transient host-memory-pressure class the review prep-install rides out
// (BEH-524) — and degrades to a warning on a persistent non-zero exit rather than
// failing the run, so a flaky toolchain install doesn't strand an otherwise-workable
// ticket.
//
// Except when the shell could not run the command at all (exit 127/126): that is
// not a flaky install but a command missing from the worktree-command container's
// PATH. The session runs in a different container whose PATH is fine, so nothing it
// installs reaches the gate container, and every session launched over it is spent
// on a pipeline that can never push (#46). It returns errPostCreateUnrunnable.
//
// ok reports whether post_create exited 0.
func runPostCreate(h hostio.Host, cfg config.Config, log *runlog.Logger) (ok bool, err error) {
	log.Event("provisioning worktree — running post_create toolchain setup")
	run := postCreateRun(cfg, h.Worktree().Path())
	run.Retry = hostio.Retry{
		MaxAttempts: oomMaxAttempts,
		Backoff:     session.ConstantBackoff(oomRetryBackoff),
		Notify: func(attempt int, waited time.Duration) {
			log.Event(fmt.Sprintf(
				"tdd ↻ post_create OOM-killed (exit 137) — retry %d/%d after %s (BEH-524)",
				attempt-1, oomMaxAttempts-1, waited,
			))
		},
	}
	res := h.Shell(run)
	if missing, ok := verify.CommandUnrunnable(res.Outcome); ok {
		log.Event("tdd ✗ " + unrunnableReport("post_create", missing, res.Outcome) + "; no session launched")
		return false, errPostCreateUnrunnable
	}
	if res.ExitCode != 0 {
		log.Event(fmt.Sprintf(
			"⚠ post_create exited %d — the worktree may lack toolchain deps; the session must install them before the gates run",
			res.ExitCode,
		))
	}
	return res.ExitCode == 0, nil
}

// unrunnableReport narrates a worktree command the shell could not run (#46): what
// it could not execute, and the likely cause — the command is not on PATH in the
// worktree-command container, whose environment differs from the session
// container's — followed by the command's stderr tail, so the operator does not
// have to open the step log to see it was PATH.
func unrunnableReport(step, missing string, out session.Outcome) string {
	what := "its command"
	if missing != "" {
		what = "`" + missing + "`"
	}
	msg := fmt.Sprintf(
		"%s could not execute %s (exit %d) — the command is not on PATH in the worktree-command container, whose environment differs from the session container's (environment, not code); fix the image",
		step, what, out.ExitCode,
	)
	if out.StderrTail != "" {
		msg += "\n" + out.StderrTail
	}
	return msg
}

// Implementation runs the first stage: fetch + claim one ticket, run only the
// /tdd session in a Docker sandbox, verify the worktree + handoff commit by
// ground truth, and file any dropped findings. No push, no PR (review owns
// those). Every host-side effect goes through h, so the whole body is reachable
// from a test with hostio.NewFake over a temp repo.
func Implementation(h hostio.Host, cfg config.Config, log *runlog.Logger, args Args) Result {
	wt := h.Worktree()
	f := newFrame(h, log, implementationSession, args.Identifier)
	f.start(args.DryRun)

	client, t, err := f.fetch()
	if err != nil {
		return Result{Err: err}
	}
	claim := args.Lease
	if claim == nil {
		claim = lease.Unheld(client, args.Identifier)
	}

	// Advisory only: warn (don't skip) when the ticket cites code symbols that no
	// longer exist under the Consumer's declared source roots — the BEH-544 signal
	// that the work likely already merged, often under a *sibling* ticket the
	// own-key TicketAlreadyOnMain scan can't catch. Unlike that high-confidence
	// exact-key skip below, the symbol signal is heuristic (a cited symbol can be
	// absent because the ticket asks to *create* it), so it only surfaces for the
	// human + the in-session agent (steered by premiseCheckSteer) to act on —
	// never drops the dispatch itself.
	if adv := h.ResolvedAdvisory(t.Identifier, t.Description); adv != "" {
		log.Event(adv)
	}
	// Advisory only (#90): the ticket is ready-labelled but its body still has a
	// section of questions for a human. The label is a human's call and the
	// questions may not block the work, so dispatch goes ahead; the envelope's
	// open-questions section tells the session what to do with them.
	if open := t.OpenQuestions(); len(open) > 0 {
		log.Event(fmt.Sprintf(
			"⚠ %s still lists open questions for a human (\"%s\") — dispatching anyway; the session is told to record and flag any it has to decide. Settle them in the ticket or drop the ready label if they block the work.",
			t.Identifier, strings.Join(open, `", "`),
		))
	}

	// Advisory + prompt swap (BEH-554): when the ticket's OWN feature branch already
	// carries un-merged commits referencing it, a prior session resumed this
	// worktree and likely already landed a complete fix — a footgun TicketAlreadyOnMain
	// (work merged TO main) and ResolvedAdvisory (a sibling merge / deleted symbol)
	// both miss, because the fix lives on the SAME branch as un-merged commits and may
	// have ADDED code rather than deleting any. We don't skip (the branch can hold
	// incomplete work) — instead we steer the session to verify-and-handoff over
	// re-implementing by swapping in the ResumedBranch variant.
	resume := prompt.Fresh
	if adv := wt.ResumedBranchAdvisory(t.Identifier); adv != "" {
		log.Event(adv)
		resume = prompt.ResumedBranch
	}
	subject := NewSubject(h, args.Identifier, log.Dir, t)
	subject.Sentry = f.sentry(cfg, t)
	subject.PriorResolved = priorResolved(cfg, log, args.Identifier)
	subject.FiledFollowUps = h.FiledFollowUps(t.TeamID, t.Identifier)
	sessionRun := implementationRun(cfg, subject, resume)
	findingsDir := sessionRun.FindingsDir
	// This runs before the claim, so a full disk leaves nothing stranded (BEH-540).
	if res, ok := f.dropbox(findingsDir); !ok {
		return res
	}
	if err := clearMarkers(findingsDir); err != nil {
		return Result{Err: err}
	}

	// A multi-file extract-and-rewire refactor gets a larger active-time cap: it is
	// inherently sequential (extract N modules, then rewire N call sites) and
	// overran the ordinary cap mid-surgery, leaving an uncompilable checkpoint
	// (BEH-441, BEH-688 Symptom 2).
	sessionCap := sessionRun.Cap

	if args.DryRun {
		log.Event("dry-run — not claiming the ticket, not launching the container")
		fmt.Print(ImplementationPlan(cfg, subject, resume).Render(h))
		return Result{OK: true}
	}

	// Skip a ticket whose work already merged on main: re-dispatching it spends a
	// whole worktree + install only to discover an empty diff and raise no PR, and
	// (worse) flips a done ticket back to In Progress (BEH-528). This runs before
	// the image build, the claim, and the launch so none of those costs are paid.
	// --force overrides for the rare false positive — a key that only coincidentally
	// appears in an unrelated downstream commit. (Deliberately after the dry-run
	// branch above: --dry-run stays a pure prompt/command inspector.) The skip is
	// its own Disposition, not a bare OK: a bare OK ran review and retrospective
	// over a worktree that was never made, and the loop released the ticket to be
	// selected again until the breaker tripped (#331).
	if !args.Force {
		if merged, ok := h.TicketAlreadyOnMain(args.Identifier); ok {
			log.Event(fmt.Sprintf(
				"skipped %s — already merged on main (%s %q references it); re-run with --force to dispatch anyway",
				args.Identifier, shortCommit(merged.SHA), merged.Subject,
			))
			// Selection passes over the ticket while main still has the commit, so
			// each main move does not dispatch it into this skip again (#453).
			if args.Selected != "" {
				writeNoWork(cfg, log, args, h.Worktree(), merged.SHA, merged.Subject)
			}
			return Result{OK: true, Disposition: AlreadyOnMain, ResolvedBy: merged.SHA, ResolvedWhy: merged.Subject}
		}
		// An umbrella whose every sub-issue the tracker reports done has had all its
		// work merged under the children's own numbers. A session would spend a
		// provision, a base gate and a sandbox to confirm that and stop (#498), so
		// none of them runs. The tracker's state is a human's record of the
		// children, not a guess from main, so --force is the only override.
		if t.ChildrenDone() {
			children := childrenResolved(t)
			log.Event(fmt.Sprintf(
				"skipped %s — an umbrella whose every sub-issue is done in the tracker (%s); recommending close, re-run with --force to dispatch anyway (#498)",
				args.Identifier, children,
			))
			// Selection passes over the ticket until main moves or the ticket
			// changes, so each poll does not dispatch it into this skip again.
			if args.Selected != "" {
				if _, ok := storeNoWork(cfg, log, args, h.Worktree(), "", ""); ok {
					log.Event("tdd · " + args.Identifier + " is not dispatched again until main moves or the ticket changes (#498)")
				}
			}
			return Result{OK: true, Disposition: ChildrenResolved, ResolvedWhy: children}
		}
	}

	// Advisory + prompt section (#335): a fix can land under another number without
	// naming the ticket (#318 fixed #317), which the own-key scan above cannot see.
	// A commit that landed since the ticket was filed and changed a file it names is
	// not proof of a fix, so the run still dispatches, but the operator is warned and
	// the session is told which commits to check before it writes any code. This
	// reads the origin/main TicketAlreadyOnMain just fetched.
	if landed := landedOnNamedFiles(h, t); len(landed) > 0 {
		log.Event(landedAdvisory(t.Identifier, landed))
		subject.Landed = landed
		sessionRun = implementationRun(cfg, subject, resume)
	}
	// Advisory + prompt section (#502): a ticket that cites an ADR origin/main does
	// not have yet still dispatches, since its acceptance criteria may carry it, but
	// the operator is warned and the session told to build to them and name the gap.
	if subject.MissingADRs = missingADRs(h, log, t); len(subject.MissingADRs) > 0 {
		sessionRun = implementationRun(cfg, subject, resume)
	}

	// Fail fast if Docker can't run the container, so we never claim a ticket we
	// cannot actually work (the launch failure would otherwise leave it In
	// Progress with no worktree — BEH-316's exit-125 footgun). On the --next path
	// the ticket was already claimed during selection (ADR-0003), so a preflight
	// failure means we dequeued a ticket we can't work: release it back to Todo
	// rather than strand it In Progress (a no-op on the hand-passed path).
	if err := h.Preflight(); err != nil {
		releaseClaim(claim, "Docker preflight failed before any work (ADR-0003)", log)
		// PreflightAbort marks this as environmental (full disk / daemon down), not a
		// ticket failure, so the loop reclaims disk + backs off and the breaker stays
		// blind to it — otherwise the same top-of-queue ticket racks up identical
		// preflight failures and trips the breaker in seconds (the observed pattern).
		return Result{Err: err, Disposition: PreflightAborted}
	}

	// Claim the ticket — unless selection already did on the --next path. On the
	// hand-passed path this runs after preflight exactly as before (BEH-316).
	if err := claimForImplementation(claim, log); err != nil {
		return Result{Err: err}
	}

	// A resumed branch that still stands on the verified handoff the last session
	// left holds finished work: start the run at review instead of spending a whole
	// session re-running the gates over it (#367, ADR-0062). Review re-provisions
	// the worktree itself, so neither post_create nor the base gate runs here.
	// A branch the review cleared, whose push or PR only the network stopped, needs
	// no session at all: review lands it (#490, ADR-0083).
	if g, ok := pendingShip(wt, log.Dir); ok {
		log.Event(fmt.Sprintf(
			"tdd ⏭ skipping the implementation session — the review cleared %s at %s and only its push or PR failed, on the network; review lands it, ship pending (#490)",
			wt.Branch(), shortCommit(g.Head),
		))
		return Result{OK: true}
	}
	if head, ok := standingHandoff(wt, log.Dir); ok {
		log.Event(fmt.Sprintf(
			"tdd ⏭ skipping the implementation session — %s stands on the verified handoff %s the last session left, with no commit since but harness checkpoints; starting at review (#367)",
			wt.Branch(), shortCommit(head),
		))
		return Result{OK: true}
	}

	// Create the worktree + branch host-side and run the Consumer's post_create
	// toolchain hook before launching the session (ADR-0008/BEH-636). A failure means
	// there is no worktree to run against, so release the claim (best-effort) and
	// surface it as a retryable env failure — the same class as a launch crash that
	// left no worktree (BEH-543).
	//
	// A post_create the shell could not run is NOT retryable: re-attempting in the
	// same environment fails the same way, so the stage stops before any session
	// launches (#46). The claim goes back — nothing was worked.
	provisioned, err := provisionWorktree(h, cfg, log)
	if errors.Is(err, errPostCreateUnrunnable) {
		releaseClaim(claim, "post_create could not run in the worktree-command container (#46)", log)
		return Result{OK: false}
	} else if err != nil {
		log.Event("tdd ✗ host-side worktree provisioning failed: " + err.Error())
		releaseClaim(claim, "host-side worktree provisioning failed", log)
		return Result{OK: false, Retryable: true}
	}

	// Gate the untouched base before the session (#125). A base that already fails
	// a Gate would have the session repair it in this branch, as every sibling cut
	// from the same base would, and the second of those PRs to land conflicts with
	// base. Hold the ticket instead: discard the worktree no session has touched, so
	// the next attempt is cut from wherever main has moved to, and give the claim
	// back. The loop backs off and re-polls (BaseRed is breaker-neutral). A tree
	// whose post_create failed lacks its toolchain, so its Gates would judge the
	// install, not the base: it dispatches unchecked, as before.
	var greenBase string
	if !provisioned {
		log.Event("tdd · post_create did not succeed, so the base's gates would judge the install, not the base — not gating the base (#125)")
	} else if base := checkBase(h, cfg, log, t, args.Force, findingsDir); base.Red {
		Vacate(wt, log)
		if err := wt.Discard(); err != nil {
			log.Event("⚠ could not discard the untouched worktree on the red base (" + err.Error() + ") — the next attempt may reuse it at this base")
		}
		releaseClaim(claim, "the base fails its gates, so no session launched (#125)", log)
		return base.Held
	} else {
		greenBase = base.Green
		if base.GreenAt != "" {
			// A base-repair ticket on a base already green: its envelope says so, so
			// the session does not re-diagnose a red that is gone (#278).
			subject.GreenBase = base.GreenAt
			sessionRun = implementationRun(cfg, subject, resume)
		}
	}

	// The tdd session runs at most twice. A terminal usage-policy refusal is a
	// known intermittent false-positive that disproportionately strikes long
	// agentic sessions (BEH-389); because the diff survives on disk (ADR-0002
	// real-path mount), a refusal that left no handoff commit is retried once on
	// the same ticket rather than discarded. Any other outcome — success, a real
	// failure, a non-refusal error — is final on the first attempt.
	const maxTddAttempts = 2

	if sessionCap != cfg.TddTimeout {
		log.Event(fmt.Sprintf(
			"large extract-and-rewire refactor detected — granting a %d min active cap (vs the ordinary %d min) (BEH-688)",
			int(sessionCap.Minutes()), int(cfg.TddTimeout.Minutes()),
		))
	}
	var (
		result     verify.Result
		capAborted bool
		outcome    session.Outcome
	)
	// Whatever the session does is the latest session's word on the handoff.
	clearHandoff(log.Dir)
	for attempt := 1; attempt <= maxTddAttempts; attempt++ {
		launch := sessionRun
		if attempt > 1 {
			// The retry resumes the existing worktree (it already holds the surviving
			// diff) rather than recreating it (BEH-389).
			launch = implementationRun(cfg, subject, prompt.AfterRefusal)
			launch.Label = fmt.Sprintf("%s-retry%d", implementationSession, attempt)
			log.Event(fmt.Sprintf(
				"tdd ↻ usage-policy refusal on attempt %d — retrying once on the same ticket (BEH-389); the worktree diff survives on disk",
				attempt-1,
			))
		}

		// Retry a transient launch failure (overlay2/read-only-fs exit 125, or a 137
		// OOM-kill) before it becomes the verdict (BEH-542). Such a crash at the
		// worktree-creation step — the session's very first heavy host I/O — otherwise
		// discards the whole ticket with no commit and strands it In Progress (BEH-543).
		// Each launch retry re-runs the SAME prompt: a creation-time 125 left no
		// worktree, so recreating is the correct recovery.
		launch.Retry = hostio.Retry{
			MaxAttempts: oomMaxAttempts,
			Backoff:     session.ConstantBackoff(oomRetryBackoff),
			Suffix:      "launch",
			Notify: func(launch int, waited time.Duration) {
				log.Event(fmt.Sprintf(
					"tdd ↻ transient launch failure — retry %d/%d after %s (BEH-542)",
					launch-1, oomMaxAttempts-1, waited,
				))
			},
		}
		outcome = f.launch(launch, "").Outcome
		if res, ok := f.interrupted(outcome); ok {
			return res
		}

		// Ground truth, never self-report — verify reads the worktree and branch for
		// itself off the ticket's worktree.
		result = verify.Tdd(wt)
		capAborted = outcome.SpendingCapAbort

		// Retry only the usage-policy refusal, and only while it left no handoff
		// commit but DID leave a worktree to resume — a refusal that struck before
		// the worktree existed has no surviving diff to recover, and the resume
		// prompt (which asserts the worktree already exists and forbids recreating
		// it) would otherwise burn a whole session on a false premise. Everything
		// else is the final verdict.
		if result.OK || !outcome.UsagePolicyRefusal || !wt.Exists() {
			break
		}
	}

	// Rescue verified work trapped on a disjoint branch (BEH-609). The gate fails a
	// branch with no common ancestor with origin/main even when its committed diff is
	// genuine, and re-launching can never escape it — no in-sandbox work changes the
	// branch's root commit, so the same doomed pipeline would repeat forever. When the
	// ONLY thing wrong is the disjoint root, re-graft the branch's content diff onto a
	// fresh base off origin/main and re-verify; a clean regraft turns the trapped work
	// into a healthy, handoff-able branch. A regraft failure falls through to the
	// existing failed-verdict handling, which keeps the worktree for manual recovery.
	if !result.OK && !capAborted && result.DisjointWorkTrapped {
		if rErr := wt.RegraftOntoBase(gitpkg.BaseRef); rErr != nil {
			log.Event("⚠ disjoint branch detected but the regraft failed (" + rErr.Error() + ") — keeping the worktree for manual recovery (BEH-609)")
		} else {
			log.Event("↻ verified work was trapped on a disjoint branch — re-grafted its content diff onto a fresh base off origin/main (BEH-609)")
			result = verify.Tdd(wt)
		}
	}

	// A session that found the ticket already fixed on origin/main stops without
	// committing, as the skill sanctions, and names the fixing commit in its
	// resolved marker (#329). Only a clean tree with nothing ahead can be that
	// stop; the marker is the session's word, and the commit must be on
	// origin/main for it to hold. A marker that does not hold stays a failure.
	var resolved Result
	if !result.OK && !capAborted && !outcome.NoRealTurns && wt.Exists() && wt.Clean() && wt.CommitsAhead() == 0 {
		if r, ok, mErr := resolvedOnMain(wt, findingsDir); ok && mErr == nil {
			resolved = r
		} else if ok {
			result.Reason += "; the session's " + ResolvedMarker + " does not hold: " + mErr.Error()
		}
	}

	// Before the checkpoint below can commit anything, note whether the session
	// found nothing to hand off, so selection does not dispatch the ticket into the
	// same nothing while main and the ticket stand still (#330), nor, when it found
	// the ticket resolved on main, while main still has the fix (#453).
	recordNoWork(cfg, log, args, wt, outcome, result.OK, resolved.ResolvedBy, resolved.ResolvedWhy)

	// A session that cannot go on until a human decides says why in its blocked
	// marker, and names any further ticket the work needs, such as a split's second
	// half, in the same file (#368, ADR-0070). The follow-ups are filed whatever the
	// verdict. A reason blocks the run whatever the branch holds: the session's old
	// way to record a block was an empty handoff commit, which review would ship.
	// A block is no no-work verdict: a human removing the blocked label is what
	// lets the ticket be worked again, and it restores the labels the record's
	// fingerprint was read with, so a kept record would still pass the ticket over.
	var blocked Result
	if rep, ok, mErr := readBlocked(findingsDir); mErr != nil {
		log.Event("⚠ the session's " + BlockedMarker + " does not hold: " + mErr.Error() + " — reading the run as if it wrote none")
	} else if ok {
		fileFollowUps(h, log, t, findingsDir, rep)
		if r, isBlocked := rep.blockedResult(); isBlocked && resolved.Disposition != ResolvedOnMain {
			blocked = r
			nowork.For(cfg).Clear(args.Identifier)
		}
	}

	if resolved.Disposition == ResolvedOnMain {
		log.Event(fmt.Sprintf("tdd ≡ already resolved on main by %s — recommend close: %s", shortCommit(resolved.ResolvedBy), resolved.ResolvedWhy))
	} else if blocked.Disposition == SessionBlocked {
		log.Event("tdd ⊘ blocked on a human — the session stopped: " + blocked.BlockedWhy)
	} else if result.OK {
		log.Event("tdd ✓ " + result.Reason)
		// The worktree now goes to a (possibly non-Linux) reviewer. Strip the
		// Consumer-declared build artifacts the sandbox produced, so their
		// platform-specific contents don't crash the reviewer's gates — the review
		// stage re-provisions the worktree via post_create instead (BEH-412/641).
		// Warn-only: the handoff commit already landed and the stripped paths are
		// all regenerable, so a strip failure must not fail the run.
		if err := wt.StripPaths(cfg.HandoffStripPaths); err != nil {
			log.Event("⚠ could not strip " + strings.Join(cfg.HandoffStripPaths, ", ") + " from the worktree (" + err.Error() + ") — the reviewer should re-run the project's post_create")
		}
		// The handoff check reads commits, so a session cut off between a green slice
		// and its commit passes it with that slice still uncommitted (#431). Review
		// and the host gate judge only what is committed: save the slice as a
		// recovery checkpoint at the tip, which review is told to take on as
		// unhanded-off work. A handoff that left work behind is not a verified one.
		unhanded := wt.Exists() && !wt.Clean()
		if unhanded && checkpointUncommitted(cfg, args.Identifier, h, wt, log) {
			cp, _ := wt.TipCheckpoint()
			log.Event(fmt.Sprintf(
				"⚠ the implementation session %s with work uncommitted in the worktree (%s) that its handoff commits leave out — committed it as a recovery checkpoint on %s, and the review is told to take it on as unhanded-off work (#431)",
				sessionEnd(outcome), strings.Join(cp.Paths, ", "), wt.Branch(),
			))
		}
		if outcome.ExitCode == 0 && !unhanded {
			recordVerifiedHandoff(wt, log)
		}
	} else {
		// A spending-cap abort (BEH-494) killed the session before it did any work,
		// so the failure isn't the agent's — surface it as a distinct
		// retry-after-reset class (↻) rather than the generic verdict (✗). The
		// recovery-checkpoint pass below is still a safe no-op (a capped session
		// leaves a clean worktree).
		if capAborted {
			log.Event("tdd ↻ session aborted before running — spending cap reached, retry after reset (BEH-494)")
		} else if outcome.NoRealTurns {
			// A terminal $0 result means the model was never invoked — the session did
			// zero real work (a deterministic prompt-expansion no-op, see prompt.defang).
			// Re-launching the identical prompt fails identically, so this is NOT the
			// environmental-crash retry class: fail fast with a distinct diagnostic and
			// leave the ticket In Progress for a human rather than spinning a second
			// sandbox launch (BEH-691). retryableEnvCrash() already returns false here.
			log.Event("tdd ✗ session ran zero real turns ($0 cost) — a deterministic no-work crash (likely a prompt-expansion no-op); not re-attempting, needs a human (BEH-691)")
		} else {
			log.Event("tdd ✗ " + result.Reason)
		}
		// Don't let a recoverable diff vanish silently: if the session left
		// uncommitted work in the worktree (cap hit mid-verify — BEH-479; refusal
		// footgun — BEH-389), capture it as a harness recovery checkpoint commit so
		// the finished diff is a `git log` away on the feature branch instead of a
		// bare worktree needing manual rescue. This does NOT flip the verdict: the
		// work is unverified and the run still fails (exit 1); the checkpoint only
		// makes recovery cheap. The commit subject loudly marks it a checkpoint so a
		// reviewer never mistakes it for a verified handoff.
		if wt.Exists() && !wt.Clean() {
			if checkpointUncommitted(cfg, args.Identifier, h, wt, log) {
				log.Event("✓ harness recovery checkpoint committed on " + wt.Branch() + " — the session's uncommitted diff is preserved (unverified: finish or re-run, then amend, before opening a PR)")
			}
		} else if retryableEnvCrash(outcome, capAborted) {
			// The session crashed environmentally and left the pre-provisioned worktree
			// clean — the transient launch failures retried above (125/137) were
			// exhausted, or an idle-timeout kill struck mid-session before any work
			// landed. There is no partial diff to salvage (the checkpoint branch above
			// handles the uncommitted case), so leaving the ticket In Progress just
			// strands it (BEH-543/BEH-707). Release the claim back to Todo so a later
			// run re-grabs it instead. Best-effort: a tracker hiccup here must not crash
			// the stage — warn and leave it claimed. (The spending-cap abort is excluded:
			// it's its own retry-after-reset class above.)
			releaseClaim(claim, "environmental crash left the worktree clean, no work salvageable (BEH-543/BEH-707)", log)
		}
	}

	// The session's dropbox is not filed: the retrospective owns findings (#336).
	// Its envelope alone carries the settled finding classes and the audience and
	// sanitize rules (ADR-0011), so a finding this session wrote against its steer
	// would skip both. The red-base finding checkBase writes files itself.

	// Surface an environmental no-worktree crash to the pipeline so it can
	// re-attempt the whole stage once rather than discarding the slice (BEH-543).
	// A successful run is never retryable. Surface a spending-cap abort too so the
	// loop classifies a capped implementation as retry-after-reset (breaker-neutral)
	// rather than a ship failure.
	if resolved.Disposition == ResolvedOnMain {
		resolved.GreenBase = greenBase
		return resolved
	}
	if blocked.Disposition == SessionBlocked {
		blocked.GreenBase = greenBase
		return blocked
	}
	res := Result{OK: result.OK, Retryable: !result.OK && retryableEnvCrash(outcome, capAborted), GreenBase: greenBase}
	if capAborted {
		res.Disposition = CapAborted
		res.CapResetAt = outcome.SpendingCapResetTime
	}
	return res
}

// checkpointUncommitted commits what the implementation session left uncommitted
// in wt as a harness recovery checkpoint, and reports whether it did. A worktree
// another live run holds carries that run's edits, not this session's: they are
// left uncommitted (#366). A failed commit is narrated.
func checkpointUncommitted(cfg config.Config, key string, h hostio.Host, wt gitpkg.Worktree, log *runlog.Logger) bool {
	if checkpointHeldElsewhere(cfg, key, h.RunID(), wt.Path(), log) {
		return false
	}
	// "tdd", not implementationSession: the checkpoint subject is reviewer-facing,
	// so it uses this stage's human name (matching its "tdd ✓/✗" logs) rather than
	// the machine identifier used for container/transcript names.
	if err := wt.Checkpoint(key, "tdd"); err != nil {
		log.Event("⚠ uncommitted work remains in the worktree at " + wt.Path() + " and the recovery checkpoint commit failed (" + err.Error() + ") — recover it manually before re-running")
		return false
	}
	return true
}

// sessionEnd says how a session ended, for narration.
func sessionEnd(o session.Outcome) string {
	switch {
	case o.CapKilled:
		return fmt.Sprintf("was killed at its wall-clock cap (exit %d)", o.ExitCode)
	case o.ExitCode != 0:
		return fmt.Sprintf("ended with exit %d", o.ExitCode)
	}
	return "exited 0"
}

// shortCommit abbreviates a commit SHA for narration.
func shortCommit(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
