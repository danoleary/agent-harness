# Agent Harness — Design

> Docs for the agent harness are deliberately **separate** from the herd docs
> (`/CONTEXT.md`, `/docs/adr/`). The harness lives at `herd/agent-harness/` for
> now and may move out to its own repo later; nothing here should bleed into
> herd's domain docs.

## What it is

A Go harness that works the BeHerd Linear backlog one ticket at a time through
**three single-role tools**, each a separate binary under `cmd/`, each taking a
ticket id, each running one Claude Code skill inside its own ephemeral Docker
sandbox (so Claude can run with `--dangerously-skip-permissions` safely):

1. **`implementation`** (skill: `/tdd`) — red-green-refactor implementation; ends
   at a handoff commit on `feat/beh-nnn`. No push, no PR.
2. **`review`** (skill: `/review-worktree`, steered off its findings/push/PR
   steps) — a *cold* review of the worktree diff; applies fixes as a local commit.
   The **harness** (host-side, after the container exits) then independently
   re-runs the quality gates in a throwaway container and, **only if they pass,
   pushes the branch and opens the PR** with `gh`. It then **watches GitHub CI**
   for the PR and, on a red check, runs a bounded auto-fix loop (diagnose + fix in
   the sandbox over the same worktree, push, re-poll) before reporting the terminal
   CI result — local gates green is not CI green (BEH-414).
3. **`retrospective`** (skill: `/retrospective`, new) — runs **last**; reads
   *every prior session's transcript* for the ticket plus the diff, and writes
   harness/environment findings to `/findings/out.json` (**always**, even `[]`).
   The harness then files each finding to Linear.

**Three agents, three roles. The contract between them is the shared host
checkout** — the worktree (code) and the ticket-keyed transcripts — **plus the
`/findings/out.json` dropbox.** Each tool advances that shared state; none of
them reaches a remote. This single-role split is deliberate: in an earlier
two-role design the findings/retrospective step lived *inside* `/tdd` and was
silently skipped (the agent ended with a summary and never wrote `out.json`), so
"no systemic issues found" was indistinguishable from "the step never ran."
Making retrospective its own agent with a single job — and making an absent
`out.json` a hard failure (see ground truth below) — closes that gap.

The eventual destination is an autonomous loop over the `ready-for-agent` queue (see
**The loop**), but the three tools are independently runnable by hand first.

## Build order

This is built incrementally; the autonomous loop is the destination, not the
first deliverable. The build order is the three tools, in pipeline order, each
runnable by hand against a ticket id before the next is added:

1. **`implementation BEH-NNN`** (was `run-tdd`) — fetch + claim the ticket, run
   *only* `/tdd` in the sandbox, verify by ground truth that the worktree exists
   and a handoff commit landed. Before claiming or launching, it skips a ticket
   whose work already merged on `main` (`git.TicketAlreadyOnMain` greps recent
   `origin/main` history for the key, fetching first) — re-dispatching it would
   burn a worktree + install to discover an empty diff and wrongly flip a done
   ticket to In Progress (BEH-528). `--force` overrides for a false positive.
   The skip is the run's **AlreadyOnMain** Disposition, naming the commit: the
   slice ends there, and the loop labels the ticket blocked for a human to close
   rather than releasing it to be selected again (ADR-0056).
   It skips, the same way, an umbrella whose every sub-issue the tracker reports
   done (`ticket.ChildrenDone`): its work merged under the children's numbers,
   and a session would only confirm that after a provision and a base gate. That
   is the **ChildrenResolved** Disposition, naming the children (#498). An
   umbrella with only some children done is dispatched, and the prompt marks
   those done, without their specs, so the session does not implement them again.
   It also logs an *advisory* (never a skip) when the ticket cites code symbols
   that no longer exist in `web/src` (`git.ResolvedAdvisory`) — the BEH-544
   signal that the work likely already merged, often under a *sibling* ticket the
   own-key scan above can't catch. This stays advisory because the symbol signal
   is heuristic (a cited symbol can be absent because the ticket asks to *create*
   it); the `/tdd` prompt separately steers the in-session agent to verify the
   premise still holds and recommend close rather than fabricate a no-op change.
   A session that finds the ticket already fixed on `origin/main` stops without
   committing and names the fixing commit in `/findings/resolved.json`; once git
   confirms `origin/main` contains it, the run is **ResolvedOnMain** rather than a
   failed `tdd ✗` (ADR-0052). A session that cannot go on until a human decides
   writes a reason and questions in `/findings/blocked.json` instead: the run is
   **SessionBlocked**, review is skipped, and the loop labels the ticket blocked
   and comments them. The same file's `follow_ups` are filed as tickets linked
   to this one, not ready
   ([ADR-0070](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0070-a-session-reports-a-block-or-a-follow-up-in-a-marker.md)).
   The next session of the ticket is told the follow-ups already filed, and a
   follow-up that reads as a twin of one of them is skipped rather than filed
   ([ADR-0081](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0081-a-follow-up-already-filed-for-the-ticket-is-not-filed-again.md)).
   To keep the "recommend close" verdict from firing on valid tickets (BEH-629),
   extraction reads only inline-code spans outside fenced blocks, pairing
   backtick runs by length so a fence can't shift the pairing onto prose (#66);
   it keeps only identifiers with an inner capital or a digit, so a capitalised
   English word (`Fixes`, `Notes`) is never a symbol; it drops known third-party
   package internals (e.g. `sentryFunctionMiddlewareHandler`);
   and grades the verdict: a symbol named in an add/introduce context (`Add a
   `beforeSend``) is one the ticket exists to *create*, so its absence downgrades
   to a soft "verify premise" note — only a missing symbol the ticket implies
   *already exists* keeps the strong "recommend close" wording. Since no verb
   list catches every way a ticket names its target ("one composition root,
   `X`, that both callers use"), a missing symbol is also checked against git
   history (#116): one that no commit ever added or removed as a whole word
   (`git log -G`, so `NewThingy` is not history for `NewThing`, #455) was
   never removed, so it gets the soft note too. A code span that quotes tool
   output (`--- FAIL: TestX`, `=== RUN …`) or carries a `<…>` placeholder
   cites no symbols at all (#455). Dependency
   symbols are not repo code either (#69): a symbol cited behind a package
   qualifier the repo doesn't own (`tea.Model`, where no source-root directory
   is named `tea`) is dropped, and when the ticket names a `go.mod` dependency
   by module path, a missing bare symbol downgrades to the soft note.
   A third, complementary advisory (`git.ResumedBranchAdvisory`, BEH-554) fires
   when the ticket's *own* `feat/<slug>` branch already carries un-merged commits
   referencing it — a *resumed* worktree whose prior session already landed a
   complete fix. The merge-base with `main` is stale, so `TicketAlreadyOnMain`
   sees nothing and `ResolvedAdvisory` stays quiet when the fix *added* code. It's
   advisory (a resumed branch can hold *incomplete* work too), so instead of
   skipping, the host swaps the `/tdd` prompt for the `prompt.ResumedBranch` variant,
   which steers the agent to inspect the branch's existing commits (`git log
   origin/main..HEAD`) and prefer verify-and-handoff over re-implementing.
   A resumed branch that still stands on the handoff the *last* session left and
   the host verified (no commit since but harness checkpoints) skips the session
   outright and starts the run at review (#367,
   [ADR-0062](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0062-a-re-run-on-a-branch-that-stands-on-its-verified-handoff-starts-at-review.md)).
   A fourth advisory (`Ticket.OpenQuestions`, #90,
   [ADR-0028](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0028-a-ready-ticket-with-open-questions-is-dispatched-with-a-warning.md)) fires when the
   ready-labelled ticket's body still has a section of questions for a human — a
   heading like "Open questions (for a human before this is agent-ready)", "Not
   yet agent-ready" or "Questions for a human", outside fenced blocks, not marked
   resolved and not empty or "None". It logs the headings and adds an envelope
   section that names them and tells the session not to answer them silently:
   leave a question open if the work does not need it, otherwise decide, record
   and flag the decision for review in the handoff.
   A fifth advisory (`git.LandedSince`, #335,
   [ADR-0055](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0055-a-commit-that-landed-on-a-file-the-ticket-names-is-named-at-dispatch.md))
   catches a fix that landed under another number without naming the ticket, as
   #318 did for #317. It lists the commits that reached `origin/main` since the
   tracker says the ticket was filed and changed a file the ticket names. It logs
   them, and the envelope tells the session to read them first and, if one is the
   fix, stop with "already fixed on main by <sha>" and the `/findings/resolved.json`
   marker that makes the run ResolvedOnMain (ADR-0052).
   A ticket that names an ADR file by number (`Ticket.ADRFiles`, #228) gets an
   envelope section that names the files and says a *new* ADR takes the next free
   number on `origin/main`, whatever the ticket wrote
   ([ADR-0034](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0034-adr-numbers-are-reserved-in-an-append-only-index.md)):
   other ADRs land while a ticket waits. The retrospective envelope, which drafts
   tickets as findings, tells a finding to name a new ADR by slug only.
   A sixth advisory (`git.MissingADRs`, #502,
   [ADR-0091](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0091-a-ticket-citing-an-adr-missing-from-origin-main-is-dispatched-with-a-warning.md))
   fires when the ticket cites an ADR as `ADR-NNNN` (`Ticket.ADRRefs`) that has
   no `docs/adr/NNNN-*.md` on `origin/main`: a planned ADR, or one on an
   unmerged branch, which the sandbox cannot read. Implementation and review both
   log it, and their envelopes name the missing ADR, make the ticket's
   acceptance criteria the only spec and ask for the gap, and any choice made in
   its place, in the handoff. An `origin/main` with no ADR under `docs/adr/`
   raises nothing.
   With a `[sentry]` table (#211,
   [ADR-0041](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0041-the-host-fetches-the-sentry-issues-a-ticket-cites-into-the-prompt.md)),
   the host also reads the Sentry issues the body cites (`HERD-3P`, or an issue
   URL) with `SENTRY_AUTH_TOKEN`. It scrubs them of user data and credentials and the
   implementation and review envelopes carry them after the ticket context, as a
   snapshot. An issue it can't read is logged and named in the envelope as not
   fetched, and dispatch goes ahead.
2. **`review BEH-NNN`** — run `/review-worktree` over the existing worktree, then
   host-side re-run the gates and, if green, push + open the PR.
3. **`retrospective BEH-NNN`** — run `/retrospective` over the ticket's
   transcripts, then file any `out.json` findings to Linear.

Selection, stop control, the circuit breaker, and the loop that chains the three
are layered on only once the tools work correctly by hand. The three binaries
share their plumbing (container launch, transcript tee, ground-truth verify,
findings filing) via `internal/` so each `cmd/` entry stays thin.

## The pipeline

The **pipeline** is the single-ticket chain that sits between the three
hand-tools and **The loop**: `pipeline BEH-NNN` runs implementation → review →
retrospective over *one* hand-passed ticket, then exits. It has no ticket
selection, no stop control, and no circuit breaker — those belong to the loop,
which is "select a ticket, run the pipeline, repeat." The three standalone tools
stay exactly as they are; the pipeline is an addition, not a replacement.

```
pipeline BEH-NNN:
  fetch + fast-forward origin/main on the primary checkout   // once, at the top — not per stage

  --- implementation ---
  run the implementation stage (claim, /tdd, ground-truth verify)
  if not OK -> record failure; SKIP review (nothing to review)

  --- review (only if implementation OK) ---
  run the review stage (cold /review-worktree, host-side gate + push + PR)
  if not OK -> record failure

  --- retrospective (ALWAYS, even if a prior stage failed — unless implementation
      was interrupted, held on a red base, already on main, or cap-aborted, or
      review failed hard on a tracker it never reached) ---
  run the retrospective stage (/retrospective over logs/BEH-NNN/, file findings)
  # its value is highest on a failed slice — that's the run worth mining for findings

  exit 0 iff every stage that RAN succeeded; non-zero otherwise
```

Design decisions, and why:

- **In-process, not subprocesses.** Each tool's `run()` body moves out of its
  `cmd/<tool>/main.go` into `internal/stages`, returning a typed result; both the
  existing `cmd/` wrappers *and* `cmd/pipeline` call it. This completes the
  established "thin `cmd/` over shared `internal/`" shape — the pipeline shares
  one config load and one `runlog`, gets real per-stage results instead of opaque
  exit codes, and stays a single process for clean Ctrl-C / timeout handling.
  Shelling out to `bin/*` would re-parse args, re-load `.env`, couple the pipeline
  to built binaries on `PATH`, and reduce each stage to an exit code.
- **Fast-forward `main` once, at the top — not per stage.** The three stages run
  seconds apart in one uninterrupted run, so `main` won't meaningfully move
  mid-pipeline; one fetch+ff keeps the worktree's merge-base honest for impl's
  "commits ahead of merge-base" check and review's gates. The loop's *per-session*
  ff exists because it runs many tickets over a long span — that rationale does
  not transfer to a single quick pipeline.
- **Retrospective always runs** (see the stop/skip rule above) — this is the one
  place the pipeline deliberately diverges from the loop's `if not OK -> skip
  rest`, because a failed slice is exactly the run whose transcripts are worth
  mining. The exception is an **interrupted** slice: a Stage whose session a stop
  signal killed (exit 128+N for SIGHUP/INT/QUIT/TERM — chiefly 130 and 143) ends
  the slice there, with no handoff verification and no retrospective, because
  the slice was cut short rather than broken and the process is likely going down
  with it (ADR-0030). A **cap-aborted** implementation ends the slice too: the cap
  is still in force seconds later, so a retrospective launched into it would die the
  same way and mine nothing (ADR-0067).
- **`--verbose`** forwards to all stages. **`--dry-run`** is pipeline-level: it
  prints the *plan* (ordered stages + each stage's resolved prompt/docker command
  as best it can be computed — the Stages' own run specs, previewed through the
  Runner with `<run-id>`/`<pid>` placeholders, ADR-0018) and explicitly notes that the review/retro commands
  assume impl's worktree/transcripts, which don't exist under dry-run. It claims
  nothing, launches nothing, touches no Linear. No subset/`--only`/resume flags —
  independence is already served by the three standalone binaries.
- **Exit code is plain `0`/`1`.** Per-stage verdicts are already logged loudly via
  `runlog`; the loop will read the structured stage results, not the exit code, so
  encoding which stage failed into the code buys nothing.

## Single-shot auto-select (`--next`)

`pipeline --next` runs the same single-ticket chain as `pipeline BEH-NNN`, but
**selects** the ticket instead of taking it as an argument: it resolves the
top-of-queue eligible ticket via **Ticket selection** (below), runs implementation
→ review → retrospective over it *once*, then exits. It is the smallest increment
that removes the "the human must name a ticket" step — and the seam **The loop**
later reuses, a loop being `--next` selection in a `for {}` with stop control and a
circuit breaker around it. There is no continuous run, no auto-fix, no circuit
breaker here; a human is still at the trigger, pulling it once per ticket.

```
pipeline --next:
  ticket = selectNextTicket()          // Linear read + claim — see "claim-on-select" below
  if no ticket -> log "no eligible ticket — queue empty"; exit 0   // empty queue is not a failure
  run the pipeline over ticket (exactly as pipeline BEH-NNN, with the held lease)
```

Design decisions, and why:

- **An explicit `--next` flag, not bare `pipeline`.** Auto-select **mutates Linear**
  (it claims the chosen ticket → In Progress) and burns a sandbox — too surprising a
  side effect to trigger by *omission*. Bare `pipeline` with no ticket keeps today's
  friendly `usage:` error rather than silently grabbing a ticket the user never named.
  `--next` together with an explicit `BEH-NNN` is a conflict and is rejected — you
  either name a ticket or ask for the next one, never both.
- **Claim-on-select (dequeue semantics).** `selectNextTicket()` claims the ticket
  (Todo → In Progress) **as part of selection**, before returning. This is what makes
  selection a *dequeue*: a second selection (a stray concurrent `--next`, or the
  future loop's next turn) sees the ticket is no longer Todo and picks the next one,
  so two selections can't both grab the same top ticket. The window shrinks to a
  single GraphQL round-trip. The cost — claiming *before* Docker preflight, which
  inverts the implementation stage's hard-won "never claim a ticket we cannot work"
  ordering — is paid back by **release-on-preflight-failure**, and the whole trade-off
  is recorded in [ADR-0003](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0003-claim-on-select.md).
- **A ticket lease carries the claim into the stage; the hand-passed path is
  untouched.** Selection hands over a *held* `lease.Lease` in `args.Lease`. The
  implementation stage then (a) skips its own claim (the lease already holds the
  ticket) and (b) if its **Docker preflight fails**, releases the lease so the
  dequeued-but-unworkable ticket returns to the queue instead of stranding In
  Progress. On the hand-passed path there is no lease yet: the stage makes an
  unheld one, preflight still precedes the claim, nothing to release, BEH-316
  ordering intact. Because the lease tracks whether the ticket is held *now*, a
  pipeline retry after a release re-claims it, and the loop's own release of a
  no-PR run is a no-op when a stage already released it (#25).
- **`--dry-run` performs no Linear *mutations* — but it does *read*.** `--next
  --dry-run` runs the real `selectNextTicket()` query to resolve the actual
  top-of-queue ticket and prints the plan for it, but **never claims** (no
  `MoveToInProgress`). The documented guarantee tightens from the hand-passed
  pipeline's "touches no Linear" to "**mutates** no Linear": selection is
  side-effect-free, so previewing *which* ticket `--next` would grab, and the plan it
  would run, is honest and useful. One log line marks it: `dry-run — selected BEH-NNN
  (not claiming)`.
- **Empty queue exits 0.** No eligible ticket is a normal steady state, not a failure;
  `--next` (the *single-shot* tool) logs `no eligible ticket — queue empty` and exits 0.
  The long-running **loop** treats the same empty-queue condition differently — it
  *idles and re-polls* rather than exiting (§The loop) — because a daemon's job is to
  wait for the next ready ticket, not to end. Both read "no ticket" from the same
  side-effect-free `selectNextTicket()`; only the reaction differs (exit vs idle). The
  distinct log line carries the "nothing to do" signal either way.

## The loop

```
startup:
  fetch + fast-forward origin/main on the primary checkout
  reset consecutive-failure counter

loop:
  if stop requested (Ctrl-C or STOP file)   -> exit cleanly

  --- disk reclaim (host-side, between tickets, ADR-0027) ---
  if statfs(worktrees volume).free < DiskReclaimThreshold:   // cheap probe every iter; default ~8 GiB (> the 5 GiB sandbox floor)
    run: scripts/prune-merged-worktrees.sh --yes             // removes ONLY merged-PR + clean worktrees (gh-aware); never main/dirty/no-PR
      with every worktree a live run is in (its locks/runs/<slug>.lock held) git-worktree-locked for the prune  // a retrospective runs after its PR merges, #404, ADR-0066
    if still < threshold -> run: pnpm store prune            // cheap, non-destructive, network-free follow-up
    if still < threshold -> run: docker builder/image prune  // tertiary: the harness's usual hog (build cache + unreferenced images), which the cheaper prunes can't reach; runs last (heaviest). Removed sandbox image self-heals via Preflight resolve-on-miss
    narrate "reclaimed …, freed X" only if it acted
    # non-fatal: a failed prune (gh down / ENOSPC / daemon down) is logged and the loop continues — NOT a ticket outcome, never touches the breaker

  --- red-base hold (ADR-0039) ---
  if the last ticket was held on a red base:
    fetch origin/main
    if origin/main is still the held base AND its red verdict has not expired:
      log "still held on <sha>, re-check at HH:MM"   // one line, not a select→claim→provision→release cycle
      sleep pollInterval in short ticks, checking stop each tick
      continue                              // no tracker call, no worktree, no post_create
    forget the hold                         // main moved, the verdict expired, or main is unreadable: select again

  ticket = selectNextTicket()               // Linear GraphQL, harness-owned
  if no ticket:                             // daemon: empty queue is IDLE, not done
    log "queue empty — idle, will re-poll"
    sleep pollInterval in short ticks, checking stop each tick  // responsive stop while idle
    continue                                // re-poll; a newly ready-for-agent ticket is picked up

  Linear: move ticket -> In Progress         // harness owns ALL Linear I/O

  --- host-side worktree provisioning (BEH-636) ---
  git worktree add -b <branch_prefix>/beh-nnn <worktrees_dir>/beh-nnn (based on origin/main)  // harness owns creation; skipped when the worktree already exists
  reused worktree with 0 commits ahead + clean tree: fetch, reset --hard origin/main  // nothing to preserve; else the session + base gate read a superseded base (#334)
  post_create hook: throwaway container runs the Consumer's toolchain setup in the worktree  // herd: env links + pnpm install + Playwright. warn-only.
  # EXCEPT exit 127/126 — the shell could not find/execute the command (#46): the command is not on PATH in the
  # worktree-command container, which the session's container cannot fix. Fail fast: log the command + stderr tail,
  # release the claim, launch no session. A re-run in a still-broken environment stops here too.
  # retires the sandbox-runs-new-worktree.sh coupling: git creation is host-side, toolchain is a declared config hook
  # post_create runs on EVERY pass, not just a fresh worktree: a resumed tree is routinely stripped of deps
  # (handoff strip BEH-412 / OOM-killed install BEH-523) while still looking ready, so it must be idempotent (BEH-796)

  base gate: an untouched base runs every Gate before the session; red twice -> BaseRed  // #125, ADR-0036
    a gate scoped by the diff against origin/main runs its base_command over what main   // #497, ADR-0082
      changed since the last green base; no base_command or no earlier green base ->
      "skipped: vacuous on base", and a gate that ran 0 tests is vacuous, not passed

  --- implementation: /tdd (sandbox, 30 min cap) ---
  run: claude -p "/tdd Work on BEH-NNN. The worktree at <worktrees_dir>/beh-nnn on <branch_prefix>/beh-nnn already exists — cd in; do NOT run new-worktree.sh. <injected ticket context>"
  impl OK <=> worktree exists AND <branch_prefix>/beh-nnn has >=1 commit ahead of merge-base(origin/main)
  if not OK -> log + Linear breadcrumb comment + skip rest + record failure + continue

  fetch + fast-forward origin/main           // "pull main after every session"

  --- review prep: repopulate web/node_modules before the cold session (BEH-490) ---
  throwaway install container: `pnpm install --frozen-lockfile` in the worktree
  # handoff strips node_modules (BEH-412); pre-install so the session doesn't pay it mid-gate. warn-only.
  # EXCEPT exit 127/126 (#46): abort the review stage before the session launches, keep the worktree.

  --- review: /review-worktree (sandbox, 25 min cap) ---
  run: claude -p "/review-worktree <worktree-path>  <injected ticket context + 'do not touch the issue tracker; commit locally ONLY — do NOT push, do NOT run gh; do NOT emit findings (retrospective owns that)'>"
  # agent has no GH_TOKEN; it can only commit into the shared local .git
  # re-run over an unchanged branch (#44): the stage records each verdict's Disposition line
  # and the HEAD it covered in logs/<KEY>/review-verdict.json (re-recorded at the landed tip).
  # When HEAD still matches and that verdict was clear (a blocked one waits on a human), the envelope tells the session the prior verdict and the range
  # origin/main..<head>: re-emit that Disposition, commit only for a real defect.
  # A review that commits no fix skips the gate and reports `Gate: deferred to host re-run` (#285):
  # the host re-run below gates the same HEAD and is the only one that decides the push.

  --- review ground truth + push gate (harness, host-side) ---
  re-run each config-declared named gate (BEH-634) in its own throwaway container, in
    order, on feat/beh-nnn — herd's are `pnpm run check` then `pnpm run typecheck`; a Go
    Consumer's would be `go test ./...`. Stops at the first red and reports it by name.
    Each gate (and post_create) runs as a NON-login `bash -c <command>`, so it sees the image's ENV
    PATH exactly as the session does — a login shell's /etc/profile reset PATH on Debian and turned
    a green session into a red gate on `command not found` (#38).
  docs-only short-circuit (BEH-687): if the branch's net diff against origin/main touches ONLY
    documentation/prose paths no gate reads (root markdown, `docs/**` — NOT anything under a module
    source tree like `web/`, NOT a skill tree such as `.claude/` when the Consumer declares it because a
    gate or CI job reads its SKILL.md files, and NOT scripts/workflows/migrations/manifests), SKIP the heavy host gate
    re-run entirely (oxlint + oxfmt over ~1200 files + tsgo validate nothing a prose edit could break —
    the PR #743 waste). Treated as a green gate. Read fresh at each gate call so a code edit committed by
    an earlier session flips it off; fail-safe to running the full gate on any git doubt. The qualitative
    review + clean-tree + mergeability gates still apply — only the compile/format gate is skipped.
  review OK <=> ALL gates are GREEN AND worktree is clean AND the review session emitted its verdict
                AND that verdict's disposition is NOT `blocked` (BEH-580)
                AND the branch makes a NON-empty net diff against origin/main (BEH-603)
                // never the agent's self-report; a green gate is NOT a review (BEH-569)
  a red gate the shell could not run (exit 127/126, or the shell's/make's own "command not found" /
    "No such file or directory" report for the command in its stderr tail — make wraps a recipe's 127 as
    exit 2) is reported as `gate re-run could not execute … (environment, not code)`, NOT "gate re-run is
    red"; if the review session reached a clear verdict running the gates in its own container, the reason
    names the session/gate-runner shell/PATH difference. Any red logs the gate's stderr tail (#46) and,
    with it, its step log's path and last lines: a guard that reports on stdout leaves stderr only
    make's `Error 1` (#176).
  a gate that never ran — docker could not start it (exit 125), its branch image failed to build, or
    the shell could not find (127) or execute (126) its command — is infra, never a test failure: it is
    not re-run, records no red base, and holds the push without blaming the branch (#507, #509,
    ADR-0094). A re-gate after a rebase onto origin/main, a base gate of origin/main alone and a CI
    fix's merge gate run the gate list origin/main's config.toml declares now, not the one the run
    loaded at its start.
  if review has NO verdict but exited CLEANLY (code 0, not an OOM/cap-abort) over a clean,
     gate-green worktree (BEH-624): the diff is byte-identical and already verified — the review
     just stopped a turn short of printing its verdict. Re-launch the review session in-stage,
     BOUNDED (initial + 1 re-launch), re-gating the possibly-rewritten tree each time, before
     falling through to fail-closed. The cheapest incompleteness class to recover — mirrors the
     OOM / conflict-resolution re-launch pattern; a persistent no-verdict still fails closed and
     keeps the worktree. (An OOM 137, a cap abort, a dirty tree, or a red gate are NOT eligible.)
     A session that exited non-zero on an API transport error (#486, ADR-0079: the API host
     unreachable or 5xx after the CLI spent its own retries) takes the same re-launch, after
     the harness waits, with a bounded backoff, for api.anthropic.com to resolve. If it never
     does, or the attempts run out on the same error, a clean, gate-green tip is recorded as the
     verified handoff (ADR-0062), so the next dispatch starts at review.
  if a gate is RED over a clean tree, whether over a commit the review session ITSELF made (HEAD moved
     during the session) (#111) or over the implementation's handoff the review made no commit on (#400):
     re-launch the review once (`review-gatefix`), handed the failing gate's name, the tail of its
     step log (`gate-<name>-<run>.log`) and which of the two commits it is red over, then re-gate
     (`gate-gatefix-*`) and re-decide. BOUNDED to one; still red -> the ordinary red-gate failure. NOT
     eligible: a dirty tree, a blocked verdict, an OOM / watchdog cap-kill / spending-cap abort of the
     session or the gate, or a gate the shell could not run (#46). The envelope promises every review
     this re-launch, so a Consumer body can drop the heavy suites the host gate repeats anyway; the
     host gate stays the only push authority (ADR-0002).
     A body that drops a diff-scoped suite leaves the session blind to what it selects, such as a
     test in another directory that imports a changed module; a gate's `list_command` prints that
     selection, and the implementation and review envelopes tell the session to run every file it
     lists (#496, ADR-0085).
  if that red gate was KILLED on its run and its re-run (#472, likely OOM): no review re-launch
     (#504, ADR-0090). Wait 120s, then re-run host-side the killed gate and the gates after it
     (`gate-killed-*`) and re-decide; green -> push, a real red -> the re-launch above, still
     killed -> the ordinary red-gate failure, nothing pushed.
  if recommend-close (BEH-603): worktree clean AND `git diff origin/main` is EMPTY
                // a zero-net-diff branch (the empty-commit BEH-365 produced) — checked before the
                // gate/review checks, after the clean-tree gate (a dirty tree may hide uncommitted work)
    -> NO push, NO PR: this is a correct terminal no-op, not a failure. The implementation +
       review correctly declined to ship an empty commit and concluded the ticket is a
       duplicate/superseded. Surface a Linear breadcrumb recommending the ticket be CLOSED,
       KEEP the worktree for audit, and return the recommend-close disposition. The loop CLOSES
       the ticket — moves it to the terminal Canceled state (BEH-682) — which takes it out of both
       the --next selection pool and the stale-claim reaper pool, so it can never re-loop to the
       same conclusion (NOT released to Todo). Merely keeping it In Progress, the prior disposition,
       was defeated by the reaper releasing it back to Todo past the claim TTL. If no tracker closer
       is wired or the close call fails, it degrades to keeping the ticket In Progress for a human.
       The breaker treats it as neutral. (Fixes the PR #642 mistake.)
  if OK     -> git -C <worktree> rebase origin/main   // BEH-570: replay onto the fresh base
                 - clean replay  -> continue (the long pipeline let main move; PR opens current)
                 - git failed with no unmerged paths (#164, ADR-0037) -> log git's output, replay once
                     more; a second failure keeps the worktree + breadcrumb, with no resolution session
                 - content conflict -> NO dead-end (BEH-581): launch a sandboxed conflict-resolution
                     session over the worktree (rebase + resolve + commit, like the CI auto-fix),
                     verify ground truth (clean tree AND branch actually rebased — not abort-to-stale),
                     re-run the host gate on the resolved tree; only then push. A session that
                     ended on its own background test run, which the CLI then killed, is logged
                     unverified, and a gate killed twice still lets the gates after it run
                     (#501, ADR-0093). If it can't land a
                     clean, re-gated rebase -> abort + KEEP worktree + Linear breadcrumb (a spending-cap
                     abort defers quietly). A genuine unresolvable conflict still ends with a human.
                     Then (#114, ADR-0035) compare the reviewed range with the resolved one: files
                     whose changed lines differ, beyond the ones git flagged as conflicted, get a
                     scoped review session over the range-diff before the push (a blocked or absent
                     verdict keeps the worktree + breadcrumb), and the PR body says what was
                     written after review. The session also lists what main added in the
                     branch's files since the old base, switches the branch to main's version
                     where that is mechanical, and reports the overlaps it left in
                     /findings/overlaps.json; the PR body carries them in their own section,
                     with no second review (#255, ADR-0050).
               git -C $PROJECT_PATH push origin feat/beh-nnn
               gh pr create --repo <origin> --head feat/beh-nnn --base main \
                            --title <templated> --body <templated: ticket id + commit subjects>
               a push or PR that never reached the remote (a network error, #490, ADR-0083) records
                 the tip as ship pending; the next run on that same tip launches no implementation
                 or review session and no gate re-run: post_create, then straight to this landing
  if not OK -> log + Linear breadcrumb comment + KEEP worktree + record failure + continue
               # incl. verdict-absent (spending-cap abort / OOM): fail closed, never push an unreviewed diff
               # incl. verdict-blocked (BEH-580): review ran + found an unresolved Blocker/Important
               #   finding it couldn't self-resolve → fail closed, keep worktree for a human decision

  the PR is open: the review stage returns Shipped (and OK) here, logging "review ✓ PR open; CI is
    left to the PR loop". It never watches CI (ADR-0063): red CI and a later conflict with main on
    this PR are the PR loop's CIRed / Conflict items once the run is over. A branch that becomes a
    no-op only after the pre-push rebase ships as Shipped, its PR left open for a human to close.

  --- CI watch + auto-fix (harness, host-side, BEH-414) ---
  the PR loop's and the security-alerts loop's watch_ci step (`hostio.Host.WatchCI`), over the head
    they pushed; the ticket loop runs none (ADR-0063)
  zero-net-diff short-circuit (BEH-602): BEFORE the first poll, if `git diff origin/main` for the
    pushed branch is EMPTY -> there is nothing for CI to validate that main hasn't already validated,
    so do NOT watch (a no-op PR can never meaningfully go green — the PR #642 ~20-min poll-budget
    waste). Return at once, not green, naming the empty diff. Fail-safe: any git doubt reads
    NON-empty, so a flaky read falls through to the normal watch.
  docs-only short-circuit (BEH-687): BEFORE the first poll, if the pushed branch's net diff against
    origin/main touches ONLY documentation/prose paths no gate or CI job reads (root markdown, `docs/**`;
    NOT a declared skill tree such as `.claude/`, whose SKILL.md files a gate or CI job may read;
    `gitpkg.BranchDocsOnly`) -> the change cannot break CI, so polling the full job just burns the whole
    poll budget on something that can never fail it (the PR #743 waste: a one-line AGENTS.md edit died to
    the ~12-min poll timeout). PASS immediately as a trivially-mergeable green ship — still routed through
    the same greenOutcome mergeability gate as the wedged-ready pass, so a genuine base conflict is NOT
    shipped. Distinct from the zero-diff case: here the diff is REAL, it just touches nothing a gate reads.
    Fail-safe: any git doubt reads NON-docs-only, so a real code change falls through to the normal watch.
  structurally-wedged required-context short-circuit (BEH-614): a repo whose branch protection requires a
    context that only runs on `merge_group`/`refs/heads/main` (a merge-queue or main-only check) lists that
    context on the PR as `state=EXPECTED` in `gh pr checks` and NEVER schedules a run for it on the PR head,
    so it sits in the pending bucket forever. That is distinct from the zero-diff case above: here the diff
    is real and the gates are green — the PR is legitimately mergeable, it just has a required check that
    cannot run until it reaches the merge queue. The watch detects the wedge structurally (`wedgedReady`):
    the instant EVERY real gate is green and the ONLY thing left pending is one or more `EXPECTED` contexts,
    it short-circuits the poll with `ErrWedgedReadyForMergeQueue` and PASSES as "ready for the merge queue"
    (still gated on mergeability, like any green) — rather than burning the poll budget / stall window on a
    check that will never move on the PR (the PR #661 / BEH-336 ~4.5-min waste that dead-ended in a generic
    "check the PR manually" stall). Safety against a PR-open false positive: it requires at least one REAL
    gate to have gone green AND no genuinely-running (QUEUED/IN_PROGRESS, i.e. non-EXPECTED-pending) check —
    so before the real workflows settle (when contexts can momentarily be EXPECTED with nothing yet green)
    the watch keeps polling. This is structural and immediate, where the older `PollStall` no-progress window
    (BEH-602) was only a slower, generic timeout-class backstop for the same wedge.
  poll `gh pr checks feat/beh-nnn` until terminal (success/failure/cancelled), bounded by a poll budget
  no-CI-applies pass (#101): when no workflow's `paths` filter matches the diff, the PR never gets a check
    and `gh pr checks` keeps saying "no checks reported". The empty state has its own bound,
    `CI_NO_CHECKS_GRACE_MS` (3m), separate from the poll budget. If no check has ever appeared by the end of
    the grace, the poll asks `gh run list --branch <b> --commit <head>`. No run for the head SHA means no
    workflow applies, so the watch PASSES with "no CI workflow applies to this diff (no checks registered
    for <sha>)", still through the mergeability gate. It no longer waits out the budget and reports "CI
    never reached a terminal state". A registered run is a cold start, and an unreadable run list is
    doubt: both keep waiting. Once any check appears, the normal poll path owns the run.
  gh-auth/permission refusal (#466, ADR-0074): GitHub refused the poll's credentials, so the watch read
    no CI state. Two signatures, keyed off `gh pr checks` stderr:
      - 403 "Resource not accessible by …" (fine-grained PAT lacks the Checks permission) -> errChecksUnobservable
        (needs a classic repo-scoped PAT; BEH-476)
      - 401 / "Bad credentials" / "gh auth login" hint (the poll path's token is missing/stale/wrong)
        -> errChecksUnauthenticated (BEH-627)
    Either is polled once more, one interval later ("↻ GitHub refused the checks poll … — retrying it
    once"), since gh reads its credentials afresh on every call. A refusal that survives the retry ends
    the watch NOT OK with AuthFailed set: no re-run, no fix, and "✗ ci-watch-auth-failed: CI watch read
    no CI state: …" in the run log — never a ✓, never "CI did not go green". In the PR loop a run that
    pushed nothing is CIAuthFailed: void marker takes the attempt back, the worktree is kept, and the
    loop releases the claim and waits one poll; the breaker counts it (a credential fault sinks every PR).
  network-error retry (#194): a `gh pr checks` call that fails at the transport layer ("dial tcp",
    "i/o timeout", "operation timed out", "connection reset", "TLS handshake timeout", "no such host",
    gh's own offline message "error connecting to …" / "check your internet connection" (#266),
    HTTP 502/503/504, or the gh call hanging past its timeout) never reached CI -> errPollTransient. So
    does a GitHub server fault (#471, ADR-0075): an HTTP 500, or GraphQL's "Something went wrong while
    executing your query" / "couldn't respond to your request in time". A not-found PR or branch, a 404
    or a 422 stays a hard failure that stops the poll at once; there is no bare "timeout" signature,
    since gh echoes the branch name in its not-found error. The
    poll backs off one interval and polls again, like the no-checks-yet window; any answer from GitHub
    resets the count. Only 5 in a row, or a budget spent while GitHub is unreachable, ends the poll, and
    that fails SOFT: pass with "CI watch unavailable: network or server errors reaching GitHub,
    check CI manually — PR was pushed OK; last error: …", not "CI did not go green".
  pinned to the pushed head (#515, ADR-0095): before each `gh pr checks` the poll reads the PR's
    headRefOid; while GitHub still has the PR at the commit before the push, the poll keeps waiting
    and never returns that old head's checks, and the no-checks grace counts from when the PR reached
    the pushed head. An empty check list is "no checks yet", not green. After
    a fix, each check it answered must be back on the new head before a pass counts. The mergeability
    read is pinned the same way: a verdict for another head reads as UNKNOWN. AwaitHeadRun retries a
    run-list read that got no answer like the checks poll (#517); if GitHub stays unreachable, the watch
    ends Pending + Unreachable, "CI state unknown (not a red CI): …", never "CI did not go green".
  poll fault (#383): a `gh pr checks` call exec could not start at all (gh is not on the harness PATH,
    `exec: "gh": executable file not found in $PATH`) -> errGhMissing. A missing binary is permanent, so
    the poll stops at the first call with no retry, and the watch ends NOT OK with PollFault set and
    "CI watch could not run: the gh CLI is not on the harness PATH …". Any other gh failure the watch
    does not degrade past ("polling CI failed: …") is a poll fault too. The PR and security-alerts loops
    narrate a poll fault as "✗ could not poll CI (not a red CI): …", never "CI did not go green": the
    watch read no verdict.
  poll timeout (#421, ADR-0069): CI still running when the poll budget (and its adaptive extension) runs
    out is ErrPollTimeout, and the watch ends NOT OK with Pending set: the verdict is unknown, not red. The
    PR and security-alerts loops narrate "⧗ CI still pending past the poll budget (not a red CI) on <checks>",
    naming CI_POLL_BUDGET_MS and CI_POLL_MAX_BUDGET_MS for a Consumer whose CI graph takes longer. The loop daemon also refuses to start without gh on PATH (CheckAccess),
    since it opens, reads and watches every PR through it.
  if green        -> confirm mergeability against base (gh pr view --json mergeable):
                       clean              -> done
                       stale-base conflict (main moved after the push) -> auto-rebase + force-with-lease
                         re-push, await CI re-run, re-check (capped); a genuine CONTENT conflict
                         is left for a human (BEH-570)
  else (red):
    a static check's red (every failed job's log names a lint, fmt, vet or repo-guard make
      target, a step named for one, or a guard's own failure text such as the ADR collision)
      -> no re-run: narrate "CI red on a deterministic check (…) — skipping the flake re-run"
      and tell the first fix session the failure reproduces locally, not that it is a race (#538)
    one re-run of the failed checks first (flake wash); re-poll
    still red after it -> narrate "CI still red after re-running the failed checks (…)" and tell
      each fix session over that commit the check already failed twice on CI, so a sandbox
      pass is a race to fix, not a cancelled run (#397)
    while still red AND attempts < N AND within wall-clock budget:
      fetch failed-job logs (`gh run view <id> --log-failed`, host-side); each failed
        job keeps its own tail of the byte budget, and the log opens with a list of
        every failed job and how much of each was cut (#516)
      run sandboxed fix session over the worktree (diagnose + fix + LOCAL commit)
        - escape hatch (BEH-561): if all gates reproduce green and the red is a
          cancelled/superseded/flaky run (no code defect), the agent commits NOTHING
          rather than fabricating a speculative diff; the harness then adds an empty
          commit so the re-push gives CI a fresh HEAD to re-run against
      harness pushes the fix (or the empty re-trigger commit); re-poll
    on green   -> done
    on exhaust -> non-success: KEEP PR + worktree, print failing checks + logs pointer

  fetch + fast-forward origin/main

  --- retrospective: /retrospective (sandbox, 45 min cap) ---
  precondition (host-side, BEH-553): SKIP if feat/<slug> does NOT resolve to a git revision AND no implementation-*/review-*.jsonl transcript exists under logs/BEH-NNN/
    -> a retrospective with neither input could only emit a masking [] or a self-referential "no inputs" finding; skip before paying the cap. One real input (a failed slice has transcripts but maybe no branch) is enough to run.
  run: claude -p "/retrospective for BEH-NNN. Read every transcript under logs/BEH-NNN/ + the diff. Append harness/environment findings to /findings/out.json (ALWAYS write the file, even as []; write it EARLY and update as you go so a late OOM/kill can't lose it). Touch no code, no Linear."
  retro OK <=> /findings/out.json EXISTS          // absent & not killed => never ran; absent after a 137 kill => killed-before-write, retry
  collectFindings(/findings/out.json) -> harness files one Linear issue per finding (or none, for [])
  if not OK -> log + Linear breadcrumb comment + KEEP worktree + record failure

  if review OK -> git worktree remove <worktree-path>   // branch pushed + PR captures everything

  // The run's one Disposition (stages.Disposition) decides everything below: the three
  // stage results fold into exactly one of Shipped / RecommendClose / CapAborted /
  // PreflightAborted / NoPR, in that precedence — a stage that reached a verdict (shipped,
  // or "this branch is a no-op") outranks a later stage's environmental abort. An interrupted
  // implementation or review makes the run Interrupted; an interrupted retrospective is left
  // out of the fold, so the earlier stages' verdict stands (ADR-0030). An implementation that
  // held its ticket on a red base makes the run BaseRed; review and retrospective don't run (ADR-0036).
  // An implementation whose session found the ticket already resolved on main makes the run
  // ResolvedOnMain; review doesn't run, the retrospective does, and the slice exits 0 (ADR-0052).
  // An implementation that skipped the ticket because a commit on main names it makes the run
  // AlreadyOnMain; review and retrospective don't run, and the slice exits 0 (ADR-0056).
  // An implementation that skipped an umbrella whose every sub-issue is done makes the run
  // ChildrenResolved, ending the slice the same way (ADR-0087).

  // SPENDING-CAP ABORT is a control-flow signal, NOT a ticket failure (see invariant below).
  // Any stage aborted by an external Anthropic spending cap, with nothing shipped:
  if Disposition == CapAborted:
    release ticket -> Todo            // no progress was made; don't strand it In Progress
    comment on ticket: cap-abort, auto-resumes after the cap resets (breadcrumb, BEH-590)
    do NOT touch the breaker counter  // not the diff's fault; breaker stays blind to it by design
    long backoff sleep (interruptible by STOP, same as idle; default ~30–60 min)
    continue                          // auto-resume: re-poll after the cap window resets

  // DOCKER-PREFLIGHT ABORT is likewise environmental, NOT a ticket failure: the host
  // couldn't launch a sandbox (full disk / daemon down / image won't build) BEFORE any work began.
  if Disposition == PreflightAborted:
    // ticket was already released -> Todo by the impl stage, through the run's lease (ADR-0003);
    // the PR loop's Pipeline already voided the attempt it recorded on the PR (#232)
    record ticket-released with the preflight error in detail
    reclaim disk (incl. the Docker prune) // the usual cause — clear the floor for the retry
    backoff sleep (interruptible by STOP; pollInterval, doubling per abort in a row up to 16×)   // don't rebuild a broken image every poll
    do NOT touch the breaker counter  // breaker stays blind; otherwise 3 identical ~2s preflight failures trip it in seconds
    continue

  // BASE RED (ADR-0036): the base the worktree was cut from already fails a Gate, so the
  // implementation stage gated it after post_create, held the ticket, and launched no session.
  // The verdict is recorded per base SHA, so every other ticket on that base is held at no gate cost.
  if Disposition == BaseRed:
    // ticket was already released -> Todo and its untouched worktree + branch discarded by the impl stage
    remember the held base SHA + when its red verdict expires   // the next polls idle on it (ADR-0039)
    short backoff sleep (interruptible by STOP; = pollInterval)
    do NOT touch the breaker counter  // main's state, shared by every ticket on it
    continue

  // INTERRUPTED (ADR-0030): a stop signal killed a session from outside (exit 128+N) — the
  // run was cut short, not broken. The pipeline already skipped verification and the
  // retrospective; the loop leaves the ticket exactly where it stopped.
  // RUN-LIVE (ADR-0061): another live run holds the ticket's run lock, so this run took no
  // Stage. The claim is the live run's; selection already passes over the ticket.
  if Disposition == RunLive:
    do NOT release, comment, recover or count it as an attempt
    do NOT touch the breaker counter
    continue                                         // no backoff: the next poll selects past it

  if Disposition == Interrupted:
    do NOT release, comment, or complete host-side   // the claim + worktree are the next run's;
                                                     // the stale-claim reaper returns an unresumed claim
    do NOT touch the breaker counter
    short backoff sleep (interruptible by STOP; = pollInterval)
    continue

  fetch + fast-forward origin/main

  // COMPLETE-COMMITTED-FIX (BEH-713): a no-PR run is not always a failure. The branch may
  // already carry a committed, gate-green fix that was never pushed — the recovered-checkpoint
  // / verify-only state where the cold review couldn't emit its verdict, so the review stage
  // never pushed. Releasing it just re-grabs it to the same no-verdict conclusion forever (the
  // BEH-649 infinite Todo↔In-Progress bounce). So BEFORE the release below, try to FINISH it
  // host-side: if the worktree is clean and the branch has a non-empty diff vs origin/main with
  // no open PR, rebase + push (force-with-lease; the remote may hold an older checkpoint tip) +
  // open the PR. Opening a PR is safe recovery, not a merge — CI + human review still gate it.
  // A completion that ships folds in as a Shipped disposition (breaker resets, no release); anything
  // that can't complete (conflict, empty-after-rebase, push/PR failure, or nothing to recover)
  // falls through to the normal release so a later run re-grabs — never worse than no attempt.
  // A completion that ships also reaps the worktree (#184): the slice's retrospective kept it
  // only for this recovery, and none follows, so left checked out it would hold the branch
  // against pr-doctor for as long as the ticket stays In Progress.
  // The recovery lands only a tip the review stage CLEARED (#230, ADR-0042). The review records
  // its push gate in the ticket's log dir: the HEAD its host Gate re-run covered, that re-run's
  // exit and failing Gate, and the verdict. If no recorded Gate re-run covers the tip, there is
  // nothing to finish and the ticket is released. If the review refused the tip (a blocked
  // verdict or a red Gate), the run becomes NeedsHuman.
  if Disposition == NoPR and there IS a committed-but-unpushed fix:
    if the recorded push gate covers its tip and is blocked or red:
      the run becomes NeedsHuman (nothing pushed, worktree kept)
    else if it covers its tip with green Gates and no blocked verdict:
      complete it host-side (rebase + push + PR); on success reap the worktree and the run becomes Shipped

  // RELEASE-ON-NO-PR (BEH-590): any non-cap run that did NOT reach a pushed PR — OOM,
  // sandbox crash, a review stage that died before pushing, an empty-diff verification
  // failure — left the ticket claimed In Progress with nothing to show. The dispatch
  // claimed it on select, so undo the claim or the board reads "in flight" forever and
  // the dispatch guard never re-grabs it. A shipped PR is the success signal and is
  // never released, even on a non-zero exit (a PR loop's CI red after the auto-fix budget).
  // RECOMMEND-CLOSE (BEH-603) is the one no-PR mode that is NOT released to Todo: the branch
  // makes zero net change, so re-grabbing it would re-run the whole pipeline to the same
  // "nothing to ship" conclusion forever. CLOSE it — move it to Canceled (BEH-682) — so it
  // leaves the selection AND reaper pools for good; keeping it merely In Progress was defeated
  // by the reaper releasing it back to Todo past the claim TTL.
  if Disposition == RecommendClose:
    close ticket -> Canceled  // terminal; superseded/duplicate. Falls back to keeping In Progress
                              // if no closer is wired or the close fails (best-effort, never fatal)
    comment on ticket: empty diff, closed as duplicate/superseded (breadcrumb, BEH-682)
  else if Disposition == NeedsHuman:
    label ticket blocked              // selection screens it out until a person removes the label
    comment on ticket: the refusal's reason (breadcrumb, #230) // the claim is KEPT, never released
  else if Disposition == ResolvedOnMain:
    label ticket blocked              // not closed on the session's word; a human confirms
    comment on ticket: the fixing commit + the session's reason, please close (#329) // claim KEPT
  else if Disposition == AlreadyOnMain:
    label ticket blocked              // a key in a commit subject is not proof; a human confirms
    comment on ticket: the commit naming it, please close (#331) // claim KEPT, never released
  else if Disposition == ChildrenResolved:
    label ticket blocked              // the children are done; a human confirms the umbrella is
    comment on ticket: the done sub-issues, please close (#498) // claim KEPT, never released
  else if Disposition == NoPR:
    release ticket -> Todo            // don't strand it In Progress; a later run re-grabs it
    comment on ticket: run produced no PR, released to Todo (breadcrumb, BEH-590)

  // breaker signal = the run's Disposition, NOT the pipeline exit code
  if Disposition == Shipped    -> reset consecutive-failure counter to 0
  else if Disposition in {CapAborted, PreflightAborted, RecommendClose, Interrupted, BaseRed, CheckoutBlocked, ResolvedOnMain, AlreadyOnMain, ChildrenResolved} -> neutral (neither increment nor reset)
  else /* NoPR, NeedsHuman, CIAuthFailed */  -> increment consecutive-failure counter
  // a retrospective-only failure (PR shipped) and a CI-red-after-budget (a reviewable PR
  // exists) do NOT count as failures; only "never produced a PR" does.
  // a recommend-close (BEH-603) is a correct terminal no-op — neutral, like a cap abort.
  // a Docker-preflight abort (full disk / daemon down / image won't build, before any work) is environmental — neutral, like a cap abort.
  // an idle/empty-queue tick is neutral — it neither increments nor resets.
  if 3 consecutive ticket failures -> exit + loud report (circuit breaker)
```

## The PR loop

`agent-harness loop pr-doctor` (ADR-0019) is the same daemon over a second Source
and Pipeline (`internal/prloop`). It fixes open PRs that went red or conflicting
after their review stage finished. The sketch below is the built-in loop's Steps;
§Declared loops covers what config can change.

```
poll (Source github_prs, read-only judgement — also what --dry-run prints):
  for each open PR:
    skip fork | base != main | labelled blocked | held (in-progress label)
    scope opted_in (or a source.label) only:                                // default scope all: every PR
      skip unless head on <branch_prefix>/  OR  labelled source.label | PR_LOOP_LABEL
    skip if the ticket loop holds the branch (an In Progress ticket's slug  // lease keyed on the branch
      whose run is live, holding locks/runs/<slug>.lock: once the run
      ends its red CI is this loop's: the ticket loop watches none, ADR-0043, ADR-0063)
    a worktree other than pr-<n>'s has the branch checked out:             // git refuses it, #192
      no live run in it (its own locks/runs/<slug>.lock free, #384), clean, and origin's
        head contains its HEAD -> remove it (Next, every poll; narrated)  // #231
      else skip with the reason, once per reason in the stream (item-skipped); no attempt spent
    kind = conflict if mergeable=CONFLICTING/DIRTY, else ci if a check is red, else skip
    skip if source.when leaves the kind out
    conflict on a dependabot/* branch -> comment `@dependabot rebase` once per head  // #439
      (marker sha=<head>), no lease, no session, no attempt; asked already -> skip
    attempts since the last hand-off >= source.max_attempts | PR_LOOP_MAX_ATTEMPTS
      -> comment what was tried + label blocked (once), skip
    a marker for (head sha, kind) = an attempt that pushed nothing -> work it again  // #167
  first workable PR: add in-progress label (the lease), post the attempt marker

pipeline (one PR, worktree .claude/worktrees/pr-<n> on the PR's head branch):
  preflight; fetch main; fetch the branch, worktree add -B at origin's tip
    local tip a recovery checkpoint on origin's tip -> worktree add on it instead  // #246
      (the sessions' prompts name it as unverified prior work)
    git refuses on local state (dirty/locked worktree, branch held) -> CheckoutBlocked:  // #247
      void marker takes the attempt back, label blocked + comment naming the worktree and git's error
  origin's tip != the polled sha -> stop (the next poll sees the new head)
  post_create (warn-only; 127/126 stops)
  "all gates" below skips a gate whose skip_when_only globs match every path   // #221, ADR-0049
    of the diff against origin/main (logged; CI must still pass before merge)
  conflict, harness branch: replay onto origin/main host-side first   // #403
    no unmerged paths -> renumber a clashing ADR -> all gates -> push --force-with-lease, no session
    unmerged paths -> abort; the session below is told them
  conflict: RebaseFix session            // internal/fix, shared with review
    harness branch: replay onto origin/main;  human branch: merge origin/main in
    a lockfile conflicted -> the session takes one side whole, not a hand-merge  // #514, ADR-0086
  every re-gate of a resolution (session, host replay, saved): a lockfile conflicted
    or changed since the provisioned tip -> post_create again (prep-resolution);
    it fails or dirties the tree -> nothing pushed; a new resolution is not saved
    verify.RebaseResolution -> all gates -> push --force-with-lease | push
    pushed replay whose session reported overlaps with main -> upsert the PR      // #344, ADR-0050
      description's `## Overlap with main` section
    a gate red over the resolution: is origin/main red on that gate by itself?  // #250, ADR-0048
      the base verdict record (shared with the ticket loop) answers, or gate origin/main
      alone in .claude/worktrees/pr-<n>.base (red confirmed by a re-run)
      a gate scoped by the diff against origin/main runs its base_command over   // #448, ADR-0072
        the branch's paths there; no base_command, or 0 tests ran -> inconclusive
      yes -> BaseRed: nothing pushed, void marker takes the attempt back, the loop
        holds on that base (ADR-0039); the run that recorded the red files base-gates-red
    resolved but the gates red -> save the tip as refs/harness/resolved/pr-<n>/<head>  // #252
      the next run at <head>, origin/main still in that tip -> re-gate + push it, no session
      origin/main moved past it -> replay its commits onto origin/main host-side  // #479, ADR-0077
        (merge origin/main into it on a human's branch) -> all gates -> push, no session
        git stops on the replay -> back to <head>; the session is told it as a prior resolution
      pushed -> drop it;  each conflict run logs whether one was found and what became of it
  both kinds: ci.WatchAndFix to a terminal verdict
    red check: flake re-run, then CIFix session over the failing logs
    -> committed fix -> all gates -> push (append-only)
    no code change (only the empty re-trigger commit) -> no branch gate        // #396
    origin/main not in the branch: refetch it, then all gates again over a     // #259
      detached trial merge (.claude/worktrees/pr-<n>.merge, removed after)
      conflicts -> refuse;  red -> refuse without a push, and the next CIFix
      attempt gets that gate's output as its logs (ci.ErrFixRefused)
      the same tree already gated green merged with the same origin/main -> skip  // #396
    a red gate with an infrastructure signature, or red only in files the fix
      did not touch, is re-run once before it refuses the fix (#167); a kill
      waits 30s before its re-run, and a re-run with an infrastructure
      signature too is infra, not a test failure (#472)
    a gate killed on its run and its re-run is inconclusive, not red: the      // #499, ADR-0084
      gates after it run; none red -> push, run log + PR comment name the gate
    a gate red twice with another infra cause over the fix, branch or merged  // #500, ADR-0092
      -> hold: the watch ends, save HEAD as refs/harness/pending-fix/pr-<n>/<head>,
      Result.InfraGate -> the Source skips the PR at <head> for InfraCooldown (30m)
      the next run at <head>, no checkpoint -> re-gate the saved fix, no watch/session:
        green -> push, drop it, Shipped;  killed again -> keep it, back off again;
        red for real -> drop it, back to <head>, watch CI as usual
    a human branch is never reactively rebased (CIWatch.KeepHistory)
    CI still pending past the poll budget -> ci.Outcome.Pending, unknown not red:  // #421, ADR-0069
      narrate "⧗ CI still pending past the poll budget (not a red CI) on <checks> after <d> of polling
        (CI_POLL_BUDGET_MS=<d>, CI_POLL_MAX_BUDGET_MS=<d>)"  // the budget it used, #424
      a fix was pushed -> Shipped;  nothing pushed -> CIPending: void marker takes the
      attempt back, breaker-neutral, and the next poll re-checks that commit's CI
      (pending or green -> skip; red -> work it) before it launches a session
    GitHub refused the checks poll (401/403) on the poll and its one retry ->  // #466, ADR-0074
      ci.Outcome.AuthFailed: narrate "✗ ci-watch-auth-failed: …"; a fix was pushed -> Shipped;
      nothing pushed -> CIAuthFailed: void marker takes the attempt back, the worktree is
      kept, the loop releases the claim, waits one poll and counts it toward the breaker
  retrospective over the run's transcripts (if a session ran) -> route findings
  uncommitted work left in the worktree -> local recovery checkpoint commit, not pushed  // #246
    the commit fails -> label blocked + comment naming the worktree, this run
  remove the in-progress label; remove the worktree if clean
    the last attempt of the budget, PR still failing at its head -> hand off now
```

It writes its own stream (`logs/loops/pr-doctor/loop.jsonl`, per-PR logs under
`logs/loops/pr-doctor/pr-<n>/`) and has its own sentinel (`STOP-pr-doctor`), so it
runs beside the ticket loop. A push is **Shipped** for the breaker, as a ticket's PR
is; nothing pushed is **NoPR**, except a checkout git refused on local state, which
is **CheckoutBlocked**, and CI still pending past the poll budget, which is
**CIPending** (ADR-0069); both are breaker-neutral. A checks poll GitHub refused,
with nothing pushed, is **CIAuthFailed** (ADR-0074), which the breaker counts. The reaper releases an `in-progress` label older
than the claim TTL (timed by its attempt marker): the reaper runs only between
this daemon's own items, so one PR loop per checkout. A held PR with no attempt
marker is not its claim (a human's label, or another loop's hold), so the reaper
leaves it alone (#196).

## Declared loops

`agent-harness loop <name>` runs one loop; `--list` names them and `--dry-run`
prints one as it resolved (ADR-0019 step c). The two above are built in
(`config.BuiltInLoops`); `[[loops]]` in `config.toml` replaces one by name or adds
another:

```
loop     = name + source{kind, params} + steps[] + limits
source   : tracker | github_prs{label, when[conflicting, ci_failing], max_attempts}
steps    : tracker    -> implement, review, [retro]   (a listed watch_ci is ignored, ADR-0063)
           github_prs -> checkout_pr, fix, gates, push_existing, [watch_ci], [retro]
limits   : poll_interval cap_backoff claim_ttl max_runtime max_consecutive_failures max_items
           (each overrides its LOOP_* knob for this loop; unset keeps the knob)
```

Every Step is Go code with its own ground-truth check, so config picks, orders and
parameterises Steps and supplies prompt bodies (a step's `prompt`, relative to
`.agent-harness/`), but cannot add one that runs a shell command or an unchecked
agent. `config.LoadProject` validates the lot with every problem at once, each at
its `config.toml:line:column` (`config/positions.go` re-walks the file with
go-toml's own parser to place them): unknown source or step, a step on the wrong
Source, a step before what it needs (`push_existing` after `gates`, `watch_ci`
after `push_existing` or `open_pr`, `retro` last), a missing required step, `ci_failing`
without `watch_ci`, and an unreadable or blank prompt file.

A `tracker` loop watches no CI (ADR-0063, superseding ADR-0031's optional step):
the review stage returns **Shipped** as soon as the PR is open, the retrospective
and the worktree reap run at once, and a check that goes red later is
`pr-doctor`'s, so a Consumer runs `pr-doctor` beside the ticket loop or leaves red
CI to a human. A `[[loops]]` entry with a `tracker` Source that still lists
`watch_ci` loads with the step dropped (`config.Loop.Ignored`); `loop --dry-run`
prints it as ignored and `doctor` warns on it (`ticket loop CI`).

Each loop has its own sentinel (`.agent-harness/STOP-<name>`; the plain `STOP`
stops them all, and a starting loop clears both) and its own logs dir: `logs/`
for `tickets`, as before, and `logs/loops/<name>/` for every other loop.

## Loop instances

The ticket loop can run as several daemons against one checkout
([ADR-0024](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0024-several-instances-of-the-ticket-loop-share-a-claim-lock-and-gate-slots.md)):
`agent-harness start --instance <id>` (or `loop --instance <id>` in the
foreground). An **instance** is one of them; the one with no id is the default.

```
instance <id> : loop-<id>.pid, loop-<id>.log, STOP-<id>, logs/instances/<id>/
default       : loop.pid,      loop.log,      STOP-tickets, logs/
shared        : STOP (every loop), STOP-tickets (every instance), locks/claim.lock, locks/gate-N.lock
```

- **The claim is exclusive.** `pipeline.ResolveNext` claims through
  `lease.Claim`: under `locks/claim.lock` (a `flock`, so a dead daemon's lock dies
  with it) the selected ticket is re-read with the Tracker port's `StillReady`
  and moved In Progress only if it is still unclaimed. Linear reads the issue's
  state type, GitHub the issue's ready/in-progress labels, Jira whether the claim
  transition still leads somewhere new. A lost claim claims nothing, releases
  nothing, and selects again; a queue that keeps offering only lost tickets (an
  index that has not caught up) is an empty poll. Two instances therefore never
  hold one Key, and so never one branch.
- **Gates are bounded.** `fix.Env.Gates`, the one place every gate set runs,
  takes one of `GATE_CONCURRENCY` slots (`hostlock.Slots`, lock files under
  `locks/` or `GATE_LOCK_DIR`) for the whole set and narrates a wait. Default 1;
  `0` is unbounded. Only the gate step waits: an instance implements and reviews
  while another gates.
- **Stop control.** An instance stops on its own `STOP-<id>`, on `STOP-tickets`
  and on `STOP`. At startup it clears its own sentinel always, and the shared ones
  only when no other daemon's pidfile names a live process: a running instance
  may not have reached the checkpoint where it sees a STOP meant for it.
- **The reaper is safe across instances.** It reaps only a claim past the TTL with
  no pushed branch, no linked PR and no live run: a working instance holds the
  ticket's run lock for as long as it runs, however long the host sleeps (#366).
- **One run per ticket.** Every run of a ticket takes its run lock first
  (`loophost.HoldRun`), and one that cannot take it runs nothing: it narrates
  why, its Disposition is **RunLive**, and the loop leaves the claim to the live
  run, counts no attempt and no failure, and moves on. Selection passes over a
  ready ticket whose run lock is held, and a Stage's recovery checkpoint does not
  commit a worktree whose run lock another run holds (ADR-0061). A PR-loop or
  security-alerts run holds the run lock for its item's key the same way, from
  checkout to cleanup with its retrospective included, so the merged-worktree
  prune leaves its worktree once the PR it pushed merges (#416, ADR-0068).
  A PR-loop run also `git worktree lock`s its worktree from checkout until its
  last session, the retrospective, has exited, so a remover that never reads the
  run lock is refused too; the next run, or the prune, lifts a killed run's lock
  (#478, ADR-0076). A security-alerts run does the same from its branch cut, and
  a ticket run from when implementation provisions the worktree: it lifts the
  lock before each of its own removals and on every return, so a worktree it
  keeps is left unlocked (#481).
- **The viewer.** `watch --instance <id>` follows one instance (its stream,
  pidfile and sentinel); `watch --all` follows every instance in the plain view,
  each line labeled `[<id>]`.

## Key invariants & decisions

- **One ticket per daemon.** A daemon works one ticket at a time. Worktrees give
  *workspace* isolation (each ticket on its own branch/dir, `main` stays clean),
  and several loop instances may run against one checkout (§Loop instances): the
  claim lock makes selection exclusive, and the gate slots bound the host load.
  Parallelism *inside* one daemon is out of scope.
- **Real-path bind mount — see [ADR-0002](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0002-harness-owns-remote-io.md).**
  The whole herd checkout (incl. `.git` and `.claude/worktrees/`) is bind-mounted
  into every container at **its own real host path** (`$PROJECT_PATH:$PROJECT_PATH`,
  `-w $PROJECT_PATH`), not a synthetic `/workspace/herd`. A worktree's `.git` pointer
  is an absolute path, so mounting at the real path makes it resolve **identically
  in every container and on the host** — a human can `cd .claude/worktrees/beh-nnn
  && git diff` to inspect live work. (The path is still fixed *per machine*, so
  the cross-container invariant the worktree contract relies on still holds.)
- **A ticket's session starts in its worktree — see [ADR-0046](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0046-a-tickets-session-starts-in-its-worktree.md).**
  Every session over a worktree (implementation, review, retrospective, the PR
  loop's fixes, SecurityFix) runs with `-w <worktree>`, as the gates do, so Claude
  Code loads `.claude/skills/`, `.claude/settings.json` and CLAUDE.md from the
  branch the harness cut from origin/main, not from the host checkout, which the
  harness never updates (#245). The envelope names the worktree and the log dir by
  absolute path. A session left in the checkout (triage, or a worktree gone from
  disk) narrates a warning when the checkout's `.claude/` differs from origin/main,
  and `doctor` reports the same drift.
- **Harness picks the ticket; the skill is told which.** Neither skill selects a
  ticket. The harness queries Linear and passes the explicit `BEH-NNN` into the
  `/tdd` prompt.
- **Deterministic slug.** The harness dictates the worktree slug (`beh-nnn`) so
  the path is known without parsing model output: `…/.claude/worktrees/beh-nnn`
  on `feat/beh-nnn`.
- **Success is ground-truth, never self-report.** Per tool: *implementation* = a
  real commit ahead of merge-base **that shares a common ancestor with `main`** — a
  *disjoint* history (empty merge-base, e.g. the 963-commits-ahead
  [BEH-355](https://linear.app/beherd/issue/BEH-355) branch) is a suspect ground
  truth, not a healthy handoff, and fails the gate
  ([BEH-597](https://linear.app/beherd/issue/BEH-597)); *review* = the harness's **own** re-run of the
  gates is green over a clean worktree **and** the review session emitted its
  seven-lens verdict (all three are the push gate — no branch reaches a PR on the
  agent's say-so); *retrospective* = `/findings/out.json` exists on disk (an empty
  `[]` is a valid "ran, found nothing"; an *absent* file means the step never ran
  and is a failure). The agent's own "I'm done" is logged but never authoritative.
  One external hazard would otherwise break this contract
  ([BEH-568](https://linear.app/beherd/issue/BEH-568)): an **external Anthropic
  spending-cap abort** ([BEH-494](https://linear.app/beherd/issue/BEH-494)) —
  distinct from the harness's own time/spend caps. It can strike at session *start*
  (replacing the first assistant turn with a synthetic "Spending cap reached"
  message) or *mid-session* after the skill wrote its up-front default `[]` (the
  BEH-536 incremental write), so a dropbox can be present alongside it yet only ever
  be a stale prior-run file or that early `[]` — never proof a genuine analysis turn
  ran. Trusting it would mask the abort into a false "ran, found nothing" success and
  skip the retry-after-reset. The harness defends in depth, keying off both signals
  (the `is_error` cap result **and** the `model:"<synthetic>"` turn, not the exit
  code alone), and ahead of either wording the stream's structured signals — a
  `rate_limit_event` with status `rejected`, or a synthetic turn with error
  `rate_limit` — so a new CLI wording ("You've hit your session limit") still reads
  as the cap (#407, ADR-0067): the retrospective stage drops the empty default dropbox at the source
  so the *absent* = never-ran contract holds, and `verify.Retrospective` gives the
  cap-abort signal precedence over a *present* `out.json` so the abort wins even if
  that on-disk clear didn't. Either way the run routes to ↻ retry-after-reset; any
  real findings written before the cap fired are preserved and still filed.
- **A review with no verdict fails the push closed ([BEH-569](https://linear.app/beherd/issue/BEH-569)).**
  The host-side gate re-run authorises the push, but a green gate only proves the
  diff compiles — it is **not** a review. A review session killed before it emitted
  its `## Review:` verdict (a spending-cap abort [BEH-494], an OOM [BEH-525]) leaves
  the diff with **zero** qualitative review, yet its gate re-run still runs green
  against the committed handoff. Substituting that mechanical gate for the review and
  pushing would open a PR nobody reviewed while reporting "clear to push" — a silent
  single point of failure. So `verify.Review` gates the push on whether the verdict
  was emitted (which it also reports separately, as `ReviewComplete`) **in addition
  to** green gates + a clean worktree: a verdict-absent review is fail-closed — no push, no PR,
  worktree kept so a resumed review can finish before the branch ever ships. The
  BEH-494 retry-after-reset note already fired for the *session*; this is what makes
  the *pipeline* honour it instead of pushing past it.
- **A review that ran but is *blocked* on an unresolved finding fails the push closed ([BEH-580](https://linear.app/beherd/issue/BEH-580)).**
  The companion case to BEH-569: there the review never ran; here it ran, found a real
  Blocker/Important finding, and was structurally unable to act on it. The
  `/review-worktree` skill was written for a human-in-the-loop — it asked "apply the
  fixes? (a)/(b)?" and waited. In the autonomous pipeline (ADR-0002) there is no
  approver, so the review emitted its `## Review:` verdict with the finding still open
  and the harness — reading the verdict as the green "review ran" signal — pushed the
  PR anyway, shipping the unaddressed finding (the BEH-439 leak). The fix is two-sided:
  the skill now **self-resolves** under the harness (apply a safe fix, or
  accept-and-document a deliberate change) and, only for a finding it genuinely cannot
  resolve, declares `Disposition: blocked` in the verdict instead of asking; and
  `verify.Review` gates the push on `ReviewBlocked` (surfaced by `stream.IsReviewBlocked`)
  **in addition to** the BEH-569 conditions — a blocked verdict is fail-closed, keeping
  the worktree for a human decision rather than opening a PR on an unresolved finding.
  The Disposition line is read through list/quote markers and markdown emphasis, so a
  bold `**Disposition:** blocked` still blocks, and `IsReviewBlocked` and
  `ReviewDisposition` share that one per-line parse (#304). Only the verdict's
  terminal Disposition line decides the block, so a finding that quotes
  `Disposition: blocked` while it discusses the format can't hold back a clear verdict.
  A blocked line above a clear terminal one is logged as a self-contradicting
  verdict instead (#308).
- **A usage-policy refusal is retryable, not fatal ([BEH-389](https://linear.app/beherd/issue/BEH-389)).**
  Claude Code's "unable to respond … violate our Usage Policy" refusal is a known
  intermittent false-positive on long agentic sessions; it returns a terminal
  `is_error` result that would otherwise sink an on-scope run. Because the diff
  survives on disk (the real-path bind mount), *implementation* retries the tdd
  session once on the same ticket when a refusal left no handoff commit, and on a
  final failure captures any uncommitted worktree work as a **harness recovery
  checkpoint commit** ([BEH-479](https://linear.app/beherd/issue/BEH-479)) so a
  finished-but-uncommitted diff (the wall-clock cap firing mid-verification, a
  refusal, a crash) is a `git log` away on `feat/beh-nnn` rather than a bare
  worktree needing manual rescue. The checkpoint does **not** flip the verdict —
  the run still fails and its subject (`checkpoint(harness): …`) loudly marks it
  unverified so a reviewer never mistakes it for a real handoff. A session whose
  handoff passes but that left work uncommitted (cut off between a slice's green
  and its commit) gets the same checkpoint, and the review over a branch whose tip
  is a checkpoint is told its commit and paths, to review them as unhanded-off work
  and write their handoff (#431,
  [ADR-0071](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0071-a-handoff-that-left-work-uncommitted-reaches-review-as-a-named-checkpoint.md)). To keep refusals rare, every
  session is pinned to an exact Opus snapshot (`claude-opus-5-5`), not the floating
  `opus` alias that once resolved to a stale, refusal-prone Opus 4.1. `HARNESS_MODEL`
  moves every stage at once; `TDD_MODEL`, `REVIEW_MODEL` and `RETROSPECTIVE_MODEL`
  override one stage each.
  The **review** stage applies the same safety net ([BEH-559](https://linear.app/beherd/issue/BEH-559)):
  a review session killed mid-edit by a spending cap would otherwise lose its
  in-progress nit fixes on resume — the worktree is re-derived from the committed
  tip — so the resumed review re-judges the original diff and can flip its verdict on
  the very line review-1 had started fixing. Checkpoint-committing the started edits
  (subject names the *review* session) keeps them on `feat/beh-nnn` and visible in the
  resuming review's merge-base diff. As in implementation, the checkpoint is done
  *after* the push decision and never authorises a push: an unverified, half-applied
  fix is preserved, never shipped.
- **A transient sandbox failure is retried, not charged to the ticket ([BEH-542](https://linear.app/beherd/issue/BEH-542)).**
  Two environmental failures look like a session result but aren't the diff's fault:
  a **137 OOM-kill** under host memory pressure, and a **transient exit-125 launch
  failure**. Two exit-125 signatures count as transient engine wedges, not the
  diff's fault: docker's overlay2 store gone read-only (`… read-only file system`)
  when the host disk/IO wedges momentarily ([BEH-542](https://linear.app/beherd/issue/BEH-542)),
  and the container vanishing mid-run under memory pressure so docker's wait stream
  hits EOF (`error waiting for container: unexpected EOF`) — the same OOM class as
  the 137 kill, but it took out the whole container rather than one command, so
  docker reports it as an exit-125 launch failure with no recovery turn left to the
  agent ([BEH-547](https://linear.app/beherd/issue/BEH-547)/[BEH-550](https://linear.app/beherd/issue/BEH-550) —
  a session was killed ~90s in by exactly this, costing the whole ticket with no
  handoff). The EOF match is anchored on "waiting for container" so a bare
  `unexpected EOF` from a config/parse fault never trips it. `session.Outcome.Retryable`
  folds these and the 137 into one predicate (`sandbox.IsRetryableStartFailure`), and
  `session.RetryTransient` (formerly `RetryOnOOMKill`) retries them with a backoff.
  *implementation* wraps its launch in it, so a crash at the
  worktree-creation step — the session's first and heaviest host I/O — recovers on a
  bare retry (a fresh `--name`, the same create prompt: the wedged container's `--rm`
  teardown may have left the name taken, and a creation-time 125 left no worktree to
  resume). A *genuine* 125 (daemon down, image missing, bad flag, or a bare
  `unexpected EOF` from a config/parse fault) stays terminal.
- **A first-stage crash that leaves no worktree is re-attempted once, then releases the claim ([BEH-543](https://linear.app/beherd/issue/BEH-543)).**
  When implementation fails with **no worktree ever created** (the transient retries
  above exhausted, or a kill before any work) there is nothing to salvage. The stage
  flags this outcome `Retryable` (`retryableEnvCrash` — no worktree *and* not a
  spending-cap abort) on its `Result`, and the **pipeline re-attempts the whole
  implementation stage once** before giving up: such a crash strikes at the
  worktree-creation step's heavy host I/O and is usually transient, so a fresh attempt
  may get further. A genuine run-to-completion empty diff is *not* `Retryable` and is
  never re-attempted. The re-attempt is bounded to one extra try so a persistently
  sick host (e.g. a full disk) can't spin the slice. Whether or not the re-attempt is
  taken, the no-worktree branch still releases the claim back to **Todo**
  (`linear.ReleaseToTodo`) so a later run re-grabs it instead of leaving the ticket
  stranded *In Progress* — the one deliberate exception to "failure never mutates
  Linear state" below, safe precisely because there's no partial state. (A worktree
  that *does* exist is kept + checkpoint-committed, never released or re-attempted.)
- **A full host disk fails fast as a precondition, and degrades to a warning where it can't ([BEH-540](https://linear.app/beherd/issue/BEH-540)).**
  Host disk exhaustion is the root cause behind two otherwise-baffling signatures —
  a **mid-session exit-125 with `driver "overlay2" failed to remove root filesystem:
  unlinkat …: read-only file system`** (the daemon's overlay2 store goes read-only
  under disk/IO pressure; *not* a Docker config bug) and a **findings-dir `mkdir …:
  no space left on device` (ENOSPC)**. Two guards, prevention then graceful-degrade:
  - **Prevention (the precondition):** `sandbox.Preflight` checks free space on the
    checkout volume *first*, before any `docker` call, and refuses to launch below
    `MinFreeDiskBytes` (5 GiB — well above new-worktree.sh's 2 GiB *warning*, which
    proved too low: BEH-540's session was warned at 1282 MiB free and ran and died
    anyway). The error names the free space, the path, and the reclaim steps (`pnpm
    store prune`, `scripts/prune-merged-worktrees.sh`), so the disk is caught *before*
    the ticket is claimed rather than as an opaque exit-125 overlay2 teardown after.
    A statfs error is non-fatal — an unreadable probe doesn't block a launch.
    The loop also reclaims *proactively* one tier above this floor: a between-ticket
    `statfs` runs `prune-merged-worktrees.sh` when free space dips below a soft
    `DiskReclaimThreshold` (~8 GiB), so the daemon self-heals merged-worktree creep
    *before* the preflight ever has to refuse a launch ([ADR-0027](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0027-loop-reclaims-disk-by-pruning-merged-worktrees.md)).
  - **Graceful-degrade (where prevention can't reach):** a findings-dir `mkdir` that
    still races to ENOSPC is recognised (`isDiskFull`) and logged as a clear,
    actionable warning rather than a hard pipeline error that masquerades as a stage
    crash and forces a manual re-run.
  An exit-125 whose reason *is* the read-only-fs signature is also retried as transient
  (BEH-542 above); the precondition is the cheaper front-line defence that stops the
  session ever starting on a doomed disk.
- **The harness owns all remote I/O — Linear ([ADR-0001](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0001-harness-owns-linear-integration.md))
  *and* git push / PR ([ADR-0002](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0002-harness-owns-remote-io.md)).** Agents
  commit only into the local shared `.git`; the harness pushes (via the main
  checkout) and opens the PR host-side. The **only** secret in the container is
  the Claude credential (`ANTHROPIC_API_KEY` *or* `CLAUDE_CODE_OAUTH_TOKEN`). No
  `GH_TOKEN`, no Linear. The sandbox is not air-gapped: it reaches the package
  registry, as `post_create` does, but no remote the harness owns.
- **Failure never mutates Linear state and never deletes a worktree** — with one
  narrow exception: an implementation crash that left **no worktree at all** releases
  the claim back to Todo (BEH-543 above), because there is no recoverable artifact to
  protect. Otherwise it logs, drops a Linear breadcrumb comment, and continues;
  worktrees are the recoverable artifact and are never deleted on failure.
- **Pull `origin/main` at startup and after every session.**
- **Say when the harness runs on its own repo with a stale binary.** When the
  Consumer checkout's `go.mod` names the harness's own module, startup counts
  the commits under `internal/` and `cmd/` that `origin/main` has and the
  binary's build commit lacks, and logs one `⚠` line asking for a rebuild
  (#461). A dispatch fix merged to main does nothing until the binary is
  rebuilt. It is a warning, never a stop.

## Ticket selection (Linear GraphQL, harness-owned)

A ticket is eligible iff **all** hold:

- workflow state is **Todo** (the team's Todo-type state),
- **unassigned** (never steal human-claimed work),
- carries the **`ready-for-agent`** label (the human-in-the-loop blast-radius gate —
  a person decides *what* runs unattended; the harness decides *how*),
- **not blocked**: no still-open issue has a `blocks` relation pointing at it, and
  it has no `Blocked` label.
  The GitHub adapter applies the same rule through GitHub's native "blocked by"
  issue dependencies: it fetches an issue's blockers only when the list response's
  `issue_dependencies_summary.total_blocked_by` is non-zero, skips the issue while
  any blocker is open (logging `#69 skipped: blocked by open #66`), and fails the
  selection closed if that read errors.
  The GitHub adapter also holds a ticket whose **body names a still-open pull
  request** — a bare `#N` or a same-repo PR URL that resolves to an open PR
  (logging `#82 skipped: builds on open PR #81`). That prerequisite is an
  unmerged branch, so working the ticket now would build on a base that changes
  underneath it when the PR merges. A plain open issue named in prose does not
  hold it, and neither does a reference that 404s; any other read error fails the
  selection closed ([ADR-0023](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0023-a-ticket-waits-on-an-open-pr-its-body-names.md)).
  The native relation is the way to make a ticket wait on another: it unblocks
  itself when the blocker closes. The `Blocked` label (`tracker.blocked_label`,
  optional) never clears on its own, so it is only for a hold no issue models.
- **not overlapping the work in flight** (#97,
  [ADR-0032](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0032-a-ticket-that-names-files-in-flight-waits-for-them.md)), on
  every tracker. Selection reads the files changed by each open PR on
  `branch_prefix` (`/pulls/N/files`) and by each claimed ticket's worktree
  (`git diff --merge-base origin/main`, uncommitted edits included), plus the
  tracked files that claimed ticket's own text names, so a ticket another
  instance claimed a moment ago holds its siblings before its first edit. It predicts the
  candidate's files from the paths, file names and backticked module names in
  its title and body (`overlap.Predict`). A directory, a generic or dot-prefixed
  bare name (`index.ts`, `config`, `.figma.tsx`) and anything in a fenced code
  block name no file
  ([ADR-0047](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0047-an-overlap-mention-must-name-a-file-in-particular.md)). If one piece of work shares
  `OVERLAP_THRESHOLD` (default 1) of those files, the ticket is passed over for this
  poll (logging `#97 deferred: overlaps PR #81 on <files>`) and the next ready
  ticket is selected. It is re-checked every poll, so it dispatches on the first
  poll after that PR merges or closes. A ticket labelled `parallel-ok`
  (`OVERLAP_ESCAPE_LABEL`) is never deferred. When every ready ticket is
  deferred, the poll is logged as `queue held: N ticket(s) deferred by overlaps
  (…)`, not `queue empty`, and each deferral reaches `loop.jsonl` as an
  `item-skipped` record. A failed read of the work in flight
  is narrated and fails *open*, which is the behaviour before the check existed.
- **not left unchanged since its last run found no work** (#330,
  [ADR-0053](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0053-a-ticket-whose-last-run-found-no-work-waits-for-main-or-the-ticket-to-move.md)).
  When an implementation session exits 0 and leaves no commit ahead of
  `origin/main`, the stage records the `origin/main` SHA it worked against and the
  ticket's title, body and labels as selection read them, under
  `.agent-harness/locks/no-work/<slug>`. Selection passes over the ticket
  (logging `skipping #N: last run found no work against origin/main <sha>;
  unchanged`) while `origin/main` is on that SHA and the ticket reads the same.
  Once main moves or a human edits the ticket, it dispatches. A run that found
  the ticket already resolved on main (`ResolvedOnMain`, `AlreadyOnMain`) also
  records the resolving commit. That record stands while `origin/main` still
  contains the commit, however far main moves (logging `skipping #N: already
  resolved on main by <sha>; awaiting close`), until the ticket changes or the
  commit leaves main (#453,
  [ADR-0073](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0073-a-resolved-on-main-ticket-waits-for-close-not-for-main.md)).
  The occurrence count a retrospective bumps in a filed finding's body is the
  harness's own edit and does not count as a change (#480). Labelling a ticket
  blocked clears a plain record and marks a resolved one held, so removing the
  label dispatches it; a run of a ticket with a resolved record is told the
  verdict, to confirm or refute it first (#480,
  [ADR-0078](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0078-a-resolved-verdict-outlives-the-blocked-label-and-reaches-the-next-run.md)).
  A main or an ancestry check that cannot be read fails *open*.
  A hand-passed `pipeline <KEY>` is never screened.
- **not gated on a telemetry re-measure**: a low-confidence perf *watch/confirm*
  ticket whose first acceptance criterion is to re-pull the metric over a wider
  Sentry window before any fix is excluded — the Implementation stage owns no
  telemetry I/O, so that measurement is impossible in-sandbox and a code stage can
  only recommend close/defer, wasting a full pipeline run. Detected from content
  (a conservative conjunction of the low-confidence/watch framing *and* a
  re-measure-before-fix gate), not a label, since a confirmed regression with a
  concrete fix carries the same `Performance`/`Sentry` labels but must stay
  workable. A human does the measurement/triage first; reframing the ticket to a
  confirmed regression (dropping the re-measure gate) makes it eligible again
  ([BEH-757](https://linear.app/beherd/issue/BEH-757)).

Ordering: **priority** (Urgent → High → Medium → Low → No-priority), tie-broken by
**board sort order** then `createdAt` ascending. Take the top one.

`selectNextTicket()` implements this predicate. Its **first consumer is `pipeline
--next`** (see "Single-shot auto-select") — not only the future loop — and it
**claims** the chosen ticket as part of selection (dequeue semantics,
[ADR-0003](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0003-claim-on-select.md)), so the returned ticket is already In
Progress.

## Harness-improvement findings (retrospective owns this, alone)

Findings about the *harness/environment itself* (setup friction, systemic gaps,
missing patterns) — **not** the feature — are produced by exactly one agent:
`retrospective`. `implementation` and `review` no longer emit findings; this is a
deliberate change from the earlier design where both did. A single writer means
no merge races on `out.json`, one clear owner, and the systemic judgement living
in one model's context. Review's in-the-moment "this fought me" instinct survives
into its transcript, which retrospective reads.

**Input — the prior transcripts are a first-class input.** Retrospective reviews
the *sessions*, not just the code, so it needs what happened during them. With the
real-path mount, the ticket-keyed transcripts at
`$PROJECT_PATH/.agent-harness/logs/BEH-NNN/` are already visible inside the container
at their natural path — no extra mount. Retrospective reads **every** prior
transcript for the ticket (implementation *and* review) plus the diff. A PR loop's
run logs under its loop's dir (`logs/loops/<loop>/<Identifier>/`) with
`rebasefix`/`cifix` streams instead, so the envelope names the run's own log dir
and lists the files in it rather than leaving the body to name one layout (#185).

**Precondition — those inputs are also a launch gate (BEH-553).** The `out.json`
post-check tells "ran, found nothing" (`[]`) apart from "never wrote" — but it
cannot tell either from "there was never anything to study", and it only learns
the inputs are missing *after* burning a full sandbox. So the dispatch path now
gates the launch on the inputs: it skips **only if BOTH** are absent — no
`implementation-*.jsonl`/`review-*.jsonl` transcript exists under `logs/BEH-NNN/`
(`stages.hasUpstreamTranscripts`) **and** `feat/<slug>` does not resolve
(`git.BranchExists`). One real input is enough to run. Otherwise it skips with a
`retrospective skipped` diagnostic and reports a clean no-op (OK, never a pipeline
failure) — the BEH-318 shape, where a 30-min retro was dispatched against a ticket
whose log dir held only its own stream and whose branch never existed. The skip is
deliberately BOTH-absent, not either-absent: the pipeline runs the retrospective
even on a *failed* slice ("exactly the run worth mining"), which routinely has
transcripts but no branch — skipping on a missing branch alone would suppress those.
The decision is `verify.RetrospectivePreconditions`, which reads the branch off
ground truth itself (ADR-0016).

**Output — the findings dropbox**, kept deliberately simple and out-of-band:

- A dedicated writable dir is mounted at a fixed container path (`/findings`;
  host `logs/BEH-NNN/findings/retrospective/`), **outside the repo tree** so it
  never dirties the worktree or risks being committed.
- The retrospective prompt instructs it: append findings to `/findings/out.json`
  as a JSON array of `{title, body, kind}`; do **not** file Linear issues; and
  **always write the file, even as `[]`** (so absence means the step never ran).
- After the session returns, the harness reads `out.json`, files one Linear issue
  per finding (team BeHerd, referencing the worked ticket), and logs each.

**Audience routing + opt-in upstreaming (ADR-0011, BEH-639/640).** Every finding
now carries an `audience` — `project` (about the Consumer's own codebase/tests/CI)
or `harness` (about the harness/sandbox/contract itself), defaulting to `harness`
when unclassified. `filing.Router.Route` partitions on it: **project** findings file to
the Consumer's tracker through the same dedup pipeline; **harness** findings go to
a **local artifact dir** (`.agent-harness/harness-findings/`) by default, so
nothing leaves the repo. A Consumer opts into cross-project feedback with
`[feedback] upstream = "github"` + `repo = "owner/name"` in `config.toml`: harness
findings then file as issues on the configured **public harness repo** using the
host's existing `GH_TOKEN` (public repos need only `public_repo` scope, and the
token attributes provenance to the reporting project). Upstream dedup is by finding
`key` across all projects — a recurrence from another project bumps a
project-tagged occurrence comment on the existing issue, never a duplicate. The
envelope's **non-overridable sanitize rule** (a harness finding states only the
failure class + harness-side detail, never Consumer source/transcripts/secrets) is
the backstop that keeps the public sink safe regardless of classification; only
`harness`-audience findings ever reach it. The rule binds the host too (#389):
host code adds no Consumer-derived content (logs, paths, ticket text) to an
Upstream-bound finding. Any body enrichment, such as the recorded CI flake log,
runs after `Route`'s audience split and applies only to project findings and to
harness findings kept locally. Default stays `off` — herd flips to
`github` only once the public repo exists.

**Findings are filed agent-ready (ADR-0033).** A finding also carries
`needs_human`, which the retrospective sets only when the fix needs a person's
decision, a credential or a dashboard step. The router files every other finding
with the ready label too (GitHub tracker only), unless it reads as a probable
duplicate of an open one. The upstream sink has a ready label only when
`feedback.ready_label` sets one. Without it, findings filed into the public
harness repo still wait for a human.

**Re-run dedup context (BEH-539).** When a ticket goes through the pipeline more
than once, an earlier run's retrospective may have already filed findings. The
harness already skips re-filing a finding whose `key` has an open issue, but a
naive re-run session has no signal those classes are settled — so it burns its
budget re-deriving them. Before launching the session, the harness gathers the
already-filed classes (the team's open harness findings **plus** any classes left
in this ticket's prior dropbox, read before it's cleared) and injects them into
the retrospective prompt with an instruction to treat them as settled and look
only for **new** friction. Best-effort: a Linear lookup failure degrades to the
dropbox classes alone. A first run has nothing to inject and reads as before.
A run whose implementation stage found its base green leaves the
`base-gates-red` class out of that list and out of the filing dedup set, so a
new red files fresh instead of recurring on a stale issue; the run that first
records a base green posts `base gates green at <sha>` on that issue, once, for
a human to close (#311, ADR-0060).

**Global harness-finding keys (#65).** Harness findings don't go to the team's
tracker, so the list above used to miss every harness class another ticket had
filed — and each ticket's session coined its own slug for the same failure class
(one class landed under five keys), so key dedup never fired across tickets. The
settled list now also carries every **open harness finding across all tickets**:
the upstream repo's open issues when `feedback.upstream = "github"`, else every
record in the local artifact dir. The envelope tells the session to reuse a listed
key verbatim when its finding is the same class. As a backstop, the host flags a
new finding whose key or title closely matches an open one (Jaccard overlap of
normalized tokens, filler words dropped, ≥ 0.6) as a **probable duplicate** before
filing it: a local artifact gets `probable_duplicate_of: <slug>`, a tracker issue a
note naming the open issue, and both narrate. It flags, never skips — token
overlap is a heuristic, and a dropped finding costs more than a duplicate.

**Producing build (#395).** Every finding the host files ends in a footer naming
the harness build that observed it: `Observed by agent-harness <version>
(<commit>)`, the string `--version` prints and the commit the binary was built
from (`internal/version.Commit`, stamped by the Makefile and the release build). A
local artifact records the same line as `observed_by`. A finding filed from a
Consumer run may describe behaviour a later commit already changed, so the session
that picks it up checks `git log <commit>..origin/main` on the relevant files
instead of re-deriving whether the premise still holds. The footer is harness
metadata, so the sanitize rule is unaffected.

**Filing dedup (BEH-573).** Before filing each finding, the harness dedups it
against the team's open harness findings in two passes: first an exact `key`/
title match (the fast `matchKey` short-circuit), then — for anything that misses
— a best-effort **semantic** pass that asks a cheap host-side model "is this the
same root-cause class as one of these open issues?". The semantic pass is what
catches the common case the exact match can't: two sessions wording the *same*
failure differently and picking different (or empty) free-form keys. On any match
(either pass) the existing issue is bumped as a recurrence — an occurrence comment
plus a bumped `<!-- occurrences: N -->` body marker — instead of filing a
duplicate, turning N reworded dups into one issue carrying N occurrences. Both new
paths are best-effort (ADR-0001): the model needs a host-side `ANTHROPIC_API_KEY`
(a subscription OAuth token is rejected on the `x-api-key` header, BEH-316), and a
missing key, a model error, or a Linear error all degrade to the prior exact-match
behaviour with one narration line — never a crash, never a re-filed duplicate. The
cheap model is set by `DEDUP_MODEL` (default a small Haiku snapshot).

These are a separate concern from the feature PR and never go in it.

> Why `review` is a **cold** review and does *not* read the implementation
> transcript: coldness is the point — review reconstructs intent from the
> branch/issue/diff so it isn't anchored to the implementer's framing. Only
> retrospective, whose job *is* to study the sessions, reads the transcripts.

## Credentials & sandbox boundary

| Secret | Where | Used by |
|---|---|---|
| `ANTHROPIC_API_KEY` *or* `CLAUDE_CODE_OAUTH_TOKEN` | **container env** | running `claude` (the only secret that crosses the boundary) |
| `GH_TOKEN` (PAT, repo scope) | **host only** | harness's `git push` (via the main checkout) + `gh pr create` against `origin` |
| `LINEAR_API_KEY` | **host only** | harness's Linear GraphQL calls |

`web/.env.*` + Supabase link config reach the container **for free** via the
worktree symlinks resolving into the mounted main checkout. Neither Linear nor
GitHub credentials ever enter the sandbox (ADR-0001, ADR-0002).

The Docker boundary limits filesystem/network blast radius, and — unlike the
original design — the sandboxed agent now holds **only the Claude credential**, so
even a fully compromised `--dangerously-skip-permissions` session cannot push to a
remote, open a PR, or touch Linear; the worst it can do is mutate the local
checkout, which the harness's independent gate re-run catches before anything
ships. The `ready-for-agent` label remains the human gate on *what* runs unattended.

## Sandbox image

The image is split into a **base** (the harness↔sandbox contract) and a
**Consumer layer** (the project toolchain), so a new project adopts the harness by
`FROM`-ing the base and adding its own tools — never by forking the harness
(ADR-0008).

### The base image (the contract surface)

Carries only what the harness↔sandbox contract requires, and nothing project-
specific:

- The `claude` CLI (pinned), `git`, `bash`, `gosu`, `ca-certificates`, and
  `ripgrep`. The CLI's Bash tool offers `rg` only as a shell function, so
  without the package a script or `xargs` the session runs finds no `rg` (#493).
- The **uid-re-exec entrypoint**: it stats the bind-mounted checkout and drops
  from root to the checkout owner's uid via `gosu` before exec'ing `claude`
  (`--dangerously-skip-permissions` refuses to run as root). It sets the git
  committer identity and trusts the repo. It does **not** run `gh auth setup-git`
  or wire HTTPS push — the container has no `GH_TOKEN` and never pushes (ADR-0002).
- The **bind-mount layout**: the workspace checkout at its real host path, the
  optional `/findings` dropbox, and an optional toolchain cache volume. The
  launcher sets `core.checkStat=minimal` and `core.trustctime=false` in every
  container through `GIT_CONFIG_COUNT` env. Without them, the inode and ctime a
  bind mount does not preserve make git read a clean host-written index as
  dirty, and a rebase refuses with phantom local changes (#151).

`gh` is **not** in the image — push/PR are host-side (ADR-0002).

The launcher also hands every session a `--settings` JSON on its command line,
so it reaches the next session without a base-image release. Its first PreToolUse
hook on Bash kills any `chrome-headless-shell` or vitest process left in the
container before a command that runs vitest or Storybook: an outer `timeout`
around a hung story run kills the package manager but not its browser, and the
browser left behind blocks the next run. A CI-fix session also starts with
`--strict-mcp-config`, so none of the MCP servers the Consumer's project config
declares (a browser-verification server, say) idle beside it (ADR-0044, #248).

A second PreToolUse hook on Bash refuses a git mode that prompts on stdin
(`add`/`checkout`/`restore`/`reset`/`stash`/`commit -p`, `add`/`clean`/`rebase -i`,
`--interactive`) with exit 2 and a message naming the non-interactive form. The
Bash tool never answers the prompt, so the call would otherwise hang for the
full 10-minute Bash timeout. `diff`, `log` and `show -p` print and pass, and a
commit message or grep pattern that names the command is not mistaken for it
(ADR-0059, #353). The guard is a script file: a SessionStart hook in the same
`--settings` writes it to `/tmp/agent-harness/interactive-git-guard.sh`, and the
PreToolUse hook is one line that runs it. The CLI echoes the whole hook command
with every block, so an inline guard would hand the session 3 KB of awk first.
A missing script lets the call through (#433).

The launcher also tells each session its role: `HARNESS_SESSION_ROLE`
(`implementation`, `review`, `retrospective`, …), and `HARNESS_SESSION_READ_ONLY=1`
for the retrospective and triage. The harness cannot remove the Consumer's own
hooks from a session, so a Consumer's handoff Stop hooks read these and stand
down in a session that must not write (ADR-0065, #391). The read-only prompts
also tell the session that a hook's instruction to format, fix or commit does
not apply to it, and that a step killed by a signal is a crash rather than a
finding. That covers a Consumer whose hook reads neither variable (#409, #492).
The retrospective files such a hook to the project, whose hook holds the fix.

### Consumer image composition (build-or-pull)

A Consumer declares its sandbox image in `.agent-harness/config.toml` one of two
ways; declaring **neither** is a hard error at config load (there is no sane
cross-language default):

- **`dockerfile`** — a checkout-relative path to a Consumer Dockerfile that `FROM`s
  the base and adds its toolchain. The harness **builds** it (`docker build -f
  <dockerfile> <dir>`) on a local image miss.
- **`image`** — a prebuilt, published, base-compatible image ref. The harness
  **pulls** it on a local miss.

`Preflight` (`internal/sandbox`) makes this build-or-pull decision on a miss, then
re-inspects to confirm the tag now exists before committing the run — so a bad
Dockerfile / mistyped ref / missing registry auth fails loud *before* the ticket
is claimed, not as an opaque exit-125 after. herd stays on the build path (it
commits `agent-harness/Dockerfile` and names the local tag `herd-agent-harness:latest`).

A branch that edits the Consumer Dockerfile is changing its own sandbox, so its
worktree commands — `post_create` and the host-side gate re-run — run in an image
built from the **worktree's** Dockerfile, tagged `<image>:branch-<fingerprint>`
(`sandbox.WorktreeImage`; ADR-0022). Otherwise a branch that fixes a missing
toolchain could never turn its own gate green. The worktree's Dockerfile must
differ both from the checkout's and from the branch's merge-base with
`origin/main`, so a branch that is only behind a Dockerfile change on main runs in
the checkout image (ADR-0054). The agent sessions still run in the
checkout's image. A branch image that fails to build stops the run at
`post_create`, before any session, and its docker output is kept as a step log
(ADR-0094).

### Generalized toolchain cache

The persistent cache is a **Consumer-declared volume name + mount path** (`[cache]`
in config), mounted into every sandbox + gate container so the per-worktree install
(run several times per ticket — worktree create, review prep, gate re-run) is a
near-instant hardlink op instead of a network fetch. It generalizes the old
herd-specific pnpm store: a NuGet (`/root/.nuget/packages`), Go (`GOMODCACHE`), or
pnpm (`/pnpm-store`) Consumer differs only in config. The cache is **optional** — a
Consumer that declares none mounts no cache volume. The deprecated
`pnpm_store_volume` key still maps onto `[cache]` with the historical `/pnpm-store`
mount for back-compat.
Every container that mounts the cache also gets `COREPACK_HOME=<path>/corepack`,
so the package manager Corepack downloads for a project (pnpm, at the version
`packageManager` pins) is fetched once into the volume rather than in every gate
and session (#470). It overrides a `COREPACK_HOME` the image bakes.

A cache that lives **inside the worktree** is the opposite case: the session and
the gate container see the same files through the checkout mount. A gate may list
such paths in `cache_isolate` (herd: `web/node_modules/.vite`), and its host run
mounts an empty tmpfs over each, so the gate rebuilds its own copy and never
rewrites the session's (#314, ADR-0051).

- **Commit identity:** `Agent Harness <agent-harness@users.noreply.github.com>`. The
  skills' existing `Co-Authored-By: Claude` trailer stays.

### Base-image registry, publishing & versioning

The base publishes to **GHCR** at `ghcr.io/danoleary/agent-harness-base`, tagged
with an **immutable semver** (`:0.1.0`, …) plus a moving `:latest`. A Consumer
Dockerfile pins the immutable tag (`FROM ghcr.io/.../agent-harness-base:0.1.0`)
so a base bump is a deliberate, reviewable edit — never a silent floating pull.
`:latest` exists only for a first-look `docker run`.

Publishing is `.github/workflows/release.yml` in the standalone repo (ADR-0007),
on a `v*` tag: it builds `Dockerfile.base` for `linux/amd64` + `linux/arm64` and
pushes both tags. The same workflow publishes the cross-platform harness binaries
under the same tag, so `agent-harness v0.1.0` and `agent-harness-base:0.1.0` are
always a matched pair.

The image name is derived from `github.repository`, so a fork publishes to its
own namespace with no edit to the workflow.

## Stop control

- **Graceful, per-ticket checkpoint.** Stop only ever lands *between* tickets
  (after a full implementation→review→retrospective cycle), never mid-ticket —
  stopping between stages would strand a half-finished worktree.
- **Two signals, one check** (`stopRequested || existsSync(STOP_FILE)` at each
  between-ticket checkpoint **and on every idle-sleep tick**):
  - `SIGINT` (Ctrl-C) — flips the flag, logs `will stop after current ticket`,
    leaves the running session alone.
  - sentinel file `.agent-harness/STOP` — the one that matters for AFK runs:
    `touch` it from anywhere and the harness winds down after the current ticket.
- **Idle is also a stop point (daemon).** Because the loop is long-running and
  sleeps on an empty queue (§The loop), the idle re-poll sleep is broken into
  short ticks that re-check the stop condition, so a stop requested while idle is
  honoured within a few seconds rather than after a full poll interval.
- **The sentinel is cleared at clean startup.** The loop deletes a pre-existing
  `.agent-harness/STOP` when it starts, so a stale sentinel from a prior run can't
  instantly kill a fresh launch; thereafter only a *new* `touch` stops it. With
  several instances (§Loop instances) a starting one leaves the shared sentinels
  alone while another daemon is alive, and clears only its own `STOP-<id>`.
- **Double Ctrl-C = hard abort** — kills the running container and exits now,
  leaving the worktree behind (harmless; `review-worktree` can pick it up later).
- The active session is a `docker run` child. To keep "graceful" from actually
  killing it, the harness **spawns the container in its own process group
  (detached) and handles `SIGINT` only in the parent**, flipping the flag rather
  than forwarding the signal.

## Timeouts & failure handling

- Per-session wall-clock caps: **implementation 30 min, review 25 min,
  retrospective 45 min** (configurable via `RETROSPECTIVE_TIMEOUT_MS`). The
  retrospective gets the largest cap of the three because it is a read-heavy step
  that parses several large jsonl transcripts; it previously borrowed the 30 min
  tdd cap and was killed mid-read before it could write findings (BEH-536). Every
  cap is kept **above the 20 min idle window** (below), so the idle/no-progress
  watchdog can reap a stalled session before the hard cap rather than at it — the
  review family's old 15 min cap sat below the idle window, leaving its idle
  watchdog inert so memory-pressured review/install/gate sessions burned to the
  cap (BEH-535/538). On
  expiry the harness kills the container and treats the session as failed. The
  cap is charged **active time** only. It is measured on the monotonic clock, so
  time the host spent asleep does not count toward it (BEH-608, reversing the
  earlier wall-clock cap). It is *evaluated* by a 15 s poll ticker, which resumes
  after wake, so a dead stream is still reaped within the idle window of wake
  (the BEH-386 no-hang guarantee). Nor does the cap count the time the CLI spends
  in `api_retry` backoff (#489, ADR-0080): the stream pump opens a retry window on
  each `system`/`api_retry` event and closes it on the next assistant or user
  turn or the result, and the watchdog subtracts those windows from the active
  time. The discount is bounded by the cap, so a CLI that retries forever is
  still reaped, at twice the cap at most. When both the cap and the idle window
  are past, the kill is attributed to whichever deadline came **first**
  (BEH-538). The kill log and the end-of-session `session active … of … cap`
  line name the sleep (`host also slept ~36m`) and the backoff
  (`~28m of API retry backoff not counted toward the cap`) left out, so a long
  wall-clock session is never mistaken for a cap-enforcement bug.
- **Idle heartbeat (`SESSION_IDLE_TIMEOUT_MS`, default 20 min):** alongside the
  hard cap, every session is watched for stream silence. The watchdog taps the
  docker stdout reader; if no bytes arrive for the idle window the stream is
  treated as dead (e.g. the Anthropic connection silently severed while the host
  slept) and the container is killed even though the hard cap may have time left.
  The default is deliberately generous: the agent's stream emits nothing between a
  `tool_use` and its `tool_result`, so one long quiet tool call (a `pnpm run build`
  or `test-storybook` run) is legitimately silent for minutes — set the window too
  low and it reaps a healthy session mid-build. The hard cap is the
  backstop, so the heartbeat only needs to detect a dead stream sooner than the cap
  would. Set to 0 to disable.
- **CI watch caps (BEH-414, all configurable; the PR and security-alerts loops' watch, ADR-0063):** poll interval 30 s, poll budget
  20 min (one wait for checks to go terminal), auto-fix budget 30 min + max 2 fix
  attempts (the flake re-run is separate and doesn't count). Each auto-fix session
  reuses the review wall-clock cap. On exhaustion the PR + worktree are kept and
  the failing checks are printed.
- **Failure matrix:**

  | Outcome | implementation | review (+ harness gate/push/PR) | retrospective |
  |---|---|---|---|
  | Clean success (ground-truth passes) | commit ahead → run review | gates green → push + PR → Shipped; CI left to the PR loop (ADR-0063) → run retrospective | `out.json` present → file findings → remove worktree, ticket done, next |
  | Crash / non-zero exit / timeout | log + breadcrumb, skip rest, next | log + breadcrumb, keep worktree (no push), next | log + breadcrumb, keep worktree, next |
  | Ran but ground-truth fails | no commit → skip + breadcrumb | gates **red** (or dirty worktree, or **no verdict** — spending-cap/OOM, BEH-569, or verdict **blocked** on an unresolved finding, BEH-580) → no push, breadcrumb, keep worktree, next | `out.json` absent → breadcrumb, keep worktree, next |
  | **Recommend-close (BEH-603)** — clean worktree, **empty** `git diff origin/main` | (n/a) | zero net change → **no push, no PR**; breadcrumb noting the ticket is closed as a duplicate/superseded; keep worktree for audit; **closed → Canceled** (BEH-682; NOT released to Todo, so it leaves the selection + reaper pools for good — falls back to kept In Progress if no closer is wired); breaker-neutral | runs as usual |
  | **Docs-only (BEH-687)** — net diff touches ONLY docs/prose paths no gate or CI job reads (root markdown, `docs/**`) | commit ahead → run review | host gate re-run **skipped** (nothing a prose edit could break) → push + PR → Shipped → run retrospective; treated as clean success (breaker resets) | runs as usual |

- **Circuit breaker:** 3 consecutive ticket failures → **exit and report
  loudly** (assume something environmental broke, e.g. expired auth or a broken
  base build — rather than burn the whole `ready-for-agent` queue failing
  identically). The trip action is a full daemon exit on the same wind-down path
  as a STOP, not a pause-and-wait: it forces a human to investigate before more
  tickets are consumed, and recovery is a relaunch once the environment is fixed.
  - **"Failure" is "did not reach a pushed PR" — not the raw pipeline exit code.**
    A successful PR (implementation + review + push) resets the counter to 0; a
    ticket that never produced a PR (impl crash/empty diff, review gates red)
    increments it. A **retrospective-only failure** (the PR already shipped) and a
    **CI-red-after-auto-fix-budget** (a reviewable PR exists for a human to take
    over) do **not** count — otherwise three genuinely-hard-but-shipped tickets
    could trip the breaker while the harness is working fine. A **recommend-close**
    (BEH-603 — a zero-net-diff branch correctly concluded to be a duplicate) is a
    correct terminal no-op, so it is **neutral** too (like a spending-cap abort):
    a run of legitimate duplicates must never trip the breaker. A **Docker-preflight
    abort** (a full host disk or an unreachable daemon that refused the sandbox launch
    *before any work began*) is environmental — not the ticket's fault — so it is
    **neutral** as well: the loop reclaims disk + backs off and the breaker stays
    blind. Without this, the same poison top-of-queue ticket (released to Todo on the
    preflight failure, then instantly re-selected) racked up three identical ~2s
    preflight failures and **tripped the breaker in ~30 seconds**, stopping the daemon
    until a human reclaimed disk and relaunched — the recurring short-circuit this
    guard removes. An idle/empty-queue tick is neutral: it neither increments nor
    resets.
  - **A "poison" top-of-queue ticket trips the breaker by design (v1).** Because any
    run that did not reach a pushed PR *releases the ticket back to Todo* (BEH-590,
    generalising the no-worktree-crash release of BEH-543), the loop re-selects that
    same top-of-queue ticket on the next iteration and fails identically — so three
    such iterations trip the breaker and the daemon exits. This is intended: a
    ticket that fails 3× in a row is exactly the "a human
    should look" signal, and the cause is usually environmental (full disk, broken
    base build) that would sink the *next* ticket too, not poison specific to that
    id. The breaker bounds the wasted respin to 3 attempts. **The trip report names
    the repeated ticket** when all 3 failures share one id (`BEH-NNN failed 3× —
    start here`) so the human sees the offender immediately. *Deferred follow-up:* if
    real runs show single bad tickets halting otherwise-healthy queues, quarantine a
    ticket after N releases (skip it / drop `ready-for-agent`) so the daemon
    continues — not built in v1.
- **Spending-cap abort backoff (daemon-only runaway guard).** An external Anthropic
  spending-cap abort (`session.Outcome.SpendingCapAbort`, BEH-494) is the one
  runaway the breaker is deliberately blind to: it is classified retry-after-reset,
  **not** a failure, so it never increments the counter — but in a `for {}` daemon a
  capped account aborts *every* session at start, which would spin the loop through
  the whole queue in seconds, producing nothing. So a cap-abort is handled as
  control flow, not a verdict: the daemon **releases the ticket to Todo** (no
  progress to protect), leaves a **breadcrumb comment** on the ticket noting the
  cap-abort + auto-resume (BEH-590), leaves the breaker counter untouched, and enters
  an **interruptible backoff** before re-polling, auto-resuming once the cap window
  resets. The backoff duration is derived from the **exact reset time the abort
  names**: a rejected `rate_limit_event`'s `resetsAt` epoch when the stream carries one
  (#407, ADR-0067), else the time the message text names ("Spending cap reached resets
  8:40am", BEH-708), which `stream.SpendingCapResetTime` parses as HH:MM(am|pm) and
  resolves to the next occurrence. The loop waits until
  reset + a small margin — resuming right when the cap clears instead of a fixed guess.
  A sanity ceiling (`maxCapResetBackoff`, 6h) distrusts an implausibly far-off resolution
  (timezone skew / tomorrow-wrap) and falls back to the fixed `CapBackoff` (default
  ~30–60 min), which is also used when the message carries no parseable reset time. This
  replaced the earlier deliberate choice *not* to parse the reset time, which — combined
  with a `--next`/re-poll path that re-dispatched on the ~5-min `PollInterval` — churned
  six dead pipeline launches against a cap that named its own reset (BEH-708). The
  backoff is **narrated** (BEH-605): it emits a
  `cap-backoff` entry record naming the duration and expected wake time, a periodic
  "still capped, re-poll ~HH:MMZ" heartbeat (every `capBackoffHeartbeat`, 1 min) while
  it waits, and a wake record on re-poll — so a multi-hour backoff is never mistaken
  for a dead daemon, and `cmd/watch` can render "capped, resuming at HH:MM" instead of
  going blank.
- **Stale-claim reaper (dead-agent cleanup).** The harness moves a ticket to In
  Progress on claim, but an agent that dies before pushing — sandbox OOM, timeout,
  crash — strands it In Progress with **no branch and no PR**, occupying the lane
  forever because the queue reads "started" as "someone's on it" and never re-grabs
  it (BEH-677). Between tickets, before selecting, the loop lists the agent-claimed
  In Progress set (unassigned + `ready-for-agent` + `started`, so a human's In
  Progress work is never a candidate) and **releases a claim back to Todo** — with a
  breadcrumb comment — when **all four** hold: (0) no live run holds its run lock
  (`locks/runs/<slug>.lock`, ADR-0061) — the age is wall-clock time, so a host
  that slept for hours under a live run ages the claim past the TTL while nothing
  died, and reaping it started a second run on the same worktree (#366); (1) it is older than
  `LOOP_CLAIM_TTL_MS` (default 30 min), (2) it has no linked PR (a Linear `.../pull/`
  attachment; on GitHub, an unmerged PR's `cross-referenced` event dated no earlier
  than the latest `in-progress` label — an older or merged PR that merely mentioned
  the issue is not this claim's work and never shields it, #87; the harness's own
  PR says "Resolves #n", so its merge closes the issue instead), and (3) it has no remote branch (`git ls-remote` word-boundary-matched
  on the key). The **grace TTL is load-bearing**: between claim and first push a
  *healthy* agent looks identical to a dead one (no branch/PR yet — the observed
  mid-flight case was ~18 min), so reaping on the no-branch signal alone would kill
  live work; the TTL is the only thing that tells them apart, so it is never skipped.
  Both I/O signals fail **safe toward not-reaping** (a git error → assume a branch
  exists; a list error → skip the pass and narrate), and the whole pass is
  best-effort like disk reclaim — never a ticket outcome, never touching the breaker.
  Separately, an **umbrella/tracker issue with an open child is excluded from
  selection** entirely (its real work lives in the children; claiming it would only
  produce another stranded In Progress claim).

## Logging

- **Console = concise harness narration**, one timestamped line per event
  (`selected BEH-312 (Urgent)`, `tdd ✓ committed a1b2c3d`, `review ✓ PR #418`,
  `stop requested — finishing current ticket`, `queue empty — idle, re-poll 60s`).
- **Disk = full forensic detail, keyed by ticket** (not by run id) so any later
  tool finds a ticket's whole arc by globbing one dir:
  - `.agent-harness/logs/BEH-NNN/<session>-<run-id>.jsonl` — the complete
    `claude … --output-format stream-json` transcript per session
    (`implementation-…`, `review-…`, `retrospective-…`). The ticket id is the
    stable key all three tools share; the run-id is a filename suffix for ordering
    and uniqueness when a ticket is worked more than once. This is what lets
    `retrospective BEH-NNN`, invoked separately, locate the implementation and
    review transcripts. It holds the session's stdout only, so every line is
    JSON.
  - `.agent-harness/logs/BEH-NNN/<session>-<run-id>.stderr.log` — that
    session's stderr: docker's launch errors and any CLI warning. It is kept out
    of the `.jsonl`, where a warning once became a non-JSON line 1 of every
    transcript (#305).
  - `.agent-harness/logs/BEH-NNN/<session>-<run-id>.prompt.md` — the prompt
    that session was launched with (envelope, ticket body and context),
    verbatim. The transcript starts at the first assistant turn and never
    records it, so this is where a later ticket finds the ticket text an
    incident was dispatched with, even where the sandbox has no `gh` (#341).
  - `.agent-harness/logs/BEH-NNN/<step>-<run-id>.log` — a **raw-stdout step log**
    for the non-agent commands the harness runs around a session: the
    `postcreate-…`/`prep-…` worktree provisioning and the host-side
    `gate-<name>-…` re-run, one per Consumer-declared gate. These are piped tool
    output (NOT a stream-json event stream), hence `.log`, never `.jsonl`,
    so a reader doesn't expect parseable JSON. Each ends with a self-describing
    `-- step exited <code> … --` footer (`runlog.StepFooter`) so an OOM-kill is
    visible at the tail rather than an opaque truncation needing a `run.jsonl`
    cross-reference (BEH-537).
  - `.agent-harness/logs/BEH-NNN/ci-flake-<run-id>.log` — the failed attempt
    of each check a CI re-run washed out: its failing step and the last 100
    lines of its `gh run view --attempt <n> --log-failed` log. A retrospective
    cannot reach the remote, so this is what tells it a network blip from a
    flaky test. Fetching it is best-effort and never changes the CI verdict
    (#371). When the retrospective files a `ci-flaky-check-<check>` finding,
    the host copies that check's failing step and the last 40 lines of its
    failed log from the newest record into the ticket body, or says the step
    is unknown when there is none, since the sandbox that works the ticket
    cannot fetch the log (#378). A harness finding bound for the public
    Upstream repo files without it: the log is the Consumer's (ADR-0011).
  - `.agent-harness/logs/BEH-NNN/findings/retrospective/out.json` — the dropbox.
  - `.agent-harness/logs/BEH-NNN/run.jsonl` — the per-ticket structured event
    stream (machine-readable mirror of the console, scoped to one ticket's arc).
    Each Stage's header line, `run <id> — <stage> <KEY>`, ends with the build
    that ran it, `· agent-harness <version> (<commit>)` (#458), so old
    behaviour in a run reads as a stale binary, not a regression, when that
    commit predates the fix on main.
  - `.agent-harness/logs/loop.jsonl` — a **global** structured event stream across
    all tickets and stages, written by the shared narration sink and truncated at
    daemon startup (bounded to one daemon run). Each record is `{ts, kind, ticket,
    stage, message, detail}`: `message` is the console line verbatim (a strict
    superset of `loop.log`), and `kind` is a closed enum the **viewer** switches on
    without re-parsing prose. This is the daemon→viewer contract (ADR-0005).
- `--verbose` tees the raw agent stream to the console too; off by default.

### The viewer (`cmd/watch`)

The daemon runs detached, so its only window is `loop.log` — noisy and
unstructured. The **viewer** is a separate, **read-only** binary that tails
`logs/loop.jsonl` and renders a live dashboard: the current ticket, the stage
(n of 3), the current step, daemon health, and a stateful ASCII mascot (labelled
`status:`) whose mood (working / waiting / sleeping / celebrating / hurt / stopping /
stopped) follows the last event `kind` — except that **process liveness, not the
event stream, is authoritative for "stopped"**: a dead daemon (clean exit or unclean
death) flips the mascot to `stopped`, freezes the animation, and raises a loud banner
above it — red for a stop (its reason if the loop wrote a terminal record, else
"exited without clean shutdown") and amber for a `STALLED` suspicion when a live
daemon has gone quiet past a threshold (`WATCH_STALL_AFTER`, default 10m); a terminal
bell rings once on the transition into either state. See ADR-0006. Health also
reflects two read-only probes beside the stream: a present `STOP` sentinel reads as
"winding down" (and flips the mascot to `stopping`), and an absent stream file on a
live daemon reads as "no event stream" (distinct from a present-but-empty "no events
yet"). It is **stdlib-only** (a redraw-on-a-ticker dashboard needs no TUI framework)
and degrades to plain scrollback when stdout is not a TTY, `NO_COLOR` is set, or
`--no-animation` is passed; `--no-bell` suppresses the transition bell (as does
`NO_COLOR`). It never
controls the loop — `touch .agent-harness/STOP` remains the only control path (the
viewer only *reads* the sentinel), and quitting the viewer does not touch the daemon.
"Progress" is honest about being indeterminate: a stage indicator and a tool-call
activity counter, never a percent-complete bar. See ADR-0005 for why a separate
reader over a structured stream rather than a `--tui` flag on the daemon.

## Harness runtime (host side)

- **One host port, two adapters** ([ADR-0013](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0013-stages-talk-to-the-host-through-one-port.md)). Everything a Stage does that leaves
  the process — `docker run`, git, `gh`, the tracker — goes through the
  `hostio.Host` it is handed, never through a package-level function. `hostio.Real`
  is docker/git/gh/tracker; `hostio.Fake` scripts the sandbox, the network and the
  tracker over a real temp git repo (`internal/gittest`), so the harness's policy
  (which is nearly all of `internal/stages`) is testable without a daemon, and the
  git states it acts on are ones git really holds ([ADR-0025](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0025-the-host-is-bound-to-one-ticket-and-git-is-not-faked.md)).
  Behind it a `Runner` owns `{cfg, log, runID, prefix}` and is the only thing that
  names a container: it mints the `--name`, the argv that carries it, the
  `session.Options` the watchdog kills through, and the transcript filename, all
  from one label — so "the name must match the argv or the timeout kill misses"
  stops being a comment and becomes unrepresentable.
- **The dry-run plan is the Stages' own run specs** ([ADR-0018](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0018-the-dry-run-plan-is-the-stages-own-run-specs.md)). Each Stage
  builds each `AgentRun`/`ShellRun` in one place and both launches it and lists it
  in its `StagePlan`; `--dry-run` renders that plan through `hostio.NewPreview`, the
  Runner with placeholder run id and pid. A test pins the plans to what the Stages
  actually launch over `hostio.Fake`.
- **One Stage frame, one pipeline root** ([ADR-0026](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0026-one-stage-frame-and-one-pipeline-composition-root.md)). The three Stages share
  one set of steps: the stage-start record, the ticket fetch, the findings
  dropbox, and the launch record and transcript line around each session. The
  Stage bodies hold only their own decisions. `pipeline.ForTicket` binds the three
  Stages to one Host for both `cmd/pipeline` and the ticket loop, and
  `trackers.FromConfig` is the one place the config's credentials become a tracker.
- **The daemon takes the same shape** ([ADR-0014](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0014-the-daemon-takes-a-host-limits-and-a-clock.md)). `loop.Run` takes a
  `loop.Host` (the STOP sentinel, the credential check, the main fetch, the
  between-ticket disk reclaim), a `loop.Limits` of cadences/ceilings/thresholds, a
  `loop.Clock` and a narrator — where there were 27 fields — and no feature
  switched on by a nil func. Since #73 (step (a) of ADR-0019) the tracker queue and
  the ticket pipeline run sit beside it as a `loop.Source` and a `loop.Pipeline`,
  so the daemon works `loop.WorkItem`s and never learns they are tickets.
  `loophost.Daemon`, `loophost.TicketSource` and `loophost.TicketPipeline` are the
  production adapters, so `cmd/loop` is a composition root and nothing else.
- **A loop is a Source and a Pipeline** ([ADR-0019](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0019-a-loop-is-a-source-and-a-pipeline.md), proposed). The daemon chores
  (stop, idle, cap backoff, breaker, disk reclaim) stay shared. Where the work
  comes from (a tracker queue, or PRs that are conflicting or red) and what runs
  on each item are pluggable. Consumers will declare loops in `[[loops]]`, using
  a fixed set of Steps written in Go, each with its own ground-truth check.
- **ship lands the branch** ([ADR-0017](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0017-ship-lands-the-branch.md)). The review stage, the daemon's committed-fix
  recovery and the CI watch's reactive rebase share one `internal/ship` sequence —
  refetch, replay, disjoint guard, conflict hook, collapse check, ADR renumber
  (#374, ADR-0034), push force-with-lease, templated `gh pr create` — and each maps its one verdict
  (Landed / Collapsed / Conflict / Disjoint / RebaseFailed / PushFailed / PRFailed) onto its own
  disposition. Only the review supplies a conflict hook (its BEH-581
  resolve-and-regate session, followed by a scoped review of whatever the
  resolution wrote beyond the conflicted files —
  [ADR-0035](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0035-a-conflict-resolutions-edits-beyond-the-conflict-are-reviewed-before-push.md)).
  The CI watch reuses only the replay half. Only a halt with unmerged paths is a
  conflict. git failing with no conflict is logged with git's output, retried once,
  and then left for a human as RebaseFailed. No resolution session is launched
  for it ([ADR-0037](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0037-a-replay-git-could-not-run-is-retried-not-resolved.md)).
- **The worktree is a type** ([ADR-0015](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0015-the-worktree-is-a-type.md)). Below the host port, the harness's central
  noun has a name: `git.Open(checkout, branchPrefix).Worktree(slug)` carries the
  checkout, the branch and the worktree path together, and creating, gating,
  checkpointing, rebasing, pushing and tearing one down are its methods. One
  unexported seam on that value replaced twelve exported/unexported twin pairs
  whose tested half was never the half the harness ran — the mutating remote
  operations, and with them the transient-retry budget, were the untested ones.
  A Host is bound to one ticket and hands its `git.Worktree` out whole
  (`h.Worktree()`), so adding a git operation touches `internal/git` alone
  ([ADR-0025](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0025-the-host-is-bound-to-one-ticket-and-git-is-not-faked.md)).
- **Go 1.26+**, standard library only — zero module dependencies: `net/http`
  (Linear GraphQL), `os/exec` (driving `docker`), `os`/`encoding/json` (logs +
  stop file). No dep tree on purpose — this process holds real credentials.
  Built with `go build`; the binary is self-contained (no runtime needed on the
  host beyond `docker`).
- **Distribution: one command, one name on `PATH`** (ADR-0012). `install.sh`
  fetches the release archive for the host, verifies it against the published
  `checksums.txt`, and lays it out under a sudo-free prefix (`~/.local` by
  default): `bin/agent-harness` alone on the `PATH`, the six stage binaries and
  `loop-start.sh` in `libexec/agent-harness/`, the docs and `.env.example` in
  `share/agent-harness/`, with `docs/` kept as a subdirectory so the shipped
  docs' links resolve there (`DOCS` in `install.sh`, checked by
  `scripts/check-bundle-links.sh`; anything else, like the ADRs, is linked by its
  github.com URL). `cmd/agent-harness` is a dispatcher that resolves a
  subcommand out of that private dir and `syscall.Exec`s it, so the stage
  binaries keep their signal, TTY and exit-code behaviour exactly — and their
  generic names (`watch`, `review`, `loop`, …) never reach a shared `bin` dir.
  The release archive's layout *is* the installed layout, so an unpacked archive
  also runs in place.
- **`agent-harness doctor` checks the whole setup** ([ADR-0020](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0020-doctor-checks-the-whole-setup-in-one-pass.md)). One of the two
  commands the dispatcher runs itself rather than exec'ing, so it still works on a
  broken install. `internal/doctor` runs every check without stopping — the host
  tools, the `.env` `config.ResolveEnvFile` picked and the ones it skipped, each
  credential with a live read-only API call (`GH_TOKEN`'s `X-OAuth-Scopes` must
  carry `repo`), the config and prompt bodies, the tracker's repo/team/project
  and labels, whether the sandbox image is present, buildable or pullable,
  whether the checkout's `.claude/` skills match origin/main (#245), and,
  when a `github_security_alerts` loop is declared, one read of the Dependabot
  alerts that names a missing scope or alerts turned off —
  and prints a fix under each failure. It exits 1 on any failure; `--offline`
  skips the network calls. Every setup error (config load, tracker selection,
  sandbox preflight) ends by pointing at it.
- **`agent-harness init` scaffolds a Consumer** ([ADR-0021](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0021-init-scaffolds-a-consumer-from-recorded-toolchain-defaults.md), proposed).
  `internal/scaffold` detects the toolchain (Go, pnpm, .NET, Python) and the GitHub
  origin remote. It writes a loadable `.agent-harness/`: config, a Dockerfile `FROM`
  the release's base pin, three prompt bodies with `/TODO-…-skill` placeholders,
  and a masked, gitignored `.env`. It never overwrites without `--force`,
  never overwrites the `.env` at all, and ends by naming `agent-harness doctor`.
  Like `doctor`, it runs in the dispatcher's own process, with no stage binary
  behind it.
- **A branch that edits the sandbox Dockerfile is gated in its own image**
  ([ADR-0022](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0022-a-branch-that-edits-the-sandbox-dockerfile-is-gated-in-its-own-image.md)).
  `hostio.Runner.Shell` runs `post_create` and every gate in
  `<image>:branch-<fingerprint>`, built from the worktree's Dockerfile through the
  same `sandbox.Preflight`, when that Dockerfile differs from the checkout's.
- **A ticket waits on an open PR its body names**
  ([ADR-0023](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0023-a-ticket-waits-on-an-open-pr-its-body-names.md)). GitHub
  selection skips it; a dispatched one carries `ticket.Prerequisites`, which the
  implementation envelope names by branch. A conflict with base once that
  prerequisite merges is the PR loop's `Conflict` item: the ticket loop watches no
  CI ([ADR-0063](https://github.com/danoleary/agent-harness/blob/main/docs/adr/0063-the-ticket-loop-leaves-ci-to-the-pr-loop.md)).
- Config: `agent-harness/.env` (`LINEAR_API_KEY`, `ANTHROPIC_API_KEY`,
  `GH_TOKEN`, `PROJECT_PATH`, bot identity, timeouts) + CLI flags (`--verbose`,
  `--once` for a single ticket then exit, label/timeout overrides).
- **`cmd/loop` config knobs** (host-side, following the existing `*_MS` env
  convention; all optional with the defaults below):

  | Env | Default | Meaning |
  |---|---|---|
  | `LOOP_POLL_INTERVAL_MS` | `60000` (60s) | idle re-poll wait on an empty queue, broken into ~2–5s ticks that re-check the stop condition |
  | `LOOP_CAP_BACKOFF_MS` | `2700000` (45 min) | backoff after a spending-cap abort before re-polling (interruptible by STOP) |
  | `LOOP_MAX_CONSECUTIVE_FAILURES` | `3` | circuit-breaker threshold (consecutive no-PR tickets → exit + report) |
  | `LOOP_MAX_TICKETS` | `0` (unlimited) | optional ceiling: stop after N *attempted* tickets |
  | `LOOP_MAX_RUNTIME_MS` | `0` (unlimited) | optional ceiling: stop after T wall-clock |
  | `LOOP_DISK_RECLAIM_THRESHOLD_BYTES` | `8589934592` (8 GiB) | soft free-disk floor below which the loop prunes merged worktrees between tickets (ADR-0027); `0` disables reclaim |
  | `LOOP_CLAIM_TTL_MS` | `1800000` (30 min) | grace period after which an In Progress claim with no branch/PR is reaped back to Todo (§Stale-claim reaper) |
  | `LOOP_KEEP_AWAKE` | `0` (off) | read by `scripts/loop-start.sh`, not the daemon: `1` attaches `caffeinate -is -w <loop pid>` so macOS idle sleep can't freeze a detached loop; released when the loop exits. `-s` needs AC power; a closed lid still sleeps outside clamshell mode; no `caffeinate` → warn and launch anyway |
  | `STOP_FILE` | `.agent-harness/STOP` | the sentinel that stops every loop; cleared at clean startup, `touch` to wind down. Each loop also has its own, `.agent-harness/STOP-<name>` |
  | `GATE_CONCURRENCY` | `1` | how many runs may execute their gates at once across every instance sharing the lock dir (§Loop instances); `0` = no limit |
  | `GATE_LOCK_DIR` | `.agent-harness/locks/` | where the gate slots' lock files live; one dir shared by several projects bounds the whole host |
  | `OVERLAP_THRESHOLD` | `1` | how many files a ready ticket must name that one open harness PR or claimed worktree already changes before selection defers it for the poll (ADR-0032); `0` = off |
  | `OVERLAP_ESCAPE_LABEL` | `parallel-ok` | the ticket label that dispatches a ticket whatever it overlaps |
  | `PR_LOOP_LABEL` | `agent-maintained` | PR loops with `scope = "opted_in"`: the label that opts a PR whose head is off `branch_prefix` in, unless the loop's `source.label` sets one (ADR-0019) |
  | `PR_LOOP_MAX_ATTEMPTS` | `3` | PR loops: attempts per PR, unless `source.max_attempts` sets one; past it the loop comments what it tried and labels the PR `blocked` |

  A loop's own `[[loops]]` limits override the `LOOP_*` knobs above for that loop
  (§Declared loops).

  `LOOP_MAX_TICKETS`/`LOOP_MAX_RUNTIME_MS` default to **unlimited** because the loop
  is deliberately long-running (§The loop) — they exist as opt-in insurance for an
  AFK overnight run, switchable without code changes. The loop takes no required
  args (contrast `pipeline`, which always wants a ticket or `--next`); `--verbose`
  forwards to every stage.
- **Run model: a standalone detached process — no tmux, no supervisor.** The loop
  is started as a plain background process the operator walks away from (a thin
  `scripts/loop-start.sh`, reached as `agent-harness start`, does
  `nohup bin/loop >> … & echo $! > agent-harness/loop.pid`),
  not under tmux, launchd, or systemd. Lifecycle is the stop model in §Stop control:
  `touch .agent-harness/STOP` to wind down gracefully (the PID file is for a hard
  `kill` only if needed). No supervisor means no auto-restart — a crash or a breaker
  trip stays down until the operator relaunches, which is the intended behaviour for
  the breaker (a human must look first). launchd/systemd is explicitly **deferred**;
  if ever added, it must not auto-restart a clean exit. The one thing the launcher
  adds besides the pidfile is opt-in: `LOOP_KEEP_AWAKE=1` attaches
  `caffeinate -is -w <loop pid>`, whose lifetime `-w` ties to the daemon's, so it
  needs no supervisor and no cleanup (#49). Run directly from a source checkout,
  the launcher refuses a `bin/loop` older than the newest commit to `cmd/loop` or
  `internal/config`, and names `make build` and `agent-harness start`. An old build
  may not know the requested loop (#249, ADR-0012).
- **Exit-code contract (observability, supervisor-agnostic).** `0` = a *deliberate*
  terminal stop — STOP requested, circuit breaker tripped, or an optional
  `LOOP_MAX_*` ceiling reached. Non-zero = an *unexpected* crash (panic, docker
  daemon gone, config error). With no supervisor nothing acts on this, but it lets
  the operator (or a future launchd `SuccessfulExit=false`) tell "stopped on
  purpose" from "died".

## Worktree lifecycle

- Created by the `tdd` skill inside the sandbox (`scripts/new-worktree.sh beh-nnn feat`).
- Persists on the host between sessions via the bind mount, and — because of the
  real-path mount (ADR-0002) — is fully usable from the host: a human can `cd` in
  and run git on it.
- **On a clean run (review pushed + retrospective filed) → `git worktree
  remove`** (branch is pushed and the PR captures everything; the worktree is pure
  disk cost). The harness runs this **host-side** via the main checkout — the
  real-path mount makes the worktree's `.git` pointer resolve on the host, so no
  throwaway container is needed.
- **On any failure → keep it** (recoverable artifact a human or a re-run can pick
  up).
