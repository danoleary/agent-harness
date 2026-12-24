package stages

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/fix"
	gitpkg "github.com/danoleary/agent-harness/internal/git"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/loopstream"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ship"
	"github.com/danoleary/agent-harness/internal/verify"
)

// reviewSession prefixes this stage's transcript under the ticket's log dir.
const reviewSession = "review"

// prepStep / gateStep label the two throwaway worktree containers this stage
// runs: the pre-session post_create re-provision, and the host-side gate re-run.
// The Runner suffixes them per gate and per retry, so these are the only names
// the stage spells.
const (
	prepStep = "prep"
	gateStep = "gate"
)

// oomMaxAttempts / oomRetryBackoff bound the OOM-kill retry of the throwaway
// install container (BEH-524). A 137 under host memory pressure is transient — the
// same frozen install succeeded in ~4s on a bare retry once memory freed — so a
// couple of attempts with a short *fixed* beat between them (the install's
// footprint recovers in seconds) is enough; a persistent OOM still falls through.
const (
	oomMaxAttempts  = 3
	oomRetryBackoff = 10 * time.Second
)

// reviewVerdictMaxAttempts bounds the total review-session launches when a session
// exits cleanly (code 0) one turn short of its verdict over an already-verified,
// clean, gate-green worktree (BEH-624). The initial session plus one in-stage
// re-launch — the diff is byte-identical and the gate is already green, so the
// re-launch just re-reads the same diff and reaches its verdict; a persistent
// no-verdict still falls through to fail-closed (the worktree is kept either way).
const reviewVerdictMaxAttempts = 2

// gateLogTailLines bounds how much of a red gate's step log the re-launched review
// is handed (#111): enough for a test runner's failure report, not the whole run.
const gateLogTailLines = 80

// gateNarrationTailLines bounds how much of a red gate's step log the run log
// carries (#176): enough to say why the gate is red, the rest is in the step log.
const gateNarrationTailLines = 20

// Review runs the second stage: over the worktree implementation left behind, run
// a *cold* /review-worktree session (fixes committed locally only), then —
// host-side, holding GH_TOKEN — independently re-run the quality gates in a
// throwaway container and, only if they pass, push the branch and open the PR.
// Ground truth is the harness's own gate run, never the agent's self-report.
// Every host-side effect goes through h, so the whole body is reachable from a
// test with hostio.NewFake over a temp repo.
func Review(h hostio.Host, cfg config.Config, log *runlog.Logger, args Args) Result {
	wt := h.Worktree()
	worktreePath := wt.Path()
	f := newFrame(h, log, reviewSession, args.Identifier)
	f.start(args.DryRun)

	// The ticket is the intent to review against (review reconstructs intent from
	// the branch/issue/diff).
	client, t, err := f.fetch()
	if err != nil {
		return Result{Err: err}
	}

	subject := NewSubject(h, args.Identifier, log.Dir, t)
	subject.Base, _ = wt.BaseSHA()
	subject.Sentry = f.sentry(cfg, t)
	subject.MissingADRs = missingADRs(h, log, t)
	// A re-run whose branch gained no commit since the last review is handed that
	// review's verdict and the range it covered, so the session re-emits it after the
	// gate rather than re-derive it and stack a churn commit to show for it (#44).
	headAtStart, _ := wt.HeadSHA()
	prior := readPriorReview(log.Dir, headAtStart)
	if prior != nil {
		log.Event(fmt.Sprintf("review — branch unchanged since the last review at %s (%s); handing the session that verdict (#44)", prior.Head, prior.Disposition))
	}
	// A tip that is a recovery checkpoint is work a session left uncommitted when it
	// was cut off: the session is told so, and which paths it changes, so it reviews
	// that work and writes its handoff rather than clear only the commits below it,
	// or find it by chance (#431).
	if subject.Unhanded = unhandedAtTip(wt); subject.Unhanded != nil {
		cp := subject.Unhanded
		log.Event(fmt.Sprintf("review — the branch tip %s is a recovery checkpoint of work no session handed off (%s); the session is told to review it and write its handoff (#431)", shortCommit(cp.Commit), strings.Join(cp.Paths, ", ")))
	}
	reviewSessionRun := reviewRun(cfg, subject, prior, nil)
	prep := prepRun(cfg, worktreePath)
	prep.Retry = hostio.Retry{
		MaxAttempts: oomMaxAttempts,
		Backoff:     session.ConstantBackoff(oomRetryBackoff),
		Notify: func(attempt int, waited time.Duration) {
			log.Event(fmt.Sprintf(
				"review ↻ worktree prep OOM-killed (exit 137) — retry %d/%d after %s (BEH-524)",
				attempt-1, oomMaxAttempts-1, waited,
			))
		},
	}

	if args.DryRun {
		log.Event("dry-run — not launching the install, review, or gate containers")
		fmt.Print(ReviewPlan(cfg, subject, prior).Render(h))
		return Result{OK: true}
	}

	// Precondition: the implementation slice must have left a worktree. Without it
	// there is nothing to review (run `implementation <ticket>` first).
	if !wt.Exists() {
		log.Event(fmt.Sprintf("review ✗ no worktree at %s — run `implementation %s` first", worktreePath, args.Identifier))
		return Result{OK: false}
	}
	// Every way out of review keeps the worktree: the retrospective reads the
	// branch's change in it and reaps it. One gone by the end of the stage was
	// removed by something outside the run, and is named here, where it happened,
	// rather than met only as a retrospective started in the host checkout (#384).
	defer func() {
		if !wt.Exists() {
			log.Event(fmt.Sprintf("review ⚠ the worktree %s the run keeps is gone at the end of review — something outside the run removed it; the retrospective re-creates it from %s (#384)", worktreePath, wt.Branch()))
		}
	}()

	// Fail fast if Docker can't run the container before we burn the session.
	if err := h.Preflight(); err != nil {
		return Result{Err: err}
	}

	// Heads-up if GH_TOKEN can't read check runs: the post-PR CI-watch needs a
	// classic repo-scoped PAT (fine-grained PATs lack the Checks permission). Not
	// fatal — the PR still ships and the watch degrades gracefully (BEH-476); this
	// just warns at the start instead of only surfacing after the PR is open.
	if ok, detail := h.ChecksReadable(); !ok {
		log.Event("review … warning: " + detail)
		fmt.Fprintln(os.Stderr, detail)
	}

	// --- prep: re-provision the worktree before the cold session (BEH-490) ---
	// The handoff strip (BEH-412) can leave the worktree without its installed
	// dependencies; run the Consumer's post_create up front so the session opens
	// onto a ready worktree instead of paying the install mid-gate. Warn-only: a
	// review skill that finds missing dependencies installs them in-session, so a
	// transient prep failure degrades rather than aborting — unless the shell could
	// not run the command at all (exit 127/126), which aborts before the session (#46).
	//
	// Retry on an OOM-kill (exit 137) before that fallback (BEH-524): under host
	// memory pressure this install gets SIGKILLed, and degrading to warn-and-continue
	// dumped the ~10-min recovery install into the capped review session, starving it
	// of time to actually review. The OOM is transient (it succeeded in ~4s on a bare
	// retry once memory freed), so a short backoff-and-retry recovers it up front.
	//
	// A Consumer with no post_create declared has nothing to re-provision, so the
	// container is skipped entirely rather than run with an empty command (BEH-641).
	if cfg.PostCreate == "" {
		log.Event("review — no post_create declared; skipping worktree prep")
	} else {
		log.Event("prepping worktree (post_create) before the review session")
		res := h.Shell(prep)
		// A branch whose own sandbox image failed to build has no image for its
		// gates: a session would run in the checkout's image over gates that can
		// never start. Stop before it launches (#507).
		if res.ImageFailed {
			log.Event("review ✗ branch sandbox image build failed: " + res.DockerReason + " — no review session launched, nothing pushed; keeping worktree (#507)")
			return Result{OK: false}
		}
		// A prep the shell could not run at all is the environment, not a flaky
		// install: the session's own container has a different PATH, so it cannot fix
		// it, and the host gate would hit the same missing command. Stop before the
		// session launches (#46). The worktree is untouched and kept.
		if missing, ok := verify.CommandUnrunnable(res.Outcome); ok {
			log.Event("review ✗ worktree prep: " + unrunnableReport("post_create", missing, res.Outcome) + "; no review session launched — keeping worktree")
			return Result{OK: false}
		}
		if res.ExitCode != 0 {
			log.Event(fmt.Sprintf(
				"review … warning: worktree prep exited %d after %d attempt(s) — session will provision in-session if needed",
				res.ExitCode, res.Attempts,
			))
		}
	}

	// --- review session (cold /review-worktree; fixes committed locally) ---
	// runReviewSession launches one cold /review-worktree session over the worktree.
	// The BEH-624 in-stage re-launch below gets its own label, so the Runner mints it
	// a distinct --name + transcript and it cannot collide with the first attempt.
	launchReview := func(run hostio.AgentRun, note string) session.Outcome {
		res := f.launch(run, note)
		// A spending-cap abort (BEH-494) killed the review session before it could
		// review anything — name that distinct retry-after-reset class so a log reader
		// isn't misled by the host-side gate result below (which still runs against the
		// committed TDD handoff regardless of whether the review agent did any work).
		if res.SpendingCapAbort {
			log.Event("review ↻ session aborted before running — spending cap reached, retry after reset (BEH-494)")
		}
		return res.Outcome
	}
	runReviewSession := func(attempt int) session.Outcome {
		run := reviewSessionRun
		if attempt > 1 {
			// The session before may have amended the checkpoint into its handoff:
			// name only what is still at the tip (#431).
			subject.Unhanded = unhandedAtTip(wt)
			run = reviewRun(cfg, subject, prior, nil)
			run.Label = fmt.Sprintf("%s-retry%d", reviewSession, attempt)
		}
		return launchReview(run, fmt.Sprintf("attempt %d/%d", attempt, reviewVerdictMaxAttempts))
	}

	// The host gate re-runs the config-declared Gates in throwaway containers and is
	// the ONLY thing that authorises a push (internal/fix). It is keyed by a label
	// prefix so it can run more than once per stage: the pre-push conflict path
	// re-gates the resolved tree (BEH-581), and the red-gate (#111) and BEH-624
	// review re-launches re-gate the possibly-rewritten tree.
	fixes := fix.Env{Host: h, Cfg: cfg, Log: log, Who: reviewSession}
	target := fix.Target{Slug: subject.Slug, Ticket: t}

	// apiBack waits out an API transport error before the stage re-launches a
	// session (#486): the CLI already spent its own retries, so the next session
	// would die the same way until the API host resolves again. It reports whether
	// the API came back; when it did not, the stage launches nothing more.
	apiBack := func(o session.Outcome, next string) bool {
		if !o.APITransportError {
			return true
		}
		log.Event(fmt.Sprintf("review ⏸ session lost the API (transport error, exit %d) — infrastructure, not a review failure; waiting for the API host to resolve before %s (#486)", o.ExitCode, next))
		if err := h.AwaitAPI(); err != nil {
			log.Event(fmt.Sprintf("review ✗ the API host still does not resolve (%v) — not launching %s into a dead network (#486)", err, next))
			return false
		}
		log.Event("review — the API host resolves again; launching " + next + " (#486)")
		return true
	}

	// decision is the push decision rememberVerdict records over HEAD: this
	// review's verdict and host Gate re-run, or the earlier review's a pending ship
	// lands on (#490).
	var decision ship.PushGate
	rememberVerdict := func(pending bool) {
		head, err := wt.HeadSHA()
		if err != nil || !wt.Clean() {
			return
		}
		gate := decision
		gate.Head, gate.ShipPending = head, pending
		if err := recordPushGate(log.Dir, gate); err != nil {
			log.Event("review … warning: could not record the push decision for a re-run: " + err.Error())
		}
	}
	// shipPending records a landing the network stopped as ship pending, so the next
	// run lands the cleared tip with no session or Gate re-run (#490, ADR-0083). A
	// landing the remote answered and refused is recorded as a plain push decision.
	shipPending := func(err error) {
		if !ship.Unreachable(err) {
			rememberVerdict(false)
			return
		}
		rememberVerdict(true)
		if head, herr := wt.HeadSHA(); herr == nil {
			log.Event(fmt.Sprintf("review ⏸ the remote was unreachable — %s recorded as review clear, ship pending; the next run lands it without a session (#490)", shortCommit(head)))
		}
	}

	// comment posts a best-effort tracker breadcrumb so a gate-green, reviewed branch
	// that can't ship autonomously surfaces on the ticket instead of sitting silent in
	// a worktree (BEH-581 conflict path). A failure to comment is logged, never fatal.
	comment := func(body string) {
		if err := client.AddComment(args.Identifier, body); err != nil {
			log.Event("review … warning: could not post tracker breadcrumb: " + err.Error())
		}
	}

	// land takes the cleared branch to an open PR. The session path reaches it over
	// the Gates it just ran; a branch an earlier review cleared and only the network
	// kept from origin reaches it directly (#490).
	land := func() Result {
		// --- land the branch: rebase onto the latest base, then push + PR (only on a green harness gate) ---
		// internal/ship owns the whole landing — the refetch (a sibling PR can merge during
		// the multi-minute gate, BEH-570), the replay, the disjoint-history guard (BEH-597),
		// the post-rebase collapse check (BEH-680), the force-with-lease push and the PR —
		// the same sequence the daemon's committed-fix recovery and the CI watch's reactive
		// rebase use, so the three can never drift on how the harness lands a branch. The
		// worktree is clean here (verified just above), so the replay's reset --hard can't
		// discard uncommitted work (BEH-618).
		//
		// The review contributes one thing: a genuine content conflict no longer dead-ends
		// (BEH-581). Rather than strand ~30 min of reviewed, gate-green work, it launches a
		// bounded sandboxed conflict-resolution session over the worktree (internal/fix,
		// beside the post-PR CI fix) and re-runs the host gate on the resolved tree
		// before ship pushes. The hook returns false when it could not land a clean, re-gated rebase,
		// having already left a tracker breadcrumb so the work surfaces autonomously.
		//
		// The resolution session is the one stage that writes code after review, and it
		// can go past the conflicted hunks: port a test the base just added, renumber a
		// file, reword a commit. So before the push, what it changed beyond the files git
		// flagged gets a scoped review of its own, and the PR says what was written after
		// review (#114). reviewedBase..reviewedHead is the range this review cleared.
		reviewedBase, _ := wt.BaseSHA()
		reviewedHead, _ := wt.HeadSHA()
		landing := ship.Land(h, log, t, func(conflicted []string) ship.Resolution {
			resolved := resolveRebaseConflict(fixes, target, comment, "pre-push rebase", gateStep+"-postrebase", conflicted)
			if !resolved.OK {
				return ship.Resolution{}
			}
			r := reviewResolution(fixes, comment, reviewedBase, reviewedHead, conflicted, func(base string, r *prompt.Resolution) session.Outcome {
				return launchReview(resolutionReviewRun(cfg, subject, base, r), "scoped review of the conflict resolution")
			})
			if section := overlapSection(resolved.Overlaps); r.OK && section != "" {
				r.Note += "\n\n" + section
			}
			return r
		})
		switch landing.Verdict {
		case ship.Disjoint:
			// A disjoint history (no common ancestor with origin/main) is NOT a content
			// conflict: the replay collided on every one of the branch's disjoint commits, so
			// the BEH-581 session is the wrong tool and ship never offers it. The tdd gate
			// fails this upstream (verify.Tdd's DisjointHistory check), so this is the
			// defence-in-depth backstop for a resumed/standalone review. Keep the worktree for
			// manual recovery (`git reset --hard origin/main` + cherry-pick the handoff
			// commits) and surface it.
			log.Event("review ✗ disjoint branch history — no common ancestor with origin/main; not a content conflict, needs manual recovery (BEH-597) — keeping worktree, nothing pushed")
			comment(fmt.Sprintf(
				"Branch `%s` has a disjoint history from `main` (no common ancestor / empty merge-base), so it cannot be rebased or merged as-is. This is not a content conflict — the handoff commits need to be re-applied onto current `main` (e.g. `git reset --hard origin/main` then cherry-pick them). The branch passed cold review and the harness gate; it is waiting in a worktree. (BEH-597)",
				wt.Branch(),
			))
			return Result{OK: false}
		case ship.RebaseFailed:
			// git failed to replay the branch with no content conflict, and ship's retry did
			// not rescue it or could not run (#164). ship logged what git said. A resolution session
			// would find nothing to resolve, so none is launched: keep the worktree for a
			// human and say why.
			log.Event("review ✗ pre-push rebase failed with no content conflict — not launching a conflict-resolution session; keeping worktree, nothing pushed (#164)")
			comment(fmt.Sprintf(
				"The pre-push rebase of `%s` onto `main` failed with no content conflict (git left no paths unmerged), so no conflict-resolution session was launched. What git printed is in this run's `run.jsonl`. The branch passed cold review and the harness gate; it is waiting in a worktree for a manual rebase onto `main`. (#164)",
				wt.Branch(),
			))
			return Result{OK: false}
		case ship.Conflict:
			// resolveRebaseConflict already narrated why and left the breadcrumb.
			return Result{OK: false}
		case ship.Collapsed:
			// The replay collapsed the branch to zero net change — a sibling PR landed the
			// same fix during the gate. Route to the same recommend-close disposition as the
			// pre-rebase BEH-603 check: keep the worktree, push nothing, and let the loop
			// flag the ticket for a human to close as superseded.
			log.Event("review ⊘ rebase collapsed the branch to zero net change against origin/main — keeping worktree, nothing pushed; recommending close (BEH-680)")
			return Result{OK: false, Disposition: RecommendClose}
		case ship.PushFailed:
			log.Event("review ✗ push failed: " + landing.Err.Error() + " — keeping worktree")
			// The replay may have rewritten the cleared commits' SHAs: re-record the push
			// gate over the tip left behind, so the committed-fix recovery still finishes
			// this cleared branch rather than declining it as unreviewed (#230, BEH-713).
			shipPending(landing.Err)
			return Result{OK: false}
		case ship.PRFailed:
			log.Event("review ✗ gh pr create failed: " + landing.Err.Error() + " — branch pushed, open the PR manually")
			shipPending(landing.Err)
			return Result{OK: false}
		}
		log.Structured(loopstream.Record{Kind: loopstream.KindPROpened, Ticket: args.Identifier, Stage: "review", Message: "review ✓ PR opened: " + landing.URL})
		// Landing replayed the reviewed commits onto the latest base, rewriting their
		// SHAs: the verdict covers the landed tip, so re-record it there (#44).
		rememberVerdict(false)

		// The branch is pushed and the PR is open, and that is the stage's job done
		// (ADR-0063): the stage never watches CI, so the retrospective, the worktree reap
		// and the next ticket do not wait 10-15 min on a check run. The PR loop polls open
		// PRs on branch_prefix and runs a CIFix session over a red one, and its conflict
		// fix rebases a PR a prerequisite's merge left conflicting. An open PR is a ship
		// for the loop's circuit breaker (DESIGN.md §Circuit breaker).
		log.Event("review ✓ PR open; CI is left to the PR loop (ADR-0063)")
		return Result{OK: true, Disposition: Shipped}
	}

	// A branch an earlier review cleared, whose push or PR only the network stopped,
	// still stands on the tip that review covered: land it, with no review session
	// and no Gate re-run over a tip the Gates already passed (#490, ADR-0083). The
	// worktree was re-provisioned above, which a conflict resolution's re-gate needs.
	if g, ok := pendingShip(wt, log.Dir); ok {
		log.Event(fmt.Sprintf("review ⏭ skipping the review session and the gate re-run — an earlier review cleared %s at %s and only its push or PR failed, on the network; landing it, ship pending (#490)", wt.Branch(), shortCommit(g.Head)))
		decision = *g
		return land()
	}

	headBeforeReview, _ := wt.HeadSHA()
	reviewOutcome := runReviewSession(1)
	if res, ok := f.interrupted(reviewOutcome); ok {
		return res
	}

	// --- ground truth + push gate (harness, host-side) ---
	// Refresh origin/main so the commit range + PR base are current.
	if err := h.FetchMain(); err != nil {
		log.Event("review … warning: could not fetch origin/main: " + err.Error())
	}

	log.Event(fmt.Sprintf("re-running gates host-side (cap %d min)", int(cfg.ReviewTimeout.Minutes())))
	gateRes := fixes.Gates(gateStep)
	gateExit := gateRes.Outcome.ExitCode

	// verify.Review is the whole push gate: it re-reads the worktree's git state for
	// itself (a clean tree, a non-empty diff against origin/main) and folds in the
	// gate's exit code and what the session's stream reported, so the four boolean
	// expressions that used to fill a parameter struct here live next to the truth
	// table they feed. It also carries the two verdicts that ride along with the
	// push decision — whether the qualitative review completed, and whether the one
	// recoverable incompleteness class is worth another turn.
	result := verify.Review(wt, gateRes.Outcome, reviewOutcome)

	// #111: a host gate red after the review is recoverable once. The session is
	// re-launched with the failing gate's name and the tail of its log, and the gate
	// re-runs over whatever it commits — so a Consumer prompt need not have the
	// session run the heavy suites the host gate repeats on the same commit. That
	// holds whether the red is over the review's own fix or over the implementation's
	// handoff the review made no commit on (#400): neither session runs the
	// `:changed` suites, so a red first seen on the host is expected, and failing
	// the ticket over it threw away a complete implementation and review. The host
	// gate stays the only push authority: the re-launch's own report decides
	// nothing. verify.ReviewGateRetry keeps a dirty tree, a blocked verdict, an
	// OOM, a cap and an unrunnable gate on the fail-closed path they always took.
	//
	// A gate killed on its run and its re-run (#472) is the host short of memory,
	// which no review session can fix: re-launched over one, a session spent its
	// cap measuring memory and checking the base out over its tree, then the gate
	// passed on its next host run anyway (#504). So the gate is re-run host-side
	// once more, after a longer wait, instead, and only a red that is not a
	// double kill goes on to the re-launch. A gate still killed holds the push,
	// as #472 left it (ADR-0090).
	if gateRes.KilledTwice() && verify.ReviewGateRetry(gateRes.Outcome, reviewOutcome, wt.Clean()) {
		log.Event(fmt.Sprintf("review ↻ host gate %q was killed twice (likely OOM) — not re-launching the review over an infra kill; re-running the gate host-side once more for memory to free (#504)", gateRes.FailedGate))
		gateRes = fixes.RegateKilled(gateStep+"-killed", gateRes)
		gateExit = gateRes.Outcome.ExitCode
		result = verify.Review(wt, gateRes.Outcome, reviewOutcome)
	}
	headAfterReview, _ := wt.HeadSHA()
	committed := headBeforeReview != "" && headAfterReview != headBeforeReview
	if !gateRes.KilledTwice() && verify.ReviewGateRetry(gateRes.Outcome, reviewOutcome, wt.Clean()) && apiBack(reviewOutcome, "the red-gate re-launch") {
		over := "the implementation's handoff"
		if committed {
			over = "the review's own commit"
		}
		log.Event(fmt.Sprintf("review ↻ host gate %q is red (exit %d) over %s — re-launching the review once with its log tail (#111)", gateRes.FailedGate, gateExit, over))
		subject.Unhanded = unhandedAtTip(wt)
		run := reviewRun(cfg, subject, nil, &prompt.RedGate{Name: gateRes.FailedGate, Log: gateLogTail(log.Dir, gateRes), OwnCommit: committed})
		run.Label = reviewSession + "-gatefix"
		reviewOutcome = launchReview(run, "red-gate re-launch 1/1")
		gateRes = fixes.Gates(gateStep + "-gatefix")
		gateExit = gateRes.Outcome.ExitCode
		result = verify.Review(wt, gateRes.Outcome, reviewOutcome)
	}

	// BEH-624: the cheapest incompleteness class to recover. A review that exits
	// cleanly (code 0) one turn short of its verdict — over a clean worktree whose
	// committed tip the host gate already proved green — has a byte-identical, fully
	// verified diff; it just needs its last few turns to print the verdict. Re-launch
	// it in-stage (bounded) rather than discard the verified diff for a whole-pipeline
	// re-review, mirroring the OOM / conflict-resolution re-launch pattern. Ground
	// truth stays the harness gate + the emitted verdict, so nothing ships on
	// self-report; Result.Retry gates eligibility (no retry on an OOM, a cap abort, a
	// dirty tree, or a red gate). Re-gate after each re-launch: the review may have
	// committed fixes, so the prior gate would be stale — and re-deciding through the
	// same verify.Review call is what keeps the loop's condition and the push verdict
	// from ever being computed from different state.
	//
	// A session the API transport cut short (#486) is the same verified diff with
	// the verdict missing, so it takes the same re-launch, once the API host
	// resolves again.
	for attempt := 2; attempt <= reviewVerdictMaxAttempts && result.Retry; attempt++ {
		if !apiBack(reviewOutcome, fmt.Sprintf("attempt %d/%d", attempt, reviewVerdictMaxAttempts)) {
			break
		}
		if !reviewOutcome.APITransportError {
			log.Event(fmt.Sprintf(
				"review ↻ session exited cleanly (code 0) one turn short of its verdict over a clean, gate-green worktree — re-launching review %d/%d (BEH-624)",
				attempt-1, reviewVerdictMaxAttempts-1,
			))
		}
		reviewOutcome = runReviewSession(attempt)
		if res, ok := f.interrupted(reviewOutcome); ok {
			return res
		}
		gateRes = fixes.Gates(fmt.Sprintf("%s-retry%d", gateStep, attempt))
		gateExit = gateRes.Outcome.ExitCode
		result = verify.Review(wt, gateRes.Outcome, reviewOutcome)
	}

	// Record the push decision over HEAD — the verdict for a re-run (#44), and the
	// host Gate re-run beside it for the committed-fix recovery, which must not land
	// a tip this review refused (#230). It is recorded with or without a verdict: a
	// review that stopped short of one over green Gates is the BEH-713 state the
	// recovery finishes. Only a clean tree is recorded: uncommitted edits are not
	// part of any HEAD the verdict or the Gates cover.
	decision = ship.PushGate{
		Disposition: reviewOutcome.ReviewDisposition,
		Blocked:     reviewOutcome.ReviewBlocked,
		GateRan:     true,
		GateExit:    gateExit,
		FailedGate:  gateRes.FailedGate,
	}
	rememberVerdict(false)

	// A review the API transport kept from its verdict through every attempt
	// (#486) leaves finished work: a clean tree the host Gates passed. Record it as
	// the verified handoff, as ADR-0062's record, so the next dispatch starts at
	// review rather than a new implementation session. The review may have
	// amended the handoff the implementation recorded, which would otherwise leave
	// the branch standing on no record at all.
	if !result.ReviewComplete && reviewOutcome.APITransportError && gateExit == 0 && wt.Clean() {
		if head, err := wt.HeadSHA(); err == nil && recordHandoff(log.Dir, head) == nil {
			log.Event(fmt.Sprintf("review ⏸ the API stayed unreachable through the review — %s recorded as implementation complete, review pending; the next run starts at review (#486)", shortCommit(head)))
		} else {
			log.Event("review … warning: could not record the handoff as review pending — the next run launches an implementation session again (#486)")
		}
	}

	// Flag the final review completeness so the run log carries the signal rather than
	// a green gate masquerading as a full review pass (BEH-525, from the BEH-499 OOM).
	if !result.ReviewComplete {
		log.Event("review ⚠ " + result.ReviewCompleteReason)
		fmt.Fprintln(os.Stderr, "warning: "+result.ReviewCompleteReason)
	} else {
		log.Event("review ✓ " + result.ReviewCompleteReason)
	}

	// A review that ran but declared a blocked disposition found a Blocker/Important
	// finding it could not autonomously resolve (BEH-580). The autonomous pipeline has
	// no human to answer the skill's approval prompt, so verify.Review fails the push
	// closed rather than shipping the finding to a PR unaddressed (the BEH-439 leak).
	if reviewOutcome.ReviewBlocked {
		log.Event("review ⚠ verdict declared a blocked disposition — an unresolved blocker/important finding needs a human decision; will not push (BEH-580)")
	}
	// Only the verdict's terminal Disposition line decides the block (#308). A
	// blocked line above a clear one — a finding quoting the format, or a report
	// that contradicts itself — is narrated so an operator can tell why it was not
	// taken, and check the transcript if the block was meant.
	if reviewOutcome.ReviewQuotedBlocked && !reviewOutcome.ReviewBlocked {
		log.Event("review ⚠ review verdict contradicts itself: terminal disposition is clear but a blocked line was found above it — reading the terminal line (#308)")
	}

	// Recommend-close (BEH-603): a zero-net-diff branch is NOT a push and NOT a failure
	// to retry. Keep the worktree as the audit artifact and return the disposition so
	// the loop keeps the ticket In Progress for a human (never released to Todo, never
	// re-run to the same conclusion) and posts the recommending-close breadcrumb. The
	// breadcrumb is left by the loop alone — the authoritative ticket-state owner, as
	// for every other no-PR disposition (cap-abort, no-PR release) — so the stage stays
	// silent here rather than double-posting. The worktree is clean (verify requires
	// it), so there is nothing uncommitted to recover.
	if result.RecommendClose {
		log.Event("review ⊘ " + result.Reason + " — keeping worktree, nothing pushed; recommending close (BEH-603)")
		return Result{OK: false, Disposition: RecommendClose}
	}
	if !result.OK {
		// A review killed mid-edit (spending cap / OOM) leaves its in-progress fixes
		// uncommitted. Without capturing them they vanish on the next resume — the
		// worktree is re-derived from the committed tip — and the resumed review
		// re-judges the original diff from scratch, flipping the verdict on the very
		// line review-1 had started fixing (BEH-559). Checkpoint-commit them (mirroring
		// the tdd stage's BEH-479 safety net) so the started work survives and the
		// resuming review's merge-base diff includes it. Done AFTER the push decision
		// above (which verify.Review made over the same, pre-checkpoint tree), so an
		// unverified, half-applied fix is never pushed — only preserved. A no-op when
		// the worktree is already clean (a red-but-clean gate has nothing uncommitted
		// to recover).
		if !wt.Clean() {
			if checkpointHeldElsewhere(cfg, args.Identifier, h.RunID(), worktreePath, log) {
				// another live run's edits, not this session's (#366)
			} else if cErr := wt.Checkpoint(args.Identifier, reviewSession); cErr != nil {
				log.Event("⚠ review session left uncommitted edits and the recovery checkpoint commit failed (" + cErr.Error() + ") — recover them manually at " + worktreePath)
			} else {
				log.Event("✓ harness recovery checkpoint committed on " + wt.Branch() + " — the review session's in-progress edits are preserved (unverified: a resumed review will see them, finish or re-run before opening a PR)")
			}
		}
		// Red/crash/dirty → keep the worktree (recoverable artifact), do not push.
		// A spending-cap abort that killed the review before it could ship is surfaced
		// so the loop classifies this as retry-after-reset (breaker-neutral), not a
		// ship failure that should advance the circuit breaker. Name the failing gate
		// (BEH-634) so a red gate is diagnosable by name, matching how internal/ci names
		// a failing check — the empty-name case (a non-gate failure) omits the clause.
		gateClause := ""
		if gateRes.FailedGate != "" {
			gateClause = fmt.Sprintf(" [gate %q]", gateRes.FailedGate)
		}
		// A gate the environment failed on its run and its re-run is told apart from
		// a real red in the stage's own verdict line too (#472).
		switch {
		case gateRes.NeverRan():
			gateClause += fmt.Sprintf(" — infra: the gate never ran (%s), not a test failure", gateRes.Infra)
		case gateRes.KilledTwice():
			gateClause += " — infra: gate killed twice (likely OOM), not a test failure"
		case gateRes.Infra != "":
			gateClause += fmt.Sprintf(" — infra: red twice with %s, not a test failure", gateRes.Infra)
		}
		log.Event(fmt.Sprintf("review ✗ %s (gate exit %d)%s — keeping worktree, nothing pushed", result.Reason, gateExit, gateClause))
		// What the gate printed goes in the run log, so a gate that could not run its
		// tool reads as PATH (#46), and a guard that reports on stdout reads as its
		// own diagnostic rather than make's exit summary (#176).
		if s := redGateNarration(log.Dir, gateRes); gateExit != 0 && s != "" {
			log.Event("review · " + s)
		}
		return capFailure(reviewOutcome)
	}
	log.Event("review ✓ " + result.Reason)

	return land()
}

// gateLogTail is the last gateLogTailLines lines of a red gate's step log under
// logDir, for the review re-launched over it (#111). A log the harness cannot read
// falls back to the stderr tail the gate's outcome carries.
func gateLogTail(logDir string, g fix.GateResult) string {
	if tail := stepLogTail(logDir, g.Log, gateLogTailLines); tail != "" {
		return tail
	}
	if g.Outcome.StderrTail != "" {
		return g.Outcome.StderrTail
	}
	return "(the gate's log could not be read)"
}

// redGateNarration is what the run log says a red gate printed (#176): the path
// of its step log and that log's tail — the tool's stdout, where a guard script
// reports — then its stderr tail, which is often only the task runner's exit
// summary. Empty when the gate left neither.
func redGateNarration(logDir string, g fix.GateResult) string {
	var parts []string
	if g.Log != "" {
		path := filepath.Join(logDir, g.Log)
		if tail := stepLogTail(logDir, g.Log, gateNarrationTailLines); tail != "" {
			parts = append(parts, fmt.Sprintf("gate step log %s, last %d lines:\n%s", path, gateNarrationTailLines, tail))
		} else {
			parts = append(parts, "gate step log "+path+" (empty or unreadable)")
		}
	}
	if g.Outcome.StderrTail != "" {
		parts = append(parts, "gate stderr tail:\n"+g.Outcome.StderrTail)
	}
	return strings.Join(parts, "\n")
}

// stepLogTail is the last n lines of the step log name under logDir; "" when
// there is none, it cannot be read, or it is blank.
func stepLogTail(logDir, name string, n int) string {
	if name == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(logDir, name))
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// resolveRebaseConflict launches the bounded sandboxed conflict resolution
// (internal/fix) when the proactive pre-push rebase onto base hits a genuine
// content conflict (BEH-581) — the dead-end that previously stranded a
// fully-reviewed, gate-green branch in a worktree with no autonomous recovery. The
// branch is the harness's own, so it is replayed (fix.Rebase) and force-pushed. It
// returns true only when the resolution is verified and the re-gate (gateLabel)
// over the rewritten tree is green, authorising the push; its Overlaps are what
// the session reported the branch duplicates of main (#255). Any other failure keeps
// the worktree and leaves a tracker breadcrumb so the work surfaces (a
// spending-cap abort defers quietly — it retries after reset, not a conflict).
func resolveRebaseConflict(fixes fix.Env, target fix.Target, comment func(string), trigger, gateLabel string, conflicted []string) fix.ConflictResult {
	fixes.Log.Event("review ↻ " + trigger + " hit a content conflict — launching a sandboxed conflict-resolution session (BEH-581)")
	res := fixes.ResolveConflict(fix.Conflict{
		Target:     target,
		Strategy:   fix.Rebase,
		Regate:     func(e fix.Env) fix.GateResult { return e.ResolutionGates(gateLabel) },
		Conflicted: conflicted,
	})
	branch := fixes.Host.Worktree().Branch()
	switch {
	case res.OK:
	case res.SpendingCapAbort:
		fixes.Log.Event("review — keeping worktree for the retry after reset")
	case res.BaseRed != nil:
		fixes.Log.Event("review — keeping worktree, nothing pushed")
		comment(fmt.Sprintf(
			"The %s conflict was auto-resolved on `%s`, but gate %q is red on `main` itself (`%s`), with nothing of this branch on it, so nothing was pushed. The rebased branch is waiting in a worktree: `main` needs repairing, not this branch. (#250)",
			trigger, branch, res.BaseRed.Verdict.Gate, res.BaseRed.SHA,
		))
	case res.Resolved && res.Gate.Infra != "":
		fixes.Log.Event("review — keeping worktree, nothing pushed")
		comment(fmt.Sprintf(
			"The %s conflict was auto-resolved on `%s`, but the post-rebase gate re-run could not finish: %s. That is the host, not the branch, and no test failed; the rebased branch is waiting in a worktree. (#472)",
			trigger, branch, res.Reason,
		))
	case res.Resolved:
		fixes.Log.Event("review — keeping worktree, nothing pushed")
		comment(fmt.Sprintf(
			"The %s conflict was auto-resolved on `%s`, but the post-rebase gate re-run failed (exit %d). The rebased branch is waiting in a worktree for a look. (BEH-581)",
			trigger, branch, res.Gate.Outcome.ExitCode,
		))
	default:
		fixes.Log.Event("review — keeping worktree, nothing pushed")
		comment(fmt.Sprintf(
			"Auto-rebase onto `main` (%s) could not be completed for `%s`: %s This branch passed cold review and the harness gate, but it now needs a manual rebase onto `main`. It is waiting in a worktree. (BEH-581)",
			trigger, branch, res.Reason,
		))
	}
	return res
}

// overlapSection is the PR body's own section for what a pre-push conflict
// resolution reported the branch duplicates of what origin/main gained underneath
// it (#255); "" when it reported nothing. The earlier review judged the branch
// against the old base, so it never saw these, and nothing re-reviews them: the
// PR ships, and its reader decides.
func overlapSection(overlaps []fix.Overlap) string {
	return fix.OverlapSection("While this branch was in review, `main` gained code that the branch also implements in a mechanism of its own. The conflict-resolution session that rebased the branch reported these and left the branch's version in place. The review above judged the branch against the old base, so it did not see them, and nothing has re-reviewed them since:", overlaps)
}

// reviewResolution is the review of what a pre-push conflict resolution wrote after
// the branch passed review (#114), run once the resolution is verified and its
// re-gate is green. It compares the reviewed range, base..head, with the resolved
// branch. A resolution that changed nothing beyond the files git reported as
// conflicted goes straight to the push. Anything more is handed to a review session
// scoped to it, via launch, and the push waits on that review's verdict and, if it
// committed a fix, on a fresh gate over it. Either way the returned note tells the
// PR's reader what was written after review. A failure keeps the worktree and
// leaves a tracker breadcrumb naming the unreviewed files.
func reviewResolution(fixes fix.Env, comment func(string), base, head string, conflicted []string, launch func(base string, r *prompt.Resolution) session.Outcome) ship.Resolution {
	log, wt := fixes.Log, fixes.Host.Worktree()
	rw, err := wt.RewrittenSince(base, head)
	if err != nil {
		reason := "could not read what the conflict resolution changed: " + err.Error()
		log.Event("review ✗ " + reason + " — keeping worktree, nothing pushed (#114)")
		comment(fmt.Sprintf("The pre-push conflict on `%s` was auto-resolved, but the harness %s, so it cannot tell what was written after review. The rebased branch is waiting in a worktree for a look. (#114)", wt.Branch(), reason))
		return ship.Resolution{}
	}
	flagged := map[string]bool{}
	for _, p := range conflicted {
		flagged[p] = true
	}
	var beyond []string
	for _, p := range rw.Files {
		if !flagged[p] {
			beyond = append(beyond, p)
		}
	}

	note := "**Written after review.** The pre-push rebase onto `main` conflicted in " + codeSpans(conflicted, "a file") + ", and a conflict-resolution session resolved it after the review above; the gates were re-run over the result."
	if rw.Messages {
		note += " The session also reworded the branch's commit message(s)."
	}
	if len(beyond) == 0 {
		log.Event("review · the conflict resolution changed nothing beyond the conflicted files — no scoped review needed (#114)")
		return ship.Resolution{OK: true, Note: note}
	}

	log.Event("review ↻ the conflict resolution also changed " + strings.Join(beyond, ", ") + " beyond the conflicted files — launching a scoped review of it before the push (#114)")
	newBase, _ := wt.BaseSHA()
	headBefore, _ := wt.HeadSHA()
	out := launch(newBase, &prompt.Resolution{
		ReviewedBase: base, ReviewedHead: head,
		Conflicted: conflicted, Beyond: beyond, Messages: rw.Messages, RangeDiff: rw.RangeDiff,
	})
	// A session the spending cap or a stop signal cut short reviewed nothing, so it
	// did not decline the changes either: hold the push, but leave no breadcrumb
	// saying it did, as the resolution session's own cap abort defers quietly.
	if _, stopped := out.Interrupted(); stopped || out.SpendingCapAbort {
		log.Event("review ↻ scoped review of the conflict resolution was cut short before its verdict — keeping worktree, nothing pushed (#114)")
		return ship.Resolution{}
	}
	// The post-resolution gate is already green over headBefore; a fix the scoped
	// review committed is gated afresh, like any other review fix, with the gates
	// origin/main declares now, as the rebased branch stands on it (#509).
	var gate session.Outcome
	if headAfter, _ := wt.HeadSHA(); headAfter != headBefore {
		gate = fixes.OnBase().Gates(gateStep + "-resolution").Outcome
	}
	result := verify.Review(wt, gate, out)
	if result.OK && !wt.IsRebasedOnto(gitpkg.BaseRef) {
		result.OK, result.Reason = false, "the scoped review left the branch off origin/main"
	}
	if !result.OK {
		log.Event("review ✗ scoped review of the conflict resolution: " + result.Reason + " — keeping worktree, nothing pushed (#114)")
		comment(fmt.Sprintf(
			"The pre-push conflict on `%s` was auto-resolved, but the resolution also changed %s, which git did not flag, and the scoped review of those changes did not clear them: %s. The rebased branch is waiting in a worktree for a look. (#114)",
			wt.Branch(), codeSpans(beyond, ""), result.Reason,
		))
		return ship.Resolution{}
	}
	log.Event("review ✓ scoped review cleared what the conflict resolution wrote beyond the conflicted files (#114)")
	note += " It also changed " + codeSpans(beyond, "") + ", which git did not flag; a scoped review of those changes cleared them before the push."
	return ship.Resolution{OK: true, Note: note}
}

// codeSpans renders paths as a comma-separated list of Markdown code spans, or
// none when there are no paths.
func codeSpans(paths []string, none string) string {
	if len(paths) == 0 {
		return none
	}
	spans := make([]string, len(paths))
	for i, p := range paths {
		spans[i] = "`" + p + "`"
	}
	return strings.Join(spans, ", ")
}

// unhandedAtTip is the run of recovery checkpoints at wt's branch tip, for the
// review envelope to name as unhanded-off work (#431); nil when the tip was
// handed off. Read again before each re-launch: a session that amended the
// checkpoint into its handoff leaves none to name.
func unhandedAtTip(wt gitpkg.Worktree) *prompt.Unhanded {
	cp, ok := wt.TipCheckpoint()
	if !ok {
		return nil
	}
	return &prompt.Unhanded{Commit: cp.Commit, Since: cp.Since, Paths: cp.Paths}
}
