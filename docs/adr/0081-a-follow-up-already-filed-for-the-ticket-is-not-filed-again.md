# ADR-0081: A follow-up already filed for the ticket is not filed again

- Status: Accepted
- Date: 2026-12-22
- Amends: ADR-0070 (follow-ups take the findings path's dedup)

## Context

ADR-0070 files each follow-up an implementation session names in
`/findings/blocked.json` as a ticket linked to the worked one, through the
findings path. That path catches an exact key or title match and, when the
semantic matcher is wired, a reworded one. Otherwise it only flags a close
token-overlap match as a probable duplicate and files it anyway, because the
overlap heuristic may be wrong and a missed finding costs more than a duplicate
(#65).

In #491 a ticket that had already filed a follow-up was dispatched again. The
resumed session saw the open work in the branch's handoff commits, could not
see that a ticket already covered it, and asked for the same follow-up under a
reworded title. The filer logged `probable duplicate … filing anyway, flagged`
and filed a second ticket, which a person then had to find and close.

## Decision

**The envelope tells a session the follow-ups its ticket already filed, and the
filer skips a follow-up that reads as a twin of one of them.**

- **Recognising a filed follow-up.** A follow-up's body already carries the
  footer `Follow-up the implementation session of <ticket> asked for`. It now
  has one writer and one reader, `findings.FollowUpFooter` and
  `findings.ExtractFollowUpOf`. Each tracker adapter's `SearchFindings` reads it
  into `ExistingFinding.FollowUpOf`. The reader ignores the emphasis marks, so
  follow-ups filed before this change are recognised too.
- **The envelope.** The implementation stage looks up the open follow-ups filed
  for the ticket (`Router.FollowUpsOf`). Every implementation envelope lists
  their titles after the blocked-marker protocol and tells the session not to
  ask for them again under any title. A failed lookup narrates and lists none.
- **The filer.** A follow-up (Kind `follow-up`) whose key or title closely
  matches, by token overlap, an open follow-up of the same ticket is skipped,
  with the narration `finding ⏭ follow-up "…" not filed — already filed for
  <ticket> as <issue>`. A follow-up filed earlier in the same marker counts. A
  close match against any other open ticket still files flagged, as before, and
  a finding that is not a follow-up is never skipped this way.

## Consequences

- A re-dispatched ticket no longer files a second ticket for a follow-up it
  already filed, even when the session words it differently.
- Here, ADR-0070's "flag, not skip" no longer holds. The shared parent is what
  makes the overlap heuristic trustworthy enough to skip on. If the heuristic is
  wrong, a genuinely new follow-up is lost to the tracker, but its title stays
  in the run log and in the session's `blocked.json`.
- A follow-up whose earlier twin was closed files again: only open tickets
  count, as for every other finding.
