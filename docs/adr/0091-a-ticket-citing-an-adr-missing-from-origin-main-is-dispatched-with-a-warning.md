# ADR-0091: A ticket citing an ADR missing from origin/main is dispatched with a warning

- Status: Accepted
- Date: 2026-12-24
- Extends: ADR-0028, ADR-0055

## Context

A ticket told its sessions to follow named sections of an ADR by number. That
number was not on `origin/main`: it was the next free one, the ADR an umbrella
ticket planned. The implementation session and the review session each tried to
open it, found no file, and carried on without the design the ticket named as
its source. Neither said so. The implementation met a wording conflict only at
the end, through a guard, and chose its own wording, which the missing ADR had
probably settled (#502).

An umbrella ticket often cites a planned ADR, or one on an unmerged branch, and
every child dispatched before it lands builds against a design its session
cannot read. The session cannot fix that: it has no network, and the ADR is not
in its checkout.

## Decision

**At dispatch, the implementation and review stages check every ADR the ticket
cites as `ADR-NNNN` against `origin/main`. For each with no
`docs/adr/NNNN-*.md` there, they warn in the run log and name it in the
envelope. They never hold the ticket.**

- **Citations (`ticket.Ticket.ADRRefs`).** Every `ADR-NNNN` in the title or
  body, once, in order. A bare filename is not a citation: `Ticket.ADRFiles`
  already covers a ticket that names a new ADR's file (ADR-0034).
- **Check (`git.Checkout.MissingADRs`).** `git ls-tree origin/main docs/adr/`
  over the `origin/main` the stage last fetched. It fails open: a git error, or
  an `origin/main` with no ADR under `docs/adr/` (a project that keeps none
  there), names nothing.
- **Advisory and envelope.** The run log line is `⚠ <KEY> cites ADR-NNNN, which
  is not on origin/main — dispatching anyway, and the session builds to the
  ticket's acceptance criteria`. Every Implement variant and the
  Review envelope name the missing ADR and say the sandbox cannot fetch it. The
  session treats the ticket's acceptance criteria as the only spec, makes the
  smallest defensible decision where the ticket defers one to the ADR, and names
  the missing ADR and each such decision in its handoff. A ticket that asks for
  that ADR to be written still gets it, at the next free number.

## Alternatives considered

- **Hold the ticket until the ADR lands (#502's option a).** Safer for a ticket
  whose work turns on a design decision, but the harness cannot tell that ticket
  from one whose acceptance criteria stand alone, or from one that asks for the
  ADR to be written. A hold would stall every such ticket on a human with no
  sign of it in the selector. The warning names the hold as the operator's fix
  instead, as ADR-0028 does for open questions.
- **Have the session look for the ADR on other branches.** The session cannot
  fetch, and an unmerged branch is often not in its checkout.

## Consequences

- A child ticket of an umbrella still builds before the umbrella's ADR lands. Its
  handoff names the choices it made in the ADR's place, so review and the human
  merging it can check them against the ADR.
- A ticket that asks for a new ADR by `ADR-NNNN` gets the section too. It tells
  the session to write the ADR, so the work is unchanged.
- An ADR cited in another form (`ADR 0085`, a second number after a slash) is not
  checked.
