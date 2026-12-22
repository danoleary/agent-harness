# ADR-0082: A changed-scope gate is gated on the base over what main changed since the last green base

- Status: Accepted
- Date: 2026-12-22
- Extends: ADR-0036 (a red base holds dispatch), ADR-0072 (a diff-scoped gate on the base)

## Context

ADR-0036 has the implementation stage gate the untouched base before the
session, so a red main is caught once rather than repaired in every branch cut
from it. herd's unit and Storybook gates are changed-scope: they run only what
the diff against origin/main reaches (`--changed origin/main`). On the untouched
base that diff is empty, so each printed that no test reaches the diff, ran 0
tests, exited 0 and was recorded as a pass. The run said `base passes its gates`
though neither gate checked anything. A main red in a unit test or a story was
not caught there. It surfaced first on the host gate re-run of whichever
branch's diff reached the broken test, which is the cost the base gate exists to
prevent (#497).

ADR-0072 already defines a diff-scoped gate (its command names `origin/main`,
or it sets `base_command`) and the `base_command` key that runs one over given
paths, for the PR loop's red-base check.

## Decision

**The base gate runs a diff-scoped gate's `base_command` with `{paths}` the
paths main changed since the last base the ticket loop gated green. When it
cannot, it skips the gate and logs it as vacuous on base, not passed.**

- **Last green base.** Each green base verdict the implementation stage records
  also marks its SHA as the last green base, in `last-green` beside the
  per-SHA verdicts. Commits since then are the ones nothing has gated yet.
- **The run.** `{paths}` is `git diff --name-only <last green>...HEAD` in the
  fresh worktree, shell-quoted. A red there is a red base, confirmed by a re-run
  and recorded like any other (ADR-0036).
- **Skipped: vacuous on base.** With no `base_command`, no earlier green base,
  an unreadable diff from it, or no changed paths, the gate is not run. The log
  says `base gate "…" skipped: vacuous on base` and why.
- **Ran nothing.** A gate scoped behind a wrapper (`make test-changed`) that
  passes on the base but whose log says it ran zero tests is logged
  `ran no tests on the base: vacuous on base, not passed`.
- **The green line names them.** A green base with any such gate logs
  `passes its gates it could check — not checked on it: …`, not `passes its
  gates`.
- The choice per gate is `base_command`: set it to have the gate checked on the
  base, leave it unset to have it skipped. No new key.

## Alternatives considered

- **A per-gate `base_gate = false` or `base_gate_scope` key.** `base_command`
  already says how to run the gate over given paths, and its presence already
  marks a gate diff-scoped. A second key would say the same thing twice.
- **Diff from the last base gated at all, red ones included.** Commits between
  the last green base and a red one would then never be gated by a
  changed-scope gate. The last green base is where nothing is known broken.
- **Only relabel the pass.** That stops the log claiming a check that never
  ran, but a main red in a story is still caught only on a branch.

## Consequences

- A Consumer that adds `base_command` to a changed-scope gate gets it checked
  on every base after the first, over the commits that landed since the last
  green one. The first base the harness gates has no diff to run from.
- The green base verdict still says nothing of a diff-scoped gate to the PR
  loop's red-base check (ADR-0072), which compares one over the branch's paths
  anyway.
- Two loop instances gating two bases at once may leave the older as the last
  green. The next base's diff then reaches further back, which checks more.
- The zero-tests patterns are text, as in ADR-0072.
