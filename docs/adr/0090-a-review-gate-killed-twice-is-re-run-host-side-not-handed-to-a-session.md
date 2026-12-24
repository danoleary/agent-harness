# ADR-0090: A review gate killed twice is re-run host-side, not handed to a session

- Status: Accepted
- Date: 2026-12-24

## Context

After the review session, the host re-runs the Gates. A red gate over a clean
tree re-launches the review once, handed the gate's log tail (#111, #400). A
gate killed on its run and on its re-run is narrated as infra, `gate killed
twice (likely OOM)` (#472), and ADR-0084 left the review gate holding the push
over one.

It still took the re-launch. In #504 the review had handed off a clear verdict
and the lint gate was SIGKILLed twice. The re-launched session spent about 13
minutes of its cap on a kill it could not fix: it re-ran the gate, sampled
memory by hand, made a temporary commit and checked the base out over its tree
to measure the base. It concluded what the harness had already logged, and the
host gate then passed on its next run.

## Decision

**A host gate killed on its run and its re-run after the review does not
re-launch the review. The harness waits 120s and re-runs that gate and the
gates after it host-side once more, then decides again.**

- **Green** pushes, as any green gate does.
- **A real red** (not a double kill) takes the red-gate re-launch, handed that
  red's log.
- **Killed again** holds the push and keeps the worktree, as #472 left it. The
  next run re-gates the branch.
- **The gates before it** passed over the same tree, so they are not run again.

## Alternatives considered

- **Push with an infra note, for the PR's CI to judge, as ADR-0084 does for a
  CI fix.** The review stage opens the PR, so this would ship a branch with an
  unchecked gate to a reviewer. A CI fix answers a red CI check the PR already
  has, and CI runs again on the push.
- **Gate the base and push when it is killed the same way.** ADR-0084 rejected
  it: another run of the gate that just died twice, and a kill on the base says
  nothing about the branch.
- **Keep the re-launch, and tell the session the red is an infra kill.** The
  session still cannot change the host's memory, and its cap is spent waiting
  for a re-gate the harness can run itself.

## Consequences

- A ticket whose gate meets the sandbox's memory ceiling no longer pays for a
  second review session, and no session is pushed into checking the base out
  over its tree.
- A gate killed on every run costs four gate runs and about 2.5 minutes of
  waits before the stage gives up, against a whole session before.
