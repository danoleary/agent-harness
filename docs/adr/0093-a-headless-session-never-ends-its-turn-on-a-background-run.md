# ADR-0093: A headless session never ends its turn on a background run, and a resolution whose run was killed is unverified

- Status: Accepted
- Date: 2026-12-24

## Context

The envelope's background-wait steer (#426, ADR-0009) told every session to
rely on a background command's completion notice and end its turn rather than
poll. That advice fits an interactive session, which the notice wakes. Every
session the harness runs is headless (`claude -p`): it ends at its last
end_turn, and no loop resumes it. The pinned CLI then kills a background shell
still running after a 5 s grace (`print wind-down: killing background shell`),
and a run still going at stream close at teardown.

In #501 a pr-doctor conflict-resolution session ran the tests of the packages
it touched. A move-heavy replay touched many test files, so the run passed the
CLI's 10-minute foreground limit and was moved to the background. The session
ended its turn to wait for it. The CLI killed the run (`task_updated` status
`killed`, then `task_notification` status `stopped`), and the session exited
0. The harness logged `conflict resolved`. On the host the first Gate was
SIGKILLed twice, and since the gates stop at the first red, the unit gate after
it never ran. Nothing tested the resolved tree, and the run log did not say so.

## Decision

**A session never ends its turn while a background command runs; it waits in
the foreground. The harness reads a run killed at session end off the stream,
and a conflict resolution whose session lost one is logged as unverified. A
conflict re-gate runs the gates after a gate killed twice.**

- **The steer.** The background-wait steer, on every Stage, says the session
  is headless and that a background command still running when it ends its
  turn is killed. It must run a narrower command in the foreground, or wait
  with a Bash call running an until-loop on the run's output file, bounded
  under the 10-minute limit and called again until the run ends. The `tail -f`
  Monitor warning of #426 stays.
- **A test budget.** The conflict-resolution prompt (both variants) says to
  run the narrowest test pattern over the resolved hunks that finishes in
  under 10 minutes, and to wait for a run that is moved to the background
  anyway.
- **Lost runs.** `stream.BackgroundTasks` follows the session's `local_bash`
  runs and `local_agent` subagents (not ambient ones) through `task_started`,
  `task_updated` and `task_notification`. A run killed or stopped with no
  assistant turn after it, or still in the background when the stream closes,
  is lost. A session that stops its own run takes a turn after, so that run is
  not lost. `session.Outcome.LostBackground` names the lost runs.
- **Unverified.** `verify.RebaseResolution` still accepts such a resolution on
  ground truth, but marks it `Unverified`, and the run log says `⚠ conflict
  resolution unverified …` with the lost run, not `conflict resolved`. The
  host re-gate still decides the push.
- **The gates after a kill.** The re-gate over a resolved conflict, and over a
  saved resolution, runs past a gate killed twice as ADR-0084's CI fix does.
  Unlike there, the kill still holds the push (#472). A later gate's red is
  the result, the branch's red. With none, the hold is the kill's, as before.

## Alternatives considered

- **Keep the steer only for sessions with a resume loop.** No session the
  harness runs has one, so the old advice was wrong for all of them.
- **Fail an unverified resolution.** Its ground truth is sound and the host
  re-gate runs the same checks the session meant to. Failing it would discard
  a correct resolution and pay for a second session. Naming it in the log is
  enough, with the re-gate as the check.
- **Push past the double kill, as ADR-0084 does for a CI fix.** A resolution
  has no red CI check whose verdict the PR's CI gives, and the push rewrites
  the PR. Running the later gates gives the resolved tree its tests without
  changing that.

## Consequences

- A session waiting on a long run spends its turns in a bounded loop rather
  than ending, so the wait counts against its time cap as active work.
- The stream signal reads only the event shapes the pinned CLI emits. A CLI
  that renames them leaves a lost run unflagged, and the resolution is logged
  as resolved, as it was before.
- Other Stages exit 0 over a lost run as before; only the conflict
  resolution reads `LostBackground` today.
