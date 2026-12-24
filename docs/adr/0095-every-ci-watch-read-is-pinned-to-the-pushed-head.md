# ADR-0095: Every CI watch read is pinned to the pushed head

- Status: Accepted
- Date: 2026-12-24
- Extends: ADR-0069 (CI still pending past the poll budget is unknown, not red),
  ADR-0075 (a GitHub server error on the checks poll is retried)

## Context

The CI watch reads a PR by branch: `gh pr checks <branch>` for its checks and
`gh pr view <branch>` for its mergeability. GitHub moves the PR to a pushed
commit asynchronously. Until it does, both reads answer for the head before the
push.

In #515 pr-doctor pushed a conflict-resolved head. The old head was green,
because it still carried an earlier CI fix, and it conflicted with main. The
resolution had dropped that fix. Eighteen seconds after the push the watch read
"CI is green" and "conflicts with base", both about the old head, and went on
to rebase. The pushed head's own CI, once it ran, was red. Only the CI fix loop
waited for a run on the new head (`AwaitHeadRun`, BEH-493). The watch's first
poll, after a conflict push, did not.

In #517 a fix was pushed, and one `gh run list` call in `AwaitHeadRun` timed
out. `AwaitHeadRun` returned on the first error, and the run log read "CI did
not go green". CI had not failed. Its result was never read.

## Decision

1. **The checks poll is pinned to the branch's local HEAD, the commit last
   pushed.** Before each `gh pr checks`, the poll reads the PR's `headRefOid`.
   While that is not the pushed commit the poll keeps waiting, and it never
   returns the old head's checks. A stale head is not "no checks yet", so the
   no-checks grace (#101) never passes a PR on it, and the grace counts from
   when GitHub caught up with the pushed head. A PR that never moves runs
   the poll to its budget: Pending, unknown, not green.
2. **An empty check list is no checks yet**, the same as gh's "no checks
   reported". It is not a green.
3. **A green after a fix waits for the checks the fix answered.** Each check
   that failed must be back on the fix's head before a pass counts. One fast
   check that passed alone is not the whole CI. A red on the new head is
   returned as it stands.
4. **The mergeability read is pinned the same way.** A verdict GitHub
   computed for another head reads as UNKNOWN, which the merge poll already
   waits through. An old head's conflict never starts a rebase.
5. **`AwaitHeadRun` retries a read that got no answer from GitHub**, as the
   checks poll does (ADR-0075): up to five in a row, one interval apart, within
   the poll budget. If GitHub stays unreachable, the outcome is Pending with
   `Unreachable` set and narrates "CI state unknown (not a red CI): …". As with
   a poll timeout (ADR-0069), the run that pushed the fix ships, and the next
   poll reads the pushed head's CI before it launches any fix session.

## Consequences

- Each checks poll costs one more `gh pr view` call.
- A pushed head whose failed check's workflow no longer runs, for example one a
  `paths` filter now skips, waits out the poll budget as Pending instead of
  passing. That costs time, but it is never a false green.
