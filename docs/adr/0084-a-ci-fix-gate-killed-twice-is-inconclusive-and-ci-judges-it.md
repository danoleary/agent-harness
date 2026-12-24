# ADR-0084: A CI fix's gate killed twice is inconclusive, and the PR's CI judges it

- Status: Accepted
- Date: 2026-12-22

## Context

A CI watch's fix must pass every Gate host-side before it is pushed (#259). A
gate killed on its run is re-run once after 30s, and since #472 a gate killed
again on its re-run is narrated as infra, `gate killed twice (likely OOM)`. It
was still red, so the fix was refused.

The sandbox has about 4 GB of memory, and a type-aware lint pass is killed
there often, on the untouched base as much as on a fix. In #499 an auto-fix
regenerated a generated file, which was the whole fix for the red CI check. The
host gate's lint was killed twice, the fix was refused, and the PR stayed red.
The next run repeated the CI watch and the auto-fix session, and met the same
kill. Any CI fix can be blocked this way, by memory alone, whatever its diff.

## Decision

**In the CI watch's gated fix (the PR loop and the security-alerts loop), a
gate killed on its run and its re-run is inconclusive, not red. The gates after
it still run. If none of them is red, the fix is pushed, and the PR's own CI,
which runs the same checks on a larger runner, is the inconclusive gate's
verdict.**

- **Only a kill.** Only a gate whose run and re-run were both killed (SIGKILL
  or an out-of-memory kill) is inconclusive. Any other red, infra or not,
  still refuses the fix.
- **The gates after it run.** The gates stop at the first red, so a killed
  gate would otherwise leave the rest unchecked. Each later gate still has to
  pass, on the branch and merged with origin/main.
- **Recorded.** The run log says `⚠ gate "…" is inconclusive` when the gate is
  passed over, and `⚠ pushing auto-fix N without the verdict of gate "…"` when
  the fix is pushed. The PR loop posts one PR comment listing those gates.
- **Elsewhere, unchanged.** The ticket loop's review gate and a conflict
  resolution's re-gate still hold over a gate killed twice (#472). Neither has
  a red CI check to fix, and the push there opens or rewrites the PR that CI
  then judges. The review gate re-runs such a gate host-side once more
  instead of re-launching the review over it (ADR-0090). A conflict re-gate
  does run the gates after the killed one, though, and still holds (ADR-0093).

## Alternatives considered

- **Gate the base, and push when it is killed the same way.** That costs
  another run of the gate that just died twice, under the same memory, and a
  kill on the base still says nothing about the fix. The PR's CI answers the
  question on a runner that can finish the gate.
- **Skip the lint gate when the fix touches only files the lint configs
  ignore.** That needs the harness to read each Consumer's lint configs. The
  `skip_when_only` gate key already lets a Consumer say this (#221).

## Consequences

- A CI fix is no longer refused for the host's memory. A fix that really
  breaks the killed gate goes red on CI, and the watch's next attempt works
  from that CI log as it does for any red.
- A gate the Consumer's own diff makes too large to run (a type graph that
  grows past memory) is first reported by CI, not by the host.
- The security-alerts loop pushes past such a gate too, but only its run log
  records it: it posts no PR comment.
