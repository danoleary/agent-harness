# ADR-0085: A diff-scoped gate lists its selection to the session

- Status: Accepted
- Date: 2026-12-22
- Extends: ADR-0009 (the contract envelope), ADR-0072 (diff-scoped gates)

## Context

herd's unit gate runs only the test files the diff against origin/main
reaches. Its implementation and review bodies forbid the session to run that
changed-scope suite in the sandbox, and tell it to run a narrow pattern for
each module it changed instead. In #496 the session ran the pattern for the
changed module. A test file in another directory imports that module and went
red under the changed behaviour. Only the host gate selected it, so the gate
went red after review, and the harness re-launched review once to fix it
(#111, #400). The host gate selected 8 files and took about 35 s. The ban saved
almost nothing on that diff and cost a review round trip.

The session cannot see what the gate selects. Only the Consumer's runner knows
how the diff maps to test files, so the harness cannot compute it either.

## Decision

**A gate may set `list_command`, a cheap command that prints the test files its
`command` will select, without running them. The Implement and Review envelopes
name it, and tell the session to run it before it stops and to add every listed
file to its narrow test run, even where the body says to run only the changed
modules' tests.**

- **The session runs it.** The harness does not run the list command host-side.
  The session runs it after its last change, so the list matches the diff the
  host will gate.
- **Envelope, not body.** The steer is envelope content, so a body that bans the
  changed-scope run cannot drop it. A body may still ban the full run.
- **Every Implement variant and every Review.** That includes the scoped review
  of a conflict resolution, which can change what the diff reaches.
- **No list command, no steer.** A gate without the key changes nothing.

## Alternatives considered

- **Allow the changed-scope run when the selection is small** (a file-count
  threshold). The session still needs the list to count, and the threshold is
  a project choice the body can already make once it can see the list. Left to
  the body.
- **Run the list host-side and inject it.** The list depends on the session's
  own changes, which do not exist when the prompt is built.

## Consequences

- A Consumer gets the steer only after adding `list_command` to its
  diff-scoped gate. Until then nothing changes.
- A session pays one list run, and the listed files' run, per stop. The host
  gate stays the only push authority (ADR-0002).
