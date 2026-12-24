# ADR-0079: An API transport error is infrastructure, not a failed session

- Status: Accepted
- Date: 2026-12-01
- Extends: ADR-0062 (a re-run on a branch that stands on its verified handoff starts at review)

## Context

In #486 the host lost DNS in the middle of a review session. The work was
finished: the review had amended the handoff with its fix and its gates were
green. The bundled CLI spent its ten `api_retry` attempts and exited 1 on an
API-error turn ("Can't reach the API server … (ENOTFOUND)", `terminal_reason`
`api_error`). The harness read that as a review that never produced a verdict:
BEH-624's in-stage re-launch covers only a clean exit, so attempt 2/2 never
ran, and the stage failed closed. The retrospective then ended the run on a hard
error from the tracker's DNS lookup. On the next dispatch the review's amend had
moved the branch off the handoff ADR-0062 recorded, so the harness launched a
whole implementation session, which found nothing to do.

## Decision

1. **The class.** `session.Outcome.APITransportError` is set when the stream
   carries an `is_api_error_message` assistant turn whose `error` is
   `server_error` or `overloaded` and whose typed `api_error` is absent or
   `no_response`, or a result with `terminal_reason` `api_error` whose text is one
   of the CLI's connection-failure wordings (`stream.IsAPITransportError`). The
   pinned CLI stamps a connection error (DNS, refused, reset, no route) and a
   timeout `server_error`. `terminal_reason` `api_error` alone is not enough: the
   CLI sets it after every API-error turn, including a rejected credential, a
   billing error, a bad request and the usage window. Those fail the same way on
   a re-launch. The spending cap keeps its own class (BEH-494). A
   `tls_untrusted_ca` or `gateway_content_type` `server_error` is the host's CA
   or proxy setup, so it is excluded too.
2. **The re-launch.** A review session of that class with no verdict, over a
   clean tree whose host Gates are green, is eligible for the same in-stage
   re-launch as BEH-624's clean exit (`verify.Review`'s `Retry`). Before it, and
   before a #111 red-gate re-launch after such a session, the stage calls
   `Host.AwaitAPI`. That call looks up `api.anthropic.com` with a bounded
   backoff (15 s, 30 s, 1 min, 2 min, 4 min). When the host never resolves, the
   stage launches nothing more.
3. **The stage reached.** When the review still ends without a verdict on that
   class, over a clean tree and green Gates, the stage writes the tip as the
   verified handoff (ADR-0062's `handoff.json`) and logs "implementation
   complete, review pending". The next dispatch stands on it and starts at
   review. ADR-0062's other checks still apply, a red Gate over the tip among
   them.
4. **The retrospective.** A ticket fetch that never reached the tracker (a DNS,
   dial or timeout error under it) defers the retrospective: it logs
   `retrospective ⏸ deferred` and returns OK, launching no session. A tracker that
   answered with an error is still a hard error. The transcripts stay in the
   ticket's log dir, and the next run's retrospective mines them.
5. **A review that never reached the tracker (#495).** The GitHub transport
   retries a GET that never got an answer (a timeout, any failed dial such as
   `connect: no route to host`, a reset, refused or broken connection, a DNS
   failure) four times in all, backing off 4 s, 8 s and 16 s, so a dropped
   connection gets about half a minute to come back. When review's hard error
   is still one of that class (`stages.Unreachable`), the pipeline ends the
   slice without a retrospective: its first step is the same tracker read, and
   there is no review transcript yet for it to mine. The next run starts at
   review over the handoff, and its retrospective mines both runs'
   transcripts.

## Alternatives considered

- **Treat every `terminal_reason: api_error` as infrastructure.** This would
  re-launch into a rejected token or a spent usage window, which fail the same
  way. The structured `error` class tells the transient errors from the rest.
- **Probe the tracker before the retrospective.** A probe that succeeds can
  still be followed by a fetch that fails. Classifying the fetch's own error
  answers the same question with no extra request.
- **Count the run as breaker-neutral.** That needs a new Disposition. The re-launch and
  the review-pending record remove the cost the incident paid. A host that stays
  offline through several tickets should still trip the breaker.

## Consequences

- A DNS or network blip during review costs a wait of up to about eight minutes
  and one more review session, not a failed ticket and a new implementation
  session.
- A review that stays cut off by the API leaves its branch recorded as review
  pending. Delete `handoff.json` from the ticket's log dir to force a new
  implementation session.
