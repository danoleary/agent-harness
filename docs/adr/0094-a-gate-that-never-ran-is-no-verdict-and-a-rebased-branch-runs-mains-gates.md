# ADR-0094: A gate that never ran is no verdict, and a rebased branch runs main's gates

- Status: Accepted
- Date: 2026-12-24
- Extends: ADR-0022 (a branch image that fails to build stops the run),
  ADR-0057 (the gate list is re-read from origin/main after a rebase)

## Context

ADR-0022 runs a branch's `post_create` and gates in an image built from the
branch's own sandbox Dockerfile. If that image cannot be built, nothing launches
and the command's result is exit 125. In #507 the PR loop met exactly that. The
build failed after a few minutes, and the run log held only its exit status.
`post_create` exited 125, and the run went on with a warning. The CI-fix session
ran in the checkout's image, with no dependencies installed, and committed a
fix. The host gate over it ran in the branch image, which did not exist, exited
125, and was classified as a test failure. The fix was not pushed, so the next
run would repeat the session.

#509 hit the other code that means a gate never ran. A run loads its gate list
from origin/main's `config.toml` once, at its start (ADR-0057). Its pre-push
rebase moved the branch onto a main that had removed a gate and deleted the
gate's script. The re-gate still ran the removed gate, which exited 127. That was
read as a test failure, so the base was gated and re-run to confirm it red, and
nothing was pushed.

Exit 125 is docker's: the container never started. 127 and 126 are the shell's:
it never found, or never could execute, the command. None of them is a verdict
the gate's command gave on the tree.

## Decision

**A gate that never ran is infra, never a test failure. A branch image that
fails to build stops the run before any session. A tree that stands on
origin/main is gated with origin/main's gate list as it is now.**

- `fix.GateResult.NeverRan` holds for a red gate whose outcome is exit 125, a
  branch image that could not be prepared (`session.Outcome.ImageFailed`, which
  `hostio.Runner.Shell` sets), or exit 127 or 126. `Infra` names the cause
  (`the gate could not start`, `gate command not found`). Such a gate is not
  re-run, and it counts as `Environmental`. So a base gated with it records no
  verdict and files nothing, a re-gate after a conflict resolution is held
  without blaming the branch or gating the base, and the review stage neither
  re-launches its session over it nor calls it red.
- A CI fix whose gate never ran is not pushed: there is no verdict. The watch
  gets a plain error saying the gate could not run and the fix stays committed
  on the branch. That error is not `ci.ErrFixRefused`, so no further fix session
  is launched to meet the same gate.
- `fix.Env.Provision` and the review stage's prep stop when the branch image
  failed to build, with `branch sandbox image build failed`, before any session
  launches. The PR and security-alerts loops carry the reason as the run's
  error. We did not fall back to the checkout's image for the gates. That would
  gate a Dockerfile change in the image it replaces, which is #61's red
  (ADR-0022).
- A build's docker output goes to a step log in the run's log dir as well as to
  stderr (`sandbox.PreflightConfig.BuildLog`). A failed build's error names the
  file and carries its last 20 lines, so the narration of the failure puts the
  cause in `run.jsonl`.
- A `post_create` that ran and failed still only warns. A fix session's
  envelope (CIFix, RebaseFix, SecurityFix) now says the worktree is not
  provisioned, names the command and its exit, and warns that an offline
  install can fail when the branch changes the package manager's version.
- A conflict resolution's re-gate, any gate of origin/main alone it leads to,
  the re-gate of a resolution an earlier PR-loop run saved, the gate over a fix
  the scoped review of a resolution committed, and a CI fix's merge gate run the
  gate list `config.CommittedGates` reads from
  origin/main as the last fetch left it. Each of them gates a tree that stands on
  origin/main. The run log names each gate the list dropped, added or changed.
  `fix.Conflict.Regate` takes the `fix.Env` to gate through for this reason. A
  list that cannot be read keeps the one the run started with, with a warning.
  The gate list is never read from the rebased tree itself: a session can write
  that tree, and ADR-0057 runs no command from a file a session can write.

## Consequences

- A gate script that exits 127 by itself, for example because a tool it calls
  is missing, is now infra too. A branch that deletes a gate's script without
  removing the gate from config gets no red from the host gate. The push still
  waits on a verdict, and CI runs the same gate.
- A PR whose own Dockerfile does not build is no longer fixed by the PR loop:
  each attempt stops at provisioning and spends an attempt, until a human fixes
  the Dockerfile or the attempts run out.
- The fix commit a CI fix made over a gate that never ran is still on the local
  branch only. The next checkout of the PR resets the branch to origin's tip,
  so a later run repeats the session. Carrying such a commit over is not done
  here.
- The agent sessions still run in the checkout's image when the branch image
  builds (ADR-0022). Only the failure case changed: a session is never launched
  for gates that have no image.
