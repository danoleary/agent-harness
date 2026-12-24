# ADR-0096: A red re-gate the PR head already had does not hold a conflict resolution

- Status: Accepted
- Date: 2026-12-24
- Amends: [ADR-0048](0048-a-red-re-gate-over-a-red-base-holds-the-pr-instead-of-blaming-it.md) (adds the comparison against the PR's own pre-merge head)

## Context

pr-doctor merged `origin/main` into a human's PR, and the session resolved the
one file git stopped on. The re-gate over the merge then went red on the
changed-scope unit gate. The red-base check (ADR-0048) was inconclusive,
because that gate selects nothing on `origin/main` alone (ADR-0072). So the
branch took the blame, nothing was pushed, and the merge was saved for the next
run to re-gate (#252).

The resolution was not at fault. The PR changes a data file that an existing
test reads, and that test fails at the PR's own head before any merge. CI on
the PR head was red the same way (#523). The conflict path compared the merge
only with `origin/main`, never with the PR head. So a PR that is red on its own
changes could never have its conflict resolved: every later run re-gated the
saved merge, hit the same red and saved it again.

## Decision

**When the re-gate over a resolution is red, and the base is not found red,
the harness gates the PR's pre-merge head alone on the Gate that failed. If
the head fails that Gate too, the resolution is pushed, and the log says the PR
was red before the merge.**

- **When.** `fix.Conflict.Head` names the PR head. pr-doctor sets it, for a
  merge and for a rebase. The review stage sets none: its branch passed its own
  gates, so its red re-gate is always the resolution's. An environmental red,
  on the re-gate or on the head, is no verdict, and the red stays the
  resolution's.
- **The check.** `fix.Env.RedHead` checks the head out alone in a throwaway
  detached worktree (`git.Worktree.TrialBase`), provisions it, and runs only
  the failed Gate, under the `headgate` label. The scope matches the re-gate.
  A gate that is not diff-scoped runs as configured. A diff-scoped gate also
  runs as configured, and it scopes itself by the head's own diff against
  `origin/main`. A diff-scoped gate with a `base_command` runs that command
  over the paths the resolved branch's diff touches, which are the targets the
  re-gate selected. The red-base check runs first, as before.
- **Same Gate.** The comparison is by Gate, as the red-base check's is, not by
  individual test.
- **Outcome.** `ConflictResult.HeadRed` names the head and its red run, and
  `OK` is set. pr-doctor pushes the resolution, saves nothing, and logs
  `PR head red before merge, resolution not at fault` with the Gate's name.
  The PR's CI, and the CI watch's fix, then judge the red the PR already had.
  A resolution an earlier run saved gets the same check when it is re-gated, so
  a merge saved before this change is pushed on its next run, not re-gated
  forever.

## Alternatives considered

- **Stop with a verdict and save nothing.** The conflict would stay
  unresolved, and GitHub runs no CI on a conflicting PR, so the PR's own red
  could not be worked either. Pushing resolves the conflict and leaves the red
  where it was before.
- **Compare failing test names.** That would tell apart a resolution that adds
  a second failure to the same Gate. But it needs a parser for each test
  runner, and the PR's CI shows any extra failure anyway.

## Consequences

- A red re-gate that is not the base's costs one more `post_create` and one
  Gate run over the head.
- A resolution that breaks something in a Gate the PR head already fails is
  pushed. The PR's CI shows that failure, beside the one the PR already had.
