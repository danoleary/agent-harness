# Agent Harness — Context

The shared language of the harness *as a standalone, multi-project tool* (see
ADR-0007). It is deliberately generic: nothing here names herd, Linear, or pnpm,
because the whole point of the extraction is that those are *consumer* choices,
not harness concepts. The design narrative lives in [`docs/DESIGN.md`](docs/DESIGN.md);
this file fixes the vocabulary.

## Language

### Core

**Harness**:
The standalone Go program that works a backlog one ticket at a time through three
stages, owning all remote I/O on the host.
_Avoid_: agent, bot, runner.

**Consumer** (a.k.a. **Project**):
A repository that uses the harness by committing an `.agent-harness/` directory.
herd is the first Consumer, not a special case.
_Avoid_: client, host (host = the machine running the harness, a different thing).

**Stage**:
One of the three single-role Claude sessions run per ticket — **Implementation**,
**Review**, **Retrospective** — each in its own ephemeral sandbox. In a loop's
config each Stage is a **Step** (`implement`, `review`, `retro`).
_Avoid_: phase, job (job is overloaded; "stage" is the unit). "Step" names the
config-level unit, which is wider: a PR loop has Steps that are not Stages.

**Key**:
The tracker-agnostic ticket identifier (`BEH-123`, `PROJ-123`, `#123`) the harness
slugs branches from and greps history with. The harness treats it as an opaque
string supplied by the Tracker adapter.
_Avoid_: ticket id, BEH number, issue number.

**Lease**:
One run's claim on one **Key** (`internal/lease`). It knows whether the ticket is
held *right now*: selection hands the run a held lease (ADR-0003), a hand-passed
run starts unheld and claims after preflight. A run settles its lease once —
released to Todo, closed as a no-op, or kept by a shipped PR — and releasing an
unheld lease touches nothing.
_Avoid_: claim flag, pre-claimed.

### The loop

**Source**:
Where a loop's work comes from and where its claims are kept (`loop.Source`): the
queue it polls, the claims the reaper sweeps, the breadcrumbs it leaves. The
tracker's ready queue is the first Source (ADR-0019).
_Avoid_: queue, feed (a queue is one kind of Source).

**Work item**:
One unit of work a **Source** yields (`loop.WorkItem`): a **Key** and the branch
the **Pipeline** will push. For a ticket, the Key is the tracker Key and the
branch is `<branch_prefix>/<slug>`. For an open PR (the **PR loop**), the Key is
`PR-<number>` and the branch is the PR's head branch. For a vulnerable package
(the security-alerts Source, ADR-0040), the Work item is an alert group: every
open Dependabot alert on that package at the configured severities, so one PR
fixes them together. Its Key is `SEC-<ecosystem>-<package>`, its branch is
`<branch_prefix>/<slug>`, and its fingerprint over the group's alerts bounds the
attempts.
_Avoid_: job, task, ticket (a ticket is one kind of Work item).

**Pipeline** (of a loop):
What a loop does to one **Work item** (`loop.Pipeline`): its **Steps**, in order.
For a ticket, the three **Stages**; for a PR, one fix (a conflict resolution or a
CI fix), then the **Gates**, a push to the existing branch, and the CI watch; for
an alert group, a fresh branch, the SecurityFix session, the **Gates** and a new
PR. The
daemon branches only on the **Disposition** it returns.

**Step**:
One named unit of a loop's **Pipeline**, from a fixed set the harness implements
in Go (`config.Step`): `implement`, `review`, `retro` for a tracker **Source**
(its review ends at the open PR and leaves CI to the **PR loop**; a `watch_ci` listed
there is ignored, ADR-0063);
`checkout_pr`, `fix`, `gates`, `push_existing`, `watch_ci`, `retro` for open PRs;
`new_branch`, `fix_alerts`, `gates`, `open_pr`, `watch_ci`, `retro` for open
security alerts; `assess`, `apply` for the backlog. Every Step owns its **Ground truth** check. A Consumer's `[[loops]]` config
chooses, orders and parameterises Steps and supplies their **Project bodies**, but
cannot add one (ADR-0019).
_Avoid_: action, task, hook (a hook is `post_create`, which a Step may run).

**Loop** (named):
A **Source**, its **Steps** and its own limits, run by one daemon under a name
(`agent-harness loop <name>`): the built-in `tickets` (the default),
`pr-doctor`, `triage` and `security-alerts`, or a `[[loops]]` entry in `config.toml`. Each has its own STOP
sentinel (`STOP-<name>`) and its own `loop.jsonl`.

**Instance** (of a loop):
One of several daemons running the same ticket loop against one Consumer
(`--instance <id>`; ADR-0024). Each has its own pidfile, log, `STOP-<id>` and
`logs/instances/<id>/`; the one with no id is the default instance. Instances
share the claim lock, so two never hold one **Lease**, and the gate slots, so only
`GATE_CONCURRENCY` runs gate at once.
_Avoid_: worker, replica, second loop (a second *loop* is a different Source and
Pipeline; an instance is the same loop again).

**PR loop**:
A loop whose **Source** is `github_prs` (ADR-0019); the built-in one is
`pr-doctor`. The Source is the open PRs that conflict with `main` or have red CI
and that opted in: on the harness's `branch_prefix`, or carrying the opt-in label.
Its **Lease** is the `in-progress` label on the PR, keyed on the branch.
_Avoid_: babysitter. ("pr-doctor" is the built-in loop's name, not the concept.)

**Triage loop**:
A loop whose **Source** is `backlog` (ADR-0045); the built-in one is `triage`.
The Source is the tracker's open, unassigned tickets that carry neither the ready
nor the blocked label. Its Pipeline runs one read-only Triage session per ticket,
whose **Verdict** is ready or not ready with questions for a human, and acts on
it: the ready label (on Linear, Backlog → Todo too), or one comment with the
questions. It holds no **Lease**: it never claims the ticket.
_Avoid_: groomer, labeller.

**Security-alerts loop**:
A loop whose **Source** is `github_security_alerts` (ADR-0040): the open
Dependabot alerts at the configured severities, one **Work item** per vulnerable
package. Its Steps are `new_branch`, `fix_alerts` (the SecurityFix session),
`gates` and `open_pr`, which lands the fix as a new PR, then optionally
`watch_ci` (the gated CI fix it shares with the **PR loop**) and `retro`; the
built-in one is `security-alerts`.

### Prompts

**Contract envelope**:
The non-overridable prompt scaffolding the harness wraps every Project body in —
the findings contract (the dropbox protocol for the retrospective, "write no
findings" for every other Stage), the tracker-off steer, the branch/handoff contract,
the sanitize rule, and the injected ticket context. The envelope is the harness's
public API surface (ADR-0009).
_Avoid_: wrapper, header, system prompt.

**Project body**:
The per-stage prompt text a Consumer supplies in `.agent-harness/prompts/`. Owns
which skill to invoke and the Consumer's conventions; cannot delete the envelope.
_Avoid_: prompt (ambiguous — a Stage prompt is envelope + body).

### Verification

**Gate**:
A named, Consumer-declared shell command whose green exit is a precondition the
host checks before it pushes and opens the PR. Language-agnostic (`go test ./...`,
`dotnet test`, `pnpm check`).
_Avoid_: check, test (those name specific gates, not the concept).

**Repo guard**:
A `scripts/check-*.sh` lint this repo's own `make check` runs before its tests:
daemon/remote exec only through `internal/proc` with a timeout (`check-exec`),
bash-3.2-safe scripts (`check-bash3`), awk that mawk, BWK awk and gawk all run
(`check-awk`), script tests that build git repos through
`scripts/lib/scratch-git.sh` (`check-script-git`), `-buildvcs=false` on Makefile go commands
(`check-buildvcs`), unique, resolvable, indexed ADR numbers (`check-adr`), CI running
`make check` whole (`check-ci`). Listed, with what each one
rejects, in `.claude/skills/tdd/SKILL.md` — read it before writing code, not after
the gate reds.

**Ground truth**:
A host-side, tracker-agnostic git assertion (worktree exists, commits ahead of
base, clean tree) the harness verifies independently of what the sandbox reported.

**Disposition**:
A run's one terminal verdict — **Shipped**, **RecommendClose**, **CapAborted**,
**PreflightAborted**, **Interrupted**, **BaseRed**, **NeedsHuman**, **CheckoutBlocked**,
**ResolvedOnMain**, **AlreadyOnMain**, **ChildrenResolved**, **RunLive**, **CIPending**, **CIAuthFailed** or **NoPR** (`stages.Disposition`). Exactly
one holds per stage and, folded across the three, per ticket; it is the only thing
the loop branches on and the breaker counts. Distinct from a Stage's **OK**, which
asks only "did this stage do its job?" — on the **PR loop** and the
**Security-alerts loop** a Shipped run can be not-OK (CI red after the auto-fix
budget); the ticket loop watches no CI, so its Shipped run is OK (ADR-0063). An OK
implementation is still NoPR (it never pushes).
**Interrupted** means a stop signal killed a session from outside (exit 128+N): the
run was cut short, not broken, so it is never called a failure (ADR-0030).
**RunLive** means another live run already holds the ticket's run lock, so this
run took no Stage and leaves the claim to that run (ADR-0061).
**BaseRed** means the base the worktree was cut from already fails a **Gate**, so no
session launched and the ticket is held until main moves (ADR-0036). The loop then
selects nothing while origin/main stays on that base and its red verdict is fresh
(ADR-0039). In the **PR loop**, it means a conflict resolution's re-gate was red
on a **Gate** origin/main fails by itself too: the base is red, not the branch,
so nothing is pushed, no attempt is spent and the loop holds the same way
(ADR-0048).
**NeedsHuman** means the committed-fix recovery found the branch committed and
unpushed but refused to land it, because the review refused that same tip with a
blocked verdict or a red **Gate**. The loop labels the ticket blocked, comments the
reason and keeps the claim. It does not release the ticket (ADR-0042).
**CheckoutBlocked** means git refused a PR loop's checkout because of local state
on the host, such as a worktree left dirty, before any session launched. It spends
none of the PR's attempts: the PR is handed to a human (ADR-0019, #247).
**ResolvedOnMain** means the implementation session found the ticket already fixed
on origin/main and stopped without committing, naming the fixing commit in
`/findings/resolved.json`, and git confirmed origin/main contains it. The loop
labels the ticket blocked, comments the commit and the session's reason for a
human to close it, and keeps the claim. The breaker stays blind (ADR-0052).
**AlreadyOnMain** means the implementation stage found a recent origin/main commit
naming the ticket and launched no session. Review and retrospective do not run; the
loop labels the ticket blocked, comments the commit for a human to close it, and
keeps the claim. The breaker stays blind (ADR-0056).
**ChildrenResolved** means the ticket is an umbrella whose every sub-issue the
tracker reports done, so the implementation stage launched no session: no claim,
no worktree, no base gate. It is settled as AlreadyOnMain is, with the children
named in the comment (ADR-0085).
**SessionBlocked** means the implementation session stopped because a human must
decide something first, giving a reason and questions in `/findings/blocked.json`.
Review does not run; the loop labels the ticket blocked, comments the reason and
questions, and keeps the claim, so no run picks it up until a human removes the
label. The breaker stays blind. The same marker's `follow_ups` are filed as
tickets linked to this one, not ready (ADR-0070); one that reads as a twin of a
follow-up the ticket already filed is skipped (ADR-0081).
_Avoid_: outcome, signal, status.

**Landing**:
Taking a clean, committed branch to an open PR on the latest base (`ship.Land`):
refetch, replay, disjoint guard, conflict hook, collapse check, ADR renumber, push,
PR. It ends in one verdict: **Landed**, **Collapsed**, **Conflict**, **Disjoint**, **RebaseFailed**, **PushFailed**
or **PRFailed**. Each caller maps that verdict onto its own **Disposition**.
_Avoid_: ship step, finish, push-and-PR.

### Sandbox

**Sandbox base image**:
The harness-published image carrying the Claude CLI, `git`, the uid-re-exec
entrypoint, and the bind-mount contract. A Consumer's image layers its toolchain
`FROM` it (ADR-0008).

**post_create hook**:
A Consumer-declared command the harness runs after it creates the worktree, to
install the toolchain (deps, generated files, browsers, env links).

### Feedback

**Finding**:
A retrospective observation written to the **findings dropbox**, classified by
**audience**: a **Project finding** is about the Consumer's own codebase/CI and
routes to its Tracker; a **Harness finding** is about the harness/sandbox/contract
itself and routes to the Upstream sink (ADR-0011).
_Avoid_: issue (a Finding becomes an issue only after the host files it).

**Findings dropbox**:
The mounted `/findings/out.json` file the sandbox writes Findings to; the host
reads, dedups, and files it after the session. The sandbox never reaches a remote.

**Upstream sink**:
The public, harness-maintainer-owned GitHub repo where opted-in **Harness
findings** are filed as issues (default off; ADR-0011). The sanitize rule binds
the host as well as the session. An Upstream-bound Harness finding carries only
what the session wrote under the sanitize rule, plus harness metadata such as the
observing-build footer. Host code never adds Consumer-derived content (logs, paths,
ticket text) to it. Any body enrichment happens after the audience split and
applies only to Project findings and to Harness findings kept locally.

## Relationships

- A **Consumer** commits one `.agent-harness/`; the **Harness** runs three
  **Stages** per **Key**.
- Each **Stage** prompt = **Contract envelope** + **Project body**.
- A **Tracker** adapter resolves a **Key** to ticket context and owns
  claim/release/select; one of Linear, Jira, GitHub Issues (ADR-0010).
- A **Stage** writes **Findings** to the **Findings dropbox**; the host classifies
  each as **Project** (→ Tracker) or **Harness** (→ **Upstream sink**, if opted in).
- The host runs every **Gate** in the Consumer's sandbox image and pushes + opens
  the PR only if all are green.

## Example dialogue

> **Maintainer:** "When a **Stage** finds the sandbox is missing a system library,
> is that a **Project finding** or a **Harness finding**?"
> **Designer:** "Harness — it's about *our* base image, so it routes to the
> **Upstream sink**. A failing `pnpm check` because the Consumer's own code is
> broken would be a **Project finding** and stay in their **Tracker**."
> **Maintainer:** "And if the Consumer never opts in to upstreaming?"
> **Designer:** "The Harness finding stays a local artifact in their repo. Nothing
> leaves without consent — the **Upstream sink** is public."

## Flagged ambiguities

- "host" was used for both the machine running the harness and the consuming repo.
  Resolved: **host** = the machine/process doing remote I/O; **Consumer** = the
  repo being worked. ADR-0001 used "host" only in the first sense.
- "job" was used for both a Stage and the whole pipeline. Resolved: **Stage** is
  the single-role unit; the three together are the ticket loop's **pipeline**.
- "step" was avoided as a synonym for **Stage**. Resolved (ADR-0019): a **Step** is
  the config-level unit of any loop's Pipeline; the three Stages are the ticket
  loop's Steps, and a PR loop has Steps that are not Stages.
- "Linear" was used as a synonym for the issue tracker. Resolved: Linear is one
  **Tracker** adapter; the concept is **Tracker** (ADR-0010).
