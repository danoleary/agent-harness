# ADR-0088: A replay keeps the branch's empty handoff commits

- Status: Accepted
- Date: 2026-12-24

## Context

The pre-push replay moves a branch onto origin/main with `reset --hard` and
`cherry-pick` (BEH-618). A bare cherry-pick halts on an empty commit, and
BEH-678 made the harness `--skip` every such halt inline. That treated two
kinds of empty commit alike: a commit that becomes empty because main already
has its change, and a commit that was empty from the start. The second kind is
a handoff commit. It is empty by design, and its message is what the review
and the PR read. The conflict-resolution session's prompt said the same: skip
an empty cherry-pick.

In #512 a first session made a content commit and an empty handoff that
described it, and the push failed. A resumed session found the work done and
added a second empty handoff: "already fixed, no new change", naming the first
commit by short SHA. The replay then conflicted. The resolution session skipped
both handoffs and amended the content commit with the last one's message, so the
branch shipped as one commit that described a non-event and named a SHA that
was no longer on the branch.

## Decision

**A replay keeps every commit that was empty from the start, with its own
message. Only a commit that becomes empty because origin/main already has its
change is skipped.**

- **The harness's replay** runs `git cherry-pick --allow-empty`, which keeps an
  initially-empty commit and still halts on a now-empty one, which the
  auto-skip loop drops as before. `--allow-empty` is in every git, unlike
  `--empty=` (2.45).
- **The conflict-resolution session** is told to replay with `--allow-empty`,
  that an empty commit whose message is the ticket's handoff is not redundant,
  and that every replayed commit keeps its own message: no squashing, and no
  commit reworded with another's message. A now-empty commit that carries a
  handoff message is kept with `git commit --allow-empty --no-edit`.
- **A resumed session's handoff** restates what the branch does, with its
  verification in a separate section, and cites no commit by SHA, because a
  rebase rewrites it.

The ticket also proposed that the harness rebuild the final commit message
from the first handoff that describes the change. That is not needed while the
replay keeps every handoff: the PR body lists every commit subject, and the
squash merge carries every body.

## Consequences

- A branch replayed more than once keeps each handoff. A harness CI re-run
  commit, also empty, is kept too; the squash merge folds it away.
- A branch with no net diff is still caught by the post-rebase empty-diff check
  (BEH-680), which compares trees, not commit counts.
