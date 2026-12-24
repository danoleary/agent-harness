# ADR-0087: An umbrella whose sub-issues are all done is not dispatched

- Status: Accepted
- Date: 2026-12-22
- Extends: ADR-0056 (a ticket skipped as already merged on main leaves the queue)

## Context

An umbrella ticket defers its work to sub-issues, which the tracker adapters
fetch host-side and the prompt inlines (BEH-619). They fetched each child's
title and body but not its state, and the prompt told the session to implement
every child. In #498 every child of an umbrella had already merged under its
own number. The harness still claimed the umbrella, provisioned its worktree
(about a minute of post_create), gated the base (about two minutes) and
launched a sandbox. The session spent its time confirming each child and
stopped as already resolved. Earlier umbrellas did the same. The own-key scan
(`TicketAlreadyOnMain`) cannot catch this: the commits name the children, not
the umbrella.

## Decision

**Each sub-issue carries whether the tracker reports it done. An umbrella whose
every child is done is skipped before the claim, as `ChildrenResolved`. One with
only some done is dispatched, with those marked done in the prompt.**

1. **Done** is the tracker's completed state, not merely closed: on GitHub a
   closed issue whose `state_reason` is `completed` (or absent, on an issue
   closed before GitHub recorded one); in Linear a state of type `completed`;
   in Jira a status in the `done` category. A child closed as not planned, as
   a duplicate or canceled did not deliver its work under its own number, so
   it is not done.
2. **The stage.** Beside the own-key scan, and like it overridden by
   `--force`, the implementation stage returns `OK` with `ChildrenResolved`
   and the children's keys in `Result.ResolvedWhy`. No claim, no worktree, no
   base gate, no session. A selected run writes a plain no-work record
   (ADR-0053), so selection passes over the umbrella until main moves or the
   ticket changes.
3. **The pipeline, the loop and the breaker** treat it as `AlreadyOnMain`: the
   slice ends at implementation and exits 0, the loop keeps the claim, labels
   the ticket blocked and comments the children, recommending close, and the
   breaker is neutral.
4. **The prompt.** A done child is listed as done, without its spec, and the
   session is told to implement every child not marked done.

## Considered

- **Close the umbrella.** As in ADR-0056, the tracker port has no Done
  transition, and an umbrella's body can ask for work beyond its children. A
  human confirms.
- **Record the verdict like a resolved-on-main one (ADR-0073).** There is no
  commit to check main for. The children's state is the tracker's, and a
  child reopened later changes neither main nor the umbrella's fingerprint, so
  the record lasts only until main moves; the next run re-reads the children.
- **Omit done children from the prompt.** The session would not know the
  umbrella's full shape, and could re-file or re-implement a missing piece.
  Listing them as done costs a line each.

## Consequences

- An umbrella whose children all merged costs one tracker read per child, not a
  provision, a base gate and a session.
- Fetching a ticket now reads each child's state: one more field on the GitHub
  and Jira child requests and the Linear query, no extra request.
- Where no blocked label holds the ticket, each move of main dispatches the
  umbrella into the same skip again, which costs a fetch and a comment.
