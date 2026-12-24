# ADR-0092: A CI fix an infra-killed gate held back is saved, and the PR backed off

- Status: Accepted
- Date: 2026-12-23
- Extends: ADR-0077 (a saved conflict resolution), and the saved resolution of #252
- Related: ADR-0084 (a CI fix's gate killed twice is inconclusive)

## Context

The PR loop pushes a CI fix only once every Gate passes over it. When a Gate
is killed on its run and on its re-run, usually because the host is short of
memory, the harness calls the red infra, not a test failure (#472). It still
pushes nothing, and that is right: the Gate never finished.

A conflict resolution held back that way is saved under
`refs/harness/resolved/<slug>/<head>`, and the next run re-gates it (#252). A CI
fix was not. The run removed the clean worktree, and the next checkout reset the
branch to origin's tip, so the commit was lost. About ten seconds later the
loop started the same PR at the same head again. It provisioned, watched CI and
re-ran the failed checks, and a new CIFix session made the same fix byte for
byte. Then the Gate was killed again. Two cycles made the same commit twice,
pushed nothing and ran two retrospectives (#500).

## Decision

**A committed CI fix that a Gate the environment failed twice held back is saved.
The next run at that head re-gates only the saved fix, and the loop backs the
PR off first.**

- **Held.** A Gate over the fix, on the branch or merged with origin/main, that
  ends red with an infra cause on its re-run (`GateResult.Infra`) holds the fix.
  The watch ends there. The merge gate's red is not a refusal handed to a
  second CIFix session, because the fix is already made. A Gate killed on its
  run and its re-run is not a hold: ADR-0084 makes it inconclusive, and the
  Gates after it judge the fix. What holds it is any other infra cause, such as
  a download failure or the toolchain bootstrap failing.
- **Saved.** The run saves the worktree's HEAD as
  `refs/harness/pending-fix/<slug>/<head>`, keyed on the polled head. It
  replaces any fix saved for another head. With the ref in place, removing the
  clean worktree loses nothing.
- **Backed off.** The run's result names the Gate (`Result.InfraGate`). The
  Source then skips the PR at that head for `InfraCooldown` (30 minutes). It
  narrates the skip once, and run.jsonl says the run backed off. A new head is
  worked at once. The cooldown is kept in memory: after a daemon restart, the
  first run at that head only re-gates. The attempt stays spent, so a host that
  keeps killing the Gate hands the PR to a human once its budget is gone.
- **Re-gated.** The next run at the same head, when it has no recovery checkpoint
  to resume, finds the saved fix that sits on the head. It runs no CI watch and
  no CIFix session. It moves the branch to the fix and gates it as a session's
  fix is gated, on the branch and merged with origin/main:
  - green: it pushes the fix, drops the ref and ships. The next poll judges CI on
    the new head.
  - killed again: the fix stays saved, and the PR is backed off again.
  - red for real: the ref is dropped, the branch goes back to the head, and the
    run works CI afresh.

## Consequences

- An infra-held fix costs one gate run per cooldown, not a provision, a CI
  re-run, a session and a retrospective.
- The security-alerts loop shares `GatedCI` and its hold, but saves nothing yet.
  It keeps today's behaviour.
