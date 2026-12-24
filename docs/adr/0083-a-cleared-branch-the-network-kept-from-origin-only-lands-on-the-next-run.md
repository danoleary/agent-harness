# ADR-0083: A cleared branch the network kept from origin only lands on the next run

- Status: Accepted
- Date: 2026-12-22
- Extends: ADR-0062 (a re-run on a branch that stands on its verified handoff starts at review), ADR-0042 (the review records its push gate)

## Context

In #490 the implementation session, the review session and the host Gate re-run
all passed, and the review recorded a clear verdict. The landing then could not
reach the git remote: the pre-rebase fetch and the push both timed out connecting
on port 443, after git's own retry budget. The committed-fix recovery that
followed the no-PR run met the same outage. The next run started from the
beginning. The review had committed a fix over the handoff, so ADR-0062's record
no longer stood. It launched an implementation session, a review session and a
second full Gate re-run, about 15 minutes of sandbox time, and only then pushed
and opened the PR. The branch it pushed was the one the first review cleared.
Only a rebase and a push had been missing.

## Decision

**A push or `gh pr create` that never reached the remote, after a review cleared
the branch over green host Gates, records that tip as "review clear, ship
pending". A re-run whose branch still stands on exactly that tip launches no
session and runs no Gate: it lands the branch.**

1. **The record** is a `ship_pending` flag on the review's push decision,
   `review-verdict.json` (ADR-0042), over the tip the failed landing left. The
   review writes it only when its landing ended PushFailed or PRFailed with an
   error `ship.Unreachable` reads as a network failure: DNS, a connect timeout, a
   refused or reset connection, no route, `gh`'s offline wording, or a call killed
   at its timeout. A push the remote answered and refused (a rejected lease, a
   hook, a 403) is recorded as a plain push decision, and the re-run takes the
   whole pipeline as before. Every later write of the record clears the flag.
2. **The check** (`pendingShip`) reads the record and then git, as ADR-0016
   requires. It holds only when the record is ship pending over green Gates with
   no blocked verdict, and the worktree exists, is clean, is ahead of
   `origin/main`, and its HEAD is the recorded tip. Any commit since, or a branch
   something rewrote, takes the whole pipeline.
3. **The implementation stage** checks first, before ADR-0062's handoff, and
   returns OK without a session: `tdd ⏭ skipping the implementation session — the
   review cleared …`.
4. **The review stage** checks after it re-provisions the worktree through
   `post_create`, and goes straight to the landing (`ship.Land`) with its usual
   conflict hook: `review ⏭ skipping the review session and the gate re-run …`.
   The landing refetches and replays onto the latest base, as every landing does.
   It does not re-run the Gates after a clean replay, which is also what the
   review's own landing does: CI on the PR covers the new base. A content
   conflict still gets the resolution session and its re-gate, which is why the
   worktree is provisioned. The landing's verdict maps as it always has, and a
   landing the network stops again is recorded as ship pending again.
5. **A failed landing leaves the covered tip.** The landing's replay re-picks
   every commit with the clock's committer date, so it rewrites the tip even
   onto an unchanged base whenever a second has passed. The daemon's
   committed-fix recovery, which follows the no-PR run with the same landing,
   puts the branch back on the tip the Gates covered when its push fails:
   nothing reached origin, and the record over that tip has to keep matching
   HEAD. Before #536 a recovery that met the same outage left the branch on the
   rewritten tip, and the next run took the whole pipeline. The review's own
   landing needs no such step: it records ship pending over the tip it leaves.
6. **No new push retry.** git's remote calls already retry with exponential
   backoff inside a bounded budget (`internal/git`, BEH-403). A failure that
   outlasts it is left to the next run, which now costs a landing, not a
   pipeline.

## Alternatives considered

- **Record ship pending on any push failure.** A remote that refuses the push
  refuses it again on every run. With no session to change the branch, the
  ticket would bounce through cheap, failing landings until the breaker tripped.
  The network is the one cause a later run can expect to have cleared.
- **Re-run the Gates whenever the replay moved the base.** The review's own
  landing pushes a cleanly replayed branch with no re-gate, and CI gates the PR.
  Re-gating only on the resumed path would make it stricter than the path it
  resumes, and would put back most of the cost this ADR removes.
- **Have the committed-fix recovery retry later.** It runs right after the failed
  run, usually still inside the outage, and the next dispatch of the ticket is
  the natural retry.

## Consequences

- A network outage during the landing costs one `post_create` and a landing on
  the next run, not an implementation session, a review session and a Gate
  re-run. It also cannot file a resumed session's follow-ups a second time.
- To force the whole pipeline over a ship-pending branch, delete
  `review-verdict.json` from the ticket's log dir.
