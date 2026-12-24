# ADR-0089: A CI fix is tested for conflicts before its gates, and a conflict the PR head already had does not drop it

- Status: Accepted
- Date: 2026-12-24

## Context

A CI watch's fix must pass every Gate on the branch and merged with
`origin/main` before it is pushed (#259). The merge was built only after the
branch gates, and a conflict there refused the fix outright.

In #508 a fix touched one file and merged cleanly, but `origin/main` had moved
during the session, and the PR head from before the fix conflicted with it in
three other files. The harness ran about 20 minutes of gates, all green, and
then threw the fix away over a conflict the fix did not cause. Each later run
repeated the session and the gates and pushed nothing.

In #518 a fix session committed its fix and then hit its time cap during a
long verification run (exit 137). The harness read the session's exit code as
the verdict and never gated or pushed the committed fix.

## Decision

**In the CI watch's gated fix (the PR loop and the security-alerts loop):**

- **Test the merge first.** After the session, `origin/main` is fetched and
  the fix's HEAD is tested against it with `git merge-tree --write-tree`,
  before any gate runs. A conflict there is the fix's when the PR head from
  before the fix merges cleanly, and the fix is then refused with no gate run.
- **A conflict the PR head already had does not drop the fix.** When the PR
  head from before the fix already conflicts, the fix is gated on the branch
  alone, since its merge cannot be built, and pushed. The watch then ends
  without waiting for CI (`ci.ErrPushUnwatched`), because GitHub runs no CI on
  a conflicting PR. The next run finds the PR conflicting and resolves it, and
  its re-gate checks the fix along with the resolution. A session that changed
  no code has nothing to push over such a conflict.
- **Say where the conflict is.** Each conflict message says which of the
  conflicted files the fix touched, or that it touched none of them.
- **The exit code is not the verdict.** A fix session that exits non-zero,
  its cap kill included, after committing past its start over a clean tree
  has those commits gated as a finished session's would be. A spending-cap
  abort, a session that committed nothing, and one that left work
  uncommitted still fail as before. The CIFix prompt tells the session to
  commit before a long verification run.

## Alternatives considered

- **Resolve the conflict in the same run, then gate once.** That needs the
  watch to hand the run back to the conflict path partway through, with the
  fix's commits under the resolution. Pushing the gated fix and letting the
  next run's existing conflict path resolve it gets the same result with no
  new control flow, and the fix is on origin in the meantime.
- **Skip the gates and push the fix over a pre-existing conflict.** CI cannot
  check it until the conflict is resolved, so the host gate is the only check
  the fix gets before the push.

## Consequences

- A fix over a PR head that already conflicts is pushed without being
  checked merged with `origin/main`. The resolution's re-gate is that check.
- A fix that causes its own conflict costs about a second instead of a full
  gate run.
- A fix session killed after committing no longer loses its fix; a session
  killed with a half-made commit has it gated, and a red gate refuses it.
