---
name: retrospective
description: Study a ticket's implementation and review transcripts for friction in the process and file it as findings. Use when the harness retrospective stage invokes /retrospective.
---

# /retrospective — learn from how the ticket went

You are read-only. You judge the *sessions*, not the feature: review already
judged the code.

## 1. Read

- Every transcript the prompt points at, in order. They are JSON lines; use
  `jq` to pull out tool calls, tool errors and the assistant's reasoning rather
  than reading raw.
- `git diff <base>...HEAD` in the worktree, where `<base>` is the commit the
  prompt names as the branch's base (else `origin/main`; local `main` may be
  stale), only to understand what the sessions were trying to do.
- The build commit at the end of each `run <id> — …` header in `run.jsonl`
  (`· agent-harness <version> (<commit>)`). Before you report behaviour as
  friction, check with `git log <commit>..origin/main` that no commit already
  on main has fixed it: if one has, the binary was stale, and the class is not
  new (#458).

## 2. Look for friction

- **Wasted turns** — retries of the same failing command, a tool quirk worked
  around by trial and error, a gate that went red for an environmental reason.
- **Missing context** — something the agent had to rediscover that a prompt
  body, skill, `CONTEXT.md` or doc should have told it.
- **Contradictions** — the envelope, the prompt body and this repo's skills or
  docs disagreeing with each other.
- **Sandbox gaps** — a missing tool, permission, cache miss or memory limit.
- **Gate problems** — slow, flaky, or reporting the wrong thing.
- **CI flakes** — a `CI green after re-running the failed checks (flake: …)`
  line in `run.jsonl` names the checks a re-run washed out. Each one cost the
  PR a whole extra CI round. File a finding naming the check, keyed on it
  (e.g. `ci-flaky-check-<name>`), so a check that flakes on every PR dedupes
  into one ticket. The line names each check as `<check> / <step>` where gh
  reported one, and the flake washer records the failed attempt's steps and
  the tail of each failed log in `ci-flake-*.log` in the log dir: read it, and
  name the failing step and the key failure line in the body (the class of
  failure — a timeout, a dropped fetch, a race in one test — not a pasted
  log). A step-less name means no failing step was recorded — gh could not
  read that attempt, or the job died before any step failed; the file says
  which, so say that instead. The host appends the record's failing step and
  log tail to a `ci-flaky-check-` finding's body when it files it (#378), so
  keep the key on that prefix.

Ignore one-off mistakes that a better instruction would not have prevented.

## 3. Write findings

Each finding is one fixable problem with a concrete suggested change. Write it
so that it could be picked up as a ticket on its own:

- **title** — the problem, imperatively phrased as its fix.
- **body** — what happened (the failure class, not transcript excerpts), why it
  cost time, and the specific change that prevents it: which file, which rule.
- **kind** — e.g. `prompt`, `skill`, `sandbox`, `gate`, `docs`.
- **key** — a stable slug for the failure class, so re-runs dedupe.
- **audience** — as the envelope defines it.
- **needs_human** — `true` only when an agent cannot do the fix alone: it needs
  a person to choose between designs, a credential, or a dashboard step. Leave
  it `false` otherwise; the harness files those ready for an agent.

The body is the next ticket's whole context, and the session that picks it up
runs in the sandbox: no `gh`, no network, no git remote. So a suggested fix
must be doable there, and never open with a step it cannot take. Evidence only
the host can reach — a CI log, a PR's checks, a tracker field — goes in the
body itself, as what you read in the log dir, not as an instruction to fetch
it.

Every file, function, prompt block or config key a suggested fix names must
exist: confirm it in the worktree first (grep for it or read it) before you
describe it as something to change. When the fix needs a mechanism that does
not exist yet, say it is new ("add a new … block to `internal/prompt`") rather
than writing it as if it were already there. A fix that named "the sandbox
capability notes that the prompt injects", a block that never existed, sent
both the implementing and the reviewing session searching for it (#553).

When the fix is a new ADR, name it by slug, never by number: other ADRs land
while the ticket waits, and the session that writes it takes the next free
number on `origin/main` (see `git ls-tree origin/main docs/adr/`), per
ADR-0034.

Three sharp findings beat ten vague ones. Zero is a fine answer: write `[]`.
