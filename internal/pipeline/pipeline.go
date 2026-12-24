// Package pipeline orchestrates the single-ticket chain — implementation →
// review → retrospective — over one hand-passed ticket, then exits. It has no
// ticket selection, stop control, or circuit breaker; those belong to the loop
// that will later wrap it (DESIGN.md "The pipeline"). The three stages are
// injected as pre-bound thunks so the sequencing is unit-testable without Docker
// or Linear.
package pipeline

import (
	"fmt"
	"time"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/loopstream"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/stages"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// Narrator is the slice of *runlog.Logger the orchestration needs: one-line
// console narration mirrored to run.jsonl, plus Structured for events that also
// feed the global loop.jsonl the viewer tails (ADR-0005). An interface keeps Run
// testable.
type Narrator interface {
	Event(string)
	Structured(loopstream.Record)
}

// Stage is a pre-bound stage invocation — the caller captures cfg/log/runID/args
// so Run only has to decide ordering and read each Result's OK verdict.
type Stage func() stages.Result

// Deps are the orchestration's injectable dependencies: the once-at-the-top
// origin/main fast-forward, the three stages, and the narrator. Retrospective may
// be nil: a loop that leaves out the retro step runs none.
type Deps struct {
	// Ticket is the slice's ticket identifier, named in an operator hint.
	Ticket         string
	FetchMain      func() error
	Implementation Stage
	Review         Stage
	Retrospective  Stage
	// Vacate lifts the run's occupancy lock on the ticket's worktree (ADR-0076,
	// #481). Run calls it on every return, so a worktree the run keeps is left
	// unlocked. Nil lifts nothing.
	Vacate func()
	Log    Narrator
}

// ForTicket binds the three Stages to one ticket's slice: one Host, bound to that
// ticket's worktree, which stamps the run id into every container name and
// transcript and resolves the tracker client once, shared by every Stage over the
// same cfg, log and args (--verbose and the lease forward through args). It is the one composition root cmd/pipeline and
// the ticket loop share (#29); the pipeline decides ordering, the Stages do the work.
func ForTicket(cfg config.Config, log *runlog.Logger, runID string, args stages.Args) Deps {
	return forHost(hostio.New(cfg, log, runID, args.Verbose, ticket.Slug(args.Identifier)), cfg, log, args)
}

// forHost binds the Stages to one ticket's slice over host.
func forHost(host hostio.Host, cfg config.Config, log *runlog.Logger, args stages.Args) Deps {
	impl, retro := withGreenBase(
		func() stages.Result { return stages.Implementation(host, cfg, log, args) },
		func(greenBase string) stages.Result {
			a := args
			a.GreenBase = greenBase
			return stages.Retrospective(host, cfg, log, a)
		},
	)
	return Deps{
		Ticket:         args.Identifier,
		FetchMain:      host.FetchMain,
		Implementation: impl,
		Review:         func() stages.Result { return stages.Review(host, cfg, log, args) },
		Retrospective:  retro,
		Vacate:         func() { stages.Vacate(host.Worktree(), log) },
		Log:            log,
	}
}

// withGreenBase binds a slice's retrospective to the base its implementation
// stage last found green (stages.Result.GreenBase), so the retrospective of a
// run that saw the base gates pass unsettles the base-gates-red class (#311). A
// re-attempted implementation replaces what the first attempt found.
func withGreenBase(impl Stage, retro func(greenBase string) stages.Result) (Stage, Stage) {
	var greenBase string
	return func() stages.Result {
			res := impl()
			greenBase = res.GreenBase
			return res
		}, func() stages.Result {
			return retro(greenBase)
		}
}

// Run executes the pipeline. The order and skip rules (DESIGN.md):
//
//   - fetch + fast-forward origin/main once, at the top (warn-only on failure —
//     the stages still run; a stale main only risks a noisier merge-base check);
//   - run implementation; if it fails, skip review (nothing to review);
//   - run review only if implementation succeeded;
//   - run retrospective ALWAYS, even after a prior-stage failure — a failed slice
//     is exactly the run worth mining for findings (the one deliberate divergence
//     from the loop's "if not OK -> skip rest");
//   - except after an interruption: a Stage whose session a stop signal killed
//     ends the slice there, retrospective included (#99, ADR-0030);
//   - and except when implementation held the ticket on a red base: no session
//     ran, so the slice ends there too (#125);
//   - or skipped it because a commit on main already names it: no session ran
//     there either (#331);
//   - or hit the spending cap: a retrospective launched into the same cap dies
//     the same way (#407, ADR-0067);
//   - and except when review failed hard on a tracker it never reached: the
//     retrospective would make the same read with no review transcript to mine
//     (#495, ADR-0079).
//
// It returns the slice's folded [stages.Result] (not a bare exit code) so the
// autonomous loop can read the run's Disposition — did the ticket ship, was it
// cap-aborted — without parsing logs or inferring it from an exit code. OK is the
// whole slice's verdict, so Result.ExitCode is the process exit code the standalone
// wrapper exits with.
func Run(d Deps) stages.Result {
	// The stages occupy the ticket's worktree while their sessions run; whichever
	// way the run ends, it leaves the worktree it keeps unlocked (#481).
	vacate := func() {
		if d.Vacate != nil {
			d.Vacate()
		}
	}
	defer vacate()
	// Fast-forward main once for the whole run: the three stages run seconds apart,
	// so main won't meaningfully move mid-pipeline (DESIGN.md). A fetch failure is
	// not fatal — keep going and let the stages' own checks surface any staleness.
	if err := d.FetchMain(); err != nil {
		d.Log.Event("pipeline … warning: could not fast-forward origin/main: " + err.Error())
	}

	impl := d.Implementation()
	narrateErr(d.Log, "implementation", impl)
	if impl.Disposition == stages.Interrupted {
		return interrupted(d.Log, "implementation", impl)
	}
	// A ticket held on a red base launched no session (#125): there is nothing to
	// review and no transcript for a retrospective to mine.
	if impl.Disposition == stages.BaseRed {
		d.Log.Event("pipeline ⏸ the base fails its gates — ticket held, no session ran; skipping the rest of the slice, retrospective included (#125)")
		return impl
	}
	// A ticket whose work a commit on main already names launched no session
	// (#331): review would fail over a worktree that was never made, and a
	// retrospective would mine nothing and file findings again on every pass.
	if impl.Disposition == stages.AlreadyOnMain {
		d.Log.Event("pipeline — implementation skipped the ticket as already merged on main in " + impl.ResolvedBy + "; no session ran, so skipping the rest of the slice, retrospective included (#331)")
		return impl
	}
	// Nor did an umbrella whose every sub-issue is done (#498).
	if impl.Disposition == stages.ChildrenResolved {
		d.Log.Event("pipeline — implementation skipped the umbrella as resolved by its sub-issues (" + impl.ResolvedWhy + "); no session ran, so skipping the rest of the slice, retrospective included (#498)")
		return impl
	}
	// A spending cap that aborted implementation is still in force seconds later: a
	// retrospective launched into it dies the same way and mines nothing (#407,
	// ADR-0067). The loop backs off until the reset, and the capped transcript stays
	// under the ticket's logs for the next run's retrospective.
	if impl.Disposition == stages.CapAborted {
		d.Log.Event("pipeline ↻ implementation hit the spending cap — skipping the rest of the slice, retrospective included (#407)")
		return impl
	}

	// Re-attempt the implementation stage once when the first attempt crashed
	// environmentally with nothing to salvage (no worktree, no commit — Retryable)
	// rather than running to completion and producing no diff. Such a crash lands
	// at the worktree-creation step's heavy host I/O and is often transient, so a
	// fresh attempt may get further; without this the whole slice is discarded with
	// no commit and no re-queue (BEH-543). A genuine empty-diff/verification failure
	// is not Retryable and is never re-attempted. Bounded to one extra attempt so a
	// persistently sick host (e.g. full disk) can't spin the slice.
	if !impl.OK && impl.Retryable {
		d.Log.Event("pipeline ↻ implementation crashed environmentally with no commit — re-attempting the stage once (BEH-543)")
		// The second attempt provisions again, and finds no lock but a killed run's.
		vacate()
		impl = d.Implementation()
		narrateErr(d.Log, "implementation", impl)
		if impl.Disposition == stages.Interrupted {
			return interrupted(d.Log, "implementation", impl)
		}
	}

	reviewRan := false
	var review stages.Result
	if impl.OK {
		review = d.Review()
		reviewRan = true
		narrateErr(d.Log, "review", review)
		if review.Err != nil {
			// The handoff is finished but unpushed, so the retrospective keeps its
			// worktree: review alone can pick it up again (#444).
			d.Log.Event("pipeline ⏸ review failed hard, so the handoff commit is left unreviewed on its branch — re-run review alone with `agent-harness review " + d.Ticket + "` (#444)")
		}
		if review.Disposition == stages.Interrupted {
			return interrupted(d.Log, "review", review)
		}
		// A review whose hard error never reached the tracker (a dial, DNS or
		// timeout failure that outlasted the transport's retries) ends the slice:
		// the retrospective's first step is the same tracker read, and there is no
		// review transcript yet for it to mine (#495). The next run's review and
		// retrospective find the transcripts under the ticket's logs.
		if review.Err != nil && stages.Unreachable(review.Err) {
			d.Log.Event("pipeline ⏸ review never reached the tracker — skipping the retrospective, which needs the same tracker read; the next run's retrospective mines this run's transcripts (#495)")
			return stages.Result{Disposition: fold(impl, review)}
		}
	} else if impl.Disposition == stages.ResolvedOnMain {
		// The session found the ticket already fixed on main and stopped without
		// committing (#329): a sanctioned stop with nothing to review, not a failure.
		d.Log.Event("pipeline — implementation found the ticket already resolved on main by " + impl.ResolvedBy + "; skipping review (nothing to review). Retrospective still runs.")
	} else if impl.Disposition == stages.SessionBlocked {
		// The session stopped for a human to decide (#368): whatever its branch
		// holds is not a handoff, so review must not ship it.
		d.Log.Event("pipeline — implementation stopped blocked on a human; skipping review (nothing handed off). Retrospective still runs.")
	} else {
		d.Log.Event("pipeline — implementation failed; skipping review (nothing to review). Retrospective still runs.")
	}

	// Retrospective runs unconditionally: its value is highest on a failed slice.
	// A loop without the retro step (config.StepRetro) leaves it nil.
	retro := stages.Result{OK: true}
	if d.Retrospective != nil {
		retro = d.Retrospective()
		narrateErr(d.Log, "retrospective", retro)
	}

	// An interrupted retrospective ran last, after implementation and review had
	// already reached their verdicts, so it does not overrule them: a slice whose
	// implementation failed is still a NoPR the loop releases and the breaker counts,
	// not an interruption that strands the claim (#99).
	folded := fold(impl, review, retro)
	if retro.Disposition == stages.Interrupted {
		d.Log.Event(fmt.Sprintf("pipeline ⏸ retrospective interrupted by signal %d (%s) — the earlier stages' verdict stands (#99)", int(retro.Signal), retro.Signal))
		folded = fold(impl, review)
	}

	// One folded Result for the whole slice: OK iff every stage that *ran* did its
	// job, and one Disposition for the loop to act on.
	// A ResolvedOnMain or SessionBlocked implementation did its job, though it
	// handed nothing off.
	implDone := impl.OK || impl.Disposition == stages.ResolvedOnMain || impl.Disposition == stages.SessionBlocked
	return stages.Result{
		OK:               implDone && (!reviewRan || review.OK) && retro.OK,
		Disposition:      folded,
		CapResetAt:       firstResetTime(impl, review, retro),
		ResolvedBy:       impl.ResolvedBy,
		ResolvedWhy:      impl.ResolvedWhy,
		BlockedWhy:       impl.BlockedWhy,
		BlockedQuestions: impl.BlockedQuestions,
	}
}

// interrupted ends the slice after a Stage whose session a stop signal killed
// (#99). It is not a failed Stage: there is no handoff to review, and a
// retrospective would mine a stub transcript inside a process that is likely
// going down with the session. The slice's Result carries the Stage's
// Interrupted disposition, so the loop leaves the claim for a later run and the
// breaker does not count it.
func interrupted(log Narrator, stage string, res stages.Result) stages.Result {
	log.Event(fmt.Sprintf("pipeline ⏸ %s interrupted by signal %d (%s) — not a failure; skipping the rest of the slice, retrospective included, and leaving the claim for the next run (#99)", stage, int(res.Signal), res.Signal))
	return res
}

// fold reduces the three stage dispositions to the run's one, in strict
// precedence order. Only review can ship or recommend-close and only
// implementation can preflight-abort, find the ticket resolved on main or stop
// blocked on a human, so at
// most one stage carries any given
// value; the order is what decides between *different* stages disagreeing — a
// retrospective that cap-aborts after a review that already shipped (or already
// concluded the branch is a no-op) does not undo the review's verdict, while a cap
// abort anywhere else is the run's story. PreflightAborted sits last of the
// signals because a preflight abort skips review entirely, so it only ever
// competes with a retrospective abort, which the loop has always let win. An
// Interrupted stage never reaches the fold: Run returns at an interrupted
// implementation or review, and drops an interrupted retrospective from it.
func fold(stagesInOrder ...stages.Result) stages.Disposition {
	for _, want := range []stages.Disposition{
		stages.Shipped, stages.RecommendClose, stages.CapAborted, stages.PreflightAborted, stages.ResolvedOnMain, stages.SessionBlocked,
	} {
		for _, s := range stagesInOrder {
			if s.Disposition == want {
				return want
			}
		}
	}
	return stages.NoPR
}

// firstResetTime returns the reset instant of the first stage (in run order) that
// carried one, so the loop's backoff can wait until the cap actually clears (BEH-708).
// Zero when no stage parsed a reset time — the loop then falls back to its fixed backoff.
func firstResetTime(stagesInOrder ...stages.Result) time.Time {
	for _, s := range stagesInOrder {
		if !s.CapResetAt.IsZero() {
			return s.CapResetAt
		}
	}
	return time.Time{}
}

// narrateErr surfaces a stage's hard setup/IO error (Linear fetch, Docker
// preflight, MoveToInProgress, …) to the runlog. The standalone cmd wrappers
// print such an Err to stderr before exiting; the pipeline only sequences on OK,
// so without this a hard failure would fold into "not OK" with no root cause in
// run.jsonl — the opposite of "per-stage verdicts logged loudly".
func narrateErr(log Narrator, stage string, res stages.Result) {
	if res.Err != nil {
		log.Event(fmt.Sprintf("pipeline — %s hard error: %v", stage, res.Err))
	}
}
