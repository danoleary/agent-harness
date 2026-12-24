# ADR-0009: Stage prompts are a non-overridable contract envelope around a Consumer-supplied body

- Status: Accepted
- Date: 2026-07-01

## Context

Consumers want to use their own implement/review/retrospective prompts. But the
host-side jobs depend on invariants the *prompt* establishes inside the sandbox:
findings must be written to `/findings/out.json` in the `{title, body, kind, key}`
shape, work must land on the canonical `<branch_prefix>/<slug>` branch, and the
sandbox must not touch the tracker (ADR-0001/0010). Today these invariants and the
herd-specific body are one entangled Go string in `internal/prompt`.

A clarifying fact reshaped the request: **"when to post issues" and "when to create
PRs" are not in the prompt at all** — they are host-side Go (`internal/filing`,
`internal/stages/review.go`) that the sandbox can never reach. So those essentials
are fixed automatically; the only thing a custom prompt can break is the *contract*
the host-side jobs read back.

## Decision

**Every Stage prompt is composed as `contract envelope + Project body`, where the
envelope is harness-owned and non-overridable and the body is Consumer-supplied.**

- **Envelope (harness):** injected ticket context, the findings-dropbox protocol,
  the tracker-off steer, the branch/handoff contract, the sandbox bash-quirk steer,
  the background-wait steer (never end the turn on a running background command,
  since a headless session ends with it, and wait in the foreground with a
  bounded until-loop; never a `tail -f` Monitor source; #426, #501, ADR-0093), the gate-before-commit steer on every Stage
  that hands off a commit (a commit that depends on a gate never goes in the same
  parallel batch as that gate; read the result, then commit; #494),
  and — for the retrospective — the **sanitize rule** (Harness findings carry
  failure-class + harness-side detail only, never Consumer source/secrets; ADR-0011).
- **Body (Consumer):** `.agent-harness/prompts/{implement,review,retro}.md` — which
  skill to invoke, project conventions, gate hints. A Consumer that references a
  skill (e.g. `/tdd`) is responsible for that skill existing in its own repo.

`internal/prompt` stops hardcoding `/tdd`/`/review-worktree`/`/retrospective` and
instead reads the body from the bind-mounted `.agent-harness/prompts/`. The envelope
is the harness's public API; changing its contract is a breaking change.

## Alternatives considered

- **Consumer owns the whole prompt; harness appends a footer.** Simpler, but the
  body can contradict the envelope (tell the agent to open its own PR) with no
  enforcement. Rejected — the contract must be non-overridable.
- **No free-text; Consumer declares structured knobs and the harness generates the
  whole prompt.** Most controlled, but defeats "different prompts." Rejected.

## Consequences

- Consumers get real prompt freedom without being able to break push/PR/filing.
- The host-side "when to post issues / create PRs" logic needs no per-Consumer
  configuration — it is structurally out of the agent's reach.
- A Consumer's body is where a skill invocation comes from. The harness declares
  none, so a Stage with no body has nothing to invoke (see the amendment below).

## Amendment, 2026-09-19: a Consumer body is required

The original decision let a Stage run with no body at all: the envelope was the
contract, and an absent body was the Consumer's quality problem.

That degraded silently in the one direction that costs the most. A skill-less
implementation session still starts a container, still claims the ticket, still
exits 0, and still reports a healthy run — it simply produces no worktree and no
commit. The operator learns this an hour later from an empty branch, and nothing
in the run distinguishes it from a genuine no-op ticket.

**`config.LoadPrompts` now fails when any of the three bodies is missing or
blank**, naming every unusable path in one error. The harness still ships no
default skill — the correction is to refuse to run without the Consumer's
declaration, not to supply one. A default would be worse: the harness cannot know
which skills a project carries, so a baked-in `/tdd` would name a skill that may
not exist there, and the same silent no-op would return wearing a harness name.

## Amendment, 2026-10-24: the review envelope carries a prior verdict on a re-run

A re-run whose implementation stage added no commits handed the review stage the
same cold envelope as a first pass. The reviewer re-derived a verdict that already
existed and, read literally, "fix what is wrong in a local commit" pushed it to
produce a cosmetic commit, so every re-run stacked another "Review fixes" commit.

**The review stage now records each verdict's Disposition line and the HEAD it
covered, in the ticket's log dir, and when the branch HEAD still matches, the
envelope carries both** (#44). The section tells the session to run the gate and
re-emit that Disposition, committing only for a real defect. It sits in the
envelope, not the body, because only the harness knows the branch has not moved.
Only a clear verdict is carried forward: a blocked one waits on a human answer that
lands on the ticket, not the branch, so re-emitting it would never unblock.
It is additive: a first review, or one over a moved branch, reads exactly as
before. The Consumer body still owns how the review is done; the envelope only
states a fact about the diff.

## Amendment, 2026-10-25: the review and retrospective envelopes name the branch base

The review skill, the retrospective skill and the retro body told the session to
read `main...HEAD`. The harness cuts and rebases the branch on origin/main but
never moves local `main`, so once a sibling ticket merged mid-run that range also
carried the sibling's commits. Sessions spent turns working out that the foreign
work was not the branch's, and a less careful reviewer could flag scope creep that
is not there.

**The host now resolves the branch's base — `git merge-base origin/main <branch>`,
the commit it was cut from or last rebased onto — and the review and retrospective
envelopes name it, scoping the change to `<base>..HEAD` / `<base>...HEAD` and
warning off local `main`** (#86). It sits in the envelope because only the host
can resolve it before the session starts. A base the host cannot resolve falls back
to `origin/main`, whose three-dot diff finds the same fork point.

## Amendment, 2026-10-25: the review envelope keeps SHAs out of commit messages

The review skill titled its fix commit `Review fixes for <ticket> over <short
sha>`. A Landing then rebases the branch onto origin/main before the push, which
gives every commit on it a new SHA, so the pushed fix commit named a commit that
was not on the branch or in the PR.

**The review envelope now says that the harness rebases before it pushes and that a
commit message must name the commit it amends by its subject line, not its SHA**
(#95). It sits in the envelope, not just this repo's skill, because the rebase is
the harness's own step: any Consumer's review skill could name a SHA and hit the
same dangling reference. This repo's review skill now titles the commit by what it
fixes instead.

## Amendment, 2026-10-25: a red host gate returns to the review once

A host gate that went red after the review session committed a fix failed the
ticket with no retry. Consumer bodies therefore had the session run the heavy test
suites itself before it stopped, and the host gate then ran them again on the same
commit. On one Consumer that repeat was 72% of a review session's wall time. The
session's run decided nothing, because only the host gate authorises a push
(ADR-0002).

**When the host gate goes red over a commit the review session made, the review
stage re-launches the session once, and the envelope carries the failing gate's
name and the tail of its step log. The stage then re-runs the gates** (#111).
Every review envelope also says that a red host gate over the session's own
commit returns to it once with its output. A Consumer body can then tell the
session to run only the cheap gates. The promise sits in the envelope because the
re-launch is the harness's own step: a body cannot rely on a retry it is not told
about, and a body cannot promise one.

The re-launch is bounded to one attempt. A gate still red after it fails the
ticket as before. A red over the handoff the review did not change also fails as
before (until the 2026-11-22 amendment below), and so do a dirty tree, a blocked verdict, an OOM, a cap-kill or
spending-cap abort, and a gate the shell could not run. None of those is a defect
the session can fix in its own commit. Skipping the host gate when the session
reports the same gates green at the same HEAD was rejected, because it trusts a
self-report.

## Amendment, 2026-11-07: the retrospective envelope names the run's logs

Every retrospective body named the ticket pipeline's log layout:
`.agent-harness/logs/<Identifier>/` and its `implementation-*`/`review-*`
streams. A PR loop's run writes neither. Its logs sit under the loop's own dir,
`.agent-harness/logs/loops/<loop>/<Identifier>/`, and its sessions are
`rebasefix-*`/`cifix-*`. A retrospective over such a run was handed a path that
did not exist. It had to search for the real one, or it wrote `[]` over "no
transcripts" and the run's friction went unexamined.

**The retrospective envelope names the run's log dir, relative to the checkout,
and lists every file the run left there except the retrospective's own
transcripts** (#185). The stage runner fills both in, because it knows where the
run logged. A body can interpolate the dir as `{{.LogDir}}`. The list sits in the
envelope, not the body, so a body that names a different layout cannot keep the
session from the real files.

## Amendment, 2026-11-10: the branch range runs in the worktree

The branch-base amendment above named the range as a bare `git log <base>..HEAD`.
A review or retrospective session starts in the primary checkout, not the feature
worktree. Only the Consumer body named the worktree, as `{{.WorktreePath}}`. When
a body did not name it, or went out raw, the session ran the range in the primary
checkout. That checkout can sit on an unrelated branch that also descends from the
base, so the range showed a different commit and nothing errored.

**The review and retrospective envelopes now run the range in the worktree, as
`git -C <worktree> log <base>..HEAD` / `git -C <worktree> diff <base>...HEAD`.
They also carry a line that names the worktree and the branch it is really on**
(#220). The stage runner now hands the retrospective the worktree path, as it
already did for review. Both facts sit in the envelope because only the host knows
them for certain, and a body may not name them or may not render.

## Amendment, 2026-11-14: a review that commits nothing defers the gate to the host

A clean run paid the full gate four times: the base gate, the implementation
session after its commit, the review session, and the host re-run before the
push. When the review session made no fix commit, its run gated the same HEAD
the host re-run then gated again. The host run is the one that authorises the
push (ADR-0002), so the session's run could not change the outcome. It cost
1–2 minutes of the review cap on every ticket.

**A review session that makes no fix commit no longer runs the gate. It reports
`Gate: deferred to host re-run`, and the harness reads that verdict as it would
read `Gate: make check green`** (#285). The verdict parser keys only off the
`## Review:` header and the Disposition line, so the deferred Gate line changes
nothing host-side, and a test pins that. A session that commits a fix still runs
the gate before it stops. The unchanged-branch section from the #44 amendment
above told the session to run the gate before it re-emitted the prior verdict.
It now applies the same rule: the session runs the gate only if it commits.
Keeping the session's run as a second check of the host gate was rejected, since
both runs check the same commit.

## Amendment, 2026-11-14: only the retrospective envelope carries the findings-dropbox protocol

The implementation envelope still invited its session to write findings to
`/findings/out.json`, and the stage filed that dropbox after the session. The
review, conflict-resolution and merge envelopes already said the opposite: write
no findings, the retrospective owns them. The implementation path also skipped
the two rules only the retrospective envelope carries: the settled finding classes,
whose keys a finding must reuse, and the audience and sanitize rules (ADR-0011).
So a session that hit a class already open made up a new key for it and filed a
duplicate issue, with ticket numbers, commit hashes and repo paths in its body
(#336).

**The implementation envelope now carries the same "do NOT write
`/findings/out.json`; the retrospective tool owns findings" steer as the other
non-retrospective stages, and the stage no longer files the session's dropbox.**
The session still mounts `/findings` for `/findings/resolved.json` (ADR-0052), and
the red-base finding the harness writes itself before any session still files
(ADR-0036). Friction the session hits reaches the retrospective through its
transcript, which the retrospective reads.

## Amendment, 2026-11-22: a red host gate over the handoff returns to the review too

The #111 amendment re-launched the review only when the gate went red over a
commit the review session made. A red over the implementation's handoff, which
the review found nothing to fix in, still failed the ticket. Neither session runs
the `:changed` suites, and the host gate is the only push authority, so a red
that first shows on the host is an expected outcome. Failing over it threw away
a complete implementation and a complete review, though one short session could
clear the one gate the log tail named.

**A host gate red over a clean tree re-launches the review once, whichever
session made the commit it is red over** (#400). The re-launch's envelope says
which it is: over the review's own fix, or over the implementation's handoff,
which is now the review's to fix. The envelope's standing promise now covers
both, and the run log names which commit the red is over. Everything else in the
#111 amendment holds: one attempt, the gates re-run after it, and a dirty tree, a
blocked verdict, an OOM, a cap and an unrunnable gate still fail closed. A
separate CIFix-style session was rejected: the review session already knows the
diff and the re-launch path exists, and a second session kind would need its own
verdict and push rules.
