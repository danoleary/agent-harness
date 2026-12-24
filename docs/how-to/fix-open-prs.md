# Fix open PRs with `pr-doctor`

A PR can go red on CI, or start conflicting with `main`, after its review stage
has finished. The ticket loop does not watch CI: its review stage stops once the
PR is open (ADR-0063). The built-in `pr-doctor` loop is a second daemon that fixes
those PRs. It runs beside the ticket loop (ADR-0019). It replaces the `loop --prs` flag
of earlier releases.

## Run it

```bash
agent-harness loop pr-doctor --dry-run   # list the PRs it would work, and how; changes nothing
agent-harness loop pr-doctor             # run it in the foreground
agent-harness start pr-doctor            # or as a detached daemon (loop-pr-doctor.pid, loop-pr-doctor.log)
touch "$PROJECT_PATH/.agent-harness/STOP-pr-doctor"   # wind it down
```

It needs nothing beyond what the ticket loop needs: `gh` and `GH_TOKEN` on the
host. Run one PR loop per checkout. It logs to
`.agent-harness/logs/loops/pr-doctor/`, one dir per PR plus its own `loop.jsonl`;
follow it with `agent-harness watch --loop pr-doctor`.

Run it whenever the ticket loop runs. Without it, red CI on the ticket loop's PRs
waits for a human ([declare a loop](declare-a-loop.md#run-a-pr-loop-beside-the-ticket-loop)).

## Choose which PRs it touches

By default every open PR qualifies. A PR off your `branch_prefix` is worked as a
human's branch: `origin/main` is merged in and pushed normally, never rebased.

To work only the PRs that opted in, set the loop's `source.scope = "opted_in"`
([declare a loop](declare-a-loop.md)). A PR then qualifies if its head branch is
on your `branch_prefix` (the harness opened it), or if a human added the opt-in
label. The label is `agent-maintained` by default; set the loop's `source.label`
or `PR_LOOP_LABEL` to change it. Setting `source.label` alone also selects
`opted_in`. Whatever the scope, it never works:

- a PR from a fork, because it cannot push there;
- a PR into any base other than `main`;
- a PR labelled `blocked`;
- a PR whose branch is already being worked, either because the PR has the
  `in-progress` label or because a ticket-loop run working that branch's ticket
  is still live (a leftover worktree does not count);
- a PR whose head branch is checked out in another worktree of your checkout
  (say, one you opened in your editor or a Claude Code session) that cannot be
  removed without losing work: it has uncommitted changes, commits origin's
  head lacks, or it is your main checkout. git will not check out a branch
  twice. The skip names the worktree and the reason, in `--dry-run` and once in
  the loop's stream. It spends none of the PR's attempts, and the PR is worked
  on the first poll after you remove that worktree;
- a PR failing in a way its `source.when` leaves out.

A worktree that would lose nothing (clean, and its HEAD already on origin's
head for the PR) is removed by the loop on its next poll, and the removal is
logged. That includes a worktree you made yourself, along with any ignored
files in it, such as build output or a local `.env`. Leave something
uncommitted in a worktree you want to keep.

When your tracker is GitHub Issues, the loop uses your `in_progress_label` and
`blocked_label` names instead of `in-progress` and `blocked`.

## What it does to a conflict

The strategy depends on whose branch it is:

| Branch | Strategy | Push |
|---|---|---|
| On your `branch_prefix` (the harness's) | rebase onto `origin/main` | `--force-with-lease` |
| Opted in with the label (a human's) | merge `origin/main` into the branch | plain push, never forced |
| Under `dependabot/` (Dependabot's) | comment `@dependabot rebase`, once per head | none: Dependabot pushes its own rebase |

A human's branch is never rewritten, because someone else may have it checked
out. For the same reason, the CI watch does not reactively rebase a human's
branch.

Dependabot regenerates its lockfiles when it rebases, and force-pushes over
anything merged into its branch, so the loop runs no session on a Dependabot
conflict and spends no attempt on it. The comment carries a hidden marker naming
the head, so the loop skips the PR until Dependabot pushes a new head. If
Dependabot never rebases, check that the loop's GitHub account has write access to
the repository, since Dependabot ignores commands from other accounts. Red CI on a
Dependabot branch is fixed as on any other branch (#439).

On a harness branch the loop first replays the branch onto `origin/main` itself.
GitHub's merge ignores the ADR index's `merge=union`, so two ADRs added under one
number read as a conflict there and nowhere else. When the replay applies with
nothing unmerged, the loop renumbers the branch's clashing ADR, runs every Gate
and pushes, with no session. Only a replay that git stops on goes to a
conflict-resolution session, which is told the paths git left unmerged.

A resolution whose Gates went red is saved as a local ref, and the next run at the
same PR head re-gates it instead of resolving again. If `origin/main` has moved
since, the loop first replays the saved resolution onto it, then gates and pushes
it with no session. If that replay conflicts too, the session is given the saved
resolution to reuse. The run log always says whether a saved resolution was found
and what became of it (#479, ADR-0077).
A re-gate that is red where the base is not is compared with the PR's own head
from before the merge: the loop gates that head alone on the Gate that failed.
If the head fails it too, the PR was red before the merge, so the loop pushes
the resolution, saves nothing, and logs `PR head red before merge, resolution not
at fault`. Your CI and the CI watch then deal with the red the PR already had
(#523, ADR-0096).
The session is told your Gates and runs the auto-fixing counterpart of your
format check over the resolved tree before it stops, so a hand-merged hunk does
not fail the re-gate on formatting alone (#473). If your format check runs inside
a wrapper such as `make check`, give the project a `fmt` or `format` target or
script the session can find.

A conflict in a lockfile (`pnpm-lock.yaml`, `go.sum`, …) is not hand-merged. The
session cannot reach the package registry, so it resolves the manifests and takes
one side of the lockfile whole. Before any Gate, the loop runs `post_create` again
over every resolution that left a lockfile unmerged or changed one, so the Gates
run on the dependencies the committed lockfile locks. If that install fails, as a
frozen install does on a lockfile its manifests do not match, or rewrites the
lockfile, nothing is pushed: regenerate the lockfile with a registry and push it
yourself (#514, ADR-0086).
The session runs the tests of the packages it resolved, with a budget of under
10 minutes, and waits for a run the CLI moved to the background. A session that
stops on such a run anyway has it killed, and the run log calls the resolution
`unverified` rather than resolved. Either way the loop's re-gate decides the
push. A Gate killed twice (likely OOM) over the resolved tree still holds the
push, but the Gates after it run, so the tree's tests are not skipped (#501,
ADR-0093).

## What it does to red CI

The loop re-runs the failed checks once, to rule out a flake. If they are still
red, it runs a CIFix session over the failing logs. Each failed job keeps the
tail of its own log, and the logs open with a list of every failed job and how
much of each was cut, so a noisy test job cannot push a build job's error out of
the prompt (#516). The fix must be committed and every Gate must pass before
anything is pushed. Pushes to a PR only append
commits; the loop never opens a new PR.

If a Gate over the fix fails on its run and its re-run for an environment
cause other than a kill, such as a download failure, nothing is pushed, but the
fix is kept as a local ref.
The loop leaves the PR alone at that head for 30 minutes. The next run then
re-gates the saved fix and pushes it, with no CI watch and no session (#500,
ADR-0092).

Every fix is checked host-side before it is pushed: the conflict session must
leave a clean tree with `origin/main` in its history, a CI fix must be committed,
and every Gate must be green. If any check fails, nothing is pushed. One
exception: a Gate killed on its run and its re-run (likely out of memory) over a
CI fix is inconclusive, not red. The Gates after it still run, and if none is red
the fix is pushed, with a PR comment naming the Gate it went without; the PR's own
CI runs the same check (#499, ADR-0084). A Gate that never ran is no verdict
either: docker could not start it (exit 125) or its command was not found (exit
127 or 126). Its fix is not pushed, the run log says the gate could not run, not
that a test failed, and no further CI fix session is launched (#507). It is saved
and re-gated on the next run, as the fix above is (#500). A re-gate
after the loop rebases or merges the branch onto `origin/main`, and the gate of a
CI fix merged with it, run the Gates `origin/main`'s `config.toml` declares now,
so a Gate main has removed is not run (#509, ADR-0094).

A PR that changes your sandbox Dockerfile has its prep and Gates run in an image
built from its own Dockerfile (ADR-0022). If that image fails to build, the run
stops before any session and says `branch sandbox image build failed`; docker's
output is in the run's log dir as `branch-image-build-<run>.log`. If
`post_create` fails some other way, the session is told the dependencies are not
installed (#507).

Before any Gate runs over a CI fix, the loop tests the fix's merge with a freshly
fetched `origin/main`, which takes about a second. A fix whose own commits
conflict is refused at once, and the refusal names the conflicted files the fix
touched. When the PR head from before the fix already conflicts, because `main`
moved while the session ran, the fix is not the cause: the loop gates it on the
branch alone and pushes it on its own, and the next run resolves the conflict
and re-gates the fix with it. GitHub runs no CI on a conflicting PR, so the loop
does not wait for CI after that push. A CI-fix session that exits non-zero, its
time cap included, after it committed over a clean tree still has its commits
gated, and pushed if they pass (#508, #518, ADR-0089). After a push,
the loop watches CI until it passes or fails, then runs the retrospective over the
session transcripts. The watch reads CI and mergeability only for the commit it
pushed: until GitHub moves the PR to that commit, it waits rather than report the
old head's green or conflict. If GitHub cannot be reached while the watch confirms
CI re-ran for a pushed fix, the run logs `⧗ CI state unknown (not a red CI)`, and
the next poll reads that commit's CI before it starts a fix session (ADR-0095). While a run is in its worktree, `.claude/worktrees/pr-<n>`,
the worktree is locked (`git worktree list` shows it `locked`). A
`git worktree remove`, yours or a prune script's, is refused until the
retrospective has exited and the run removes the worktree itself (ADR-0076).

If GitHub refuses the loop's checks poll, with a 401 (bad credentials) or a 403 (a
token that cannot read check runs), the loop polls once more. If it is refused
again, the run logs `✗ ci-watch-auth-failed`, keeps its worktree, takes back the
attempt and works the PR again on its next poll. The circuit breaker counts the
run, so a token that stays refused stops the loop: check `GH_TOKEN` with
`agent-harness doctor` (ADR-0074). Project findings from a PR run file into your tracker's
configured `repo`, `project_key` or `team_key` (ADR-0038). Harness findings are
always routed.

## Give a PR a fresh attempt budget

The loop records each attempt in a hidden marker comment on the PR, so a restarted
daemon never loses count. An attempt that pushes nothing (a gate stayed red, say)
leaves the head where it was, and the loop tries that head again on its next poll.
Any new push is a new attempt too. After `source.max_attempts` attempts (else
`PR_LOOP_MAX_ATTEMPTS`, default 3), the loop comments on the PR with what it tried
and labels it `blocked`. Remove the label to give it a fresh budget.

If a session ends with uncommitted changes (the time cap killed it before it
committed, say), the run commits them to the local branch as a
`checkpoint(harness): …` commit and pushes nothing. The next attempt at the same
head starts from that checkpoint, and its session is told the work is unverified
and may be wrong. If that commit fails, the loop labels the PR `blocked` at once
and comments with the worktree that still holds the changes.

If git refuses to check the branch out because of the state of your checkout (a
worktree an earlier run left with uncommitted changes, say), no session runs and
the attempt does not count. The loop labels the PR `blocked` and comments with the
worktree and git's error. Clean that worktree up, then remove the label; the PR
keeps the attempts it had left.

A run of failed attempts on one PR also counts towards the loop's circuit breaker
(`max_consecutive_failures`, default 3), which can stop the daemon after the
hand-off. Set the loop's `max_consecutive_failures` above its `max_attempts` if
one stuck PR should not stop it.
