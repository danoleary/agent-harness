# ADR-0080: The session cap is not charged for api_retry backoff

- Status: Accepted
- Date: 2026-12-22
- Extends: BEH-608 (the cap is charged active, monotonic time, not host sleep) and ADR-0079 (an API transport error is infrastructure, not a failed session)

## Context

In #489 an implementation session lost the network: the host's DNS went away
around repeated host sleeps. For hours of wall time the stream carried only
`system`/`api_retry` events (`error` "unknown", `error_status` null, attempts
climbing to `max_retries`), with short bursts of tool turns whenever the network
came back. The watchdog left the host sleep out of the cap, as BEH-608 decided,
but it charged every awake minute the CLI spent waiting between retries. The
session did about six minutes of real work, then ran out its 30-minute cap. It
was killed with the code, tests and docs written but not committed, the ticket
logged a failed implementation run, and a second dispatch spent its whole run
re-verifying the recovered checkpoint.

The api_retry events keep the heartbeat alive, so the idle window never fires
during the outage: the cap was the only limit, and it was spent on time the agent
cannot control.

## Decision

1. **The window.** The stdout pump opens a retry window on a `system` event of
   subtype `api_retry` and closes it on the next `assistant` or `user` turn or
   the `result` (`stream.APIRetryEdge`). The pinned CLI emits `api_retry` before
   every retry of a failed request, whatever the failure: a connection error, a
   5xx, a 529 or a 429. Every class counts, because none is the session's work.
   Other events (`init`, `model_fallback`, a `rate_limit_event`, …) leave the
   window as it is.
2. **The discount.** The watchdog charges the cap the active time less the time
   inside retry windows, measured on the same monotonic clock. The discount is
   bounded by the cap, so a CLI that never stops retrying is still reaped as a
   cap hit, at twice the cap of active time at most. The idle window is not
   discounted: a stream that dies inside a retry window is reaped within the
   idle window of its last line.
3. **The narration.** The kill log and the end-of-session
   `session active … of … cap` line report the charged time and name the
   discount: `(~28m of API retry backoff not counted toward the cap)`.

## Alternatives considered

- **Report a cap kill during api_retry as an infrastructure stop**, checkpoint,
  wait on `Host.AwaitAPI` and resume without counting a failed attempt (the
  ticket's second suggestion). With the discount, the cap is reached during an
  outage only after the session has already waited out a full cap of backoff.
  That outage is also long enough to outlast ADR-0079's bounded wait. The rest
  of the cost the incident paid, a kill of finished work, is gone. A
  stage-level resume needs its own handling in every stage, so it is left for a
  separate ticket if it is still needed.
- **Do not count api_retry events as heartbeats.** The idle window would then
  reap a retrying CLI after 20 minutes. That would cut short the very sessions
  the discount is meant to keep, because the network often comes back within
  that time.
- **An unbounded discount.** A CLI stuck retrying would keep the heartbeat alive
  and never be reaped.

## Consequences

- A network or DNS outage mid-session no longer spends the session's cap. A
  session can run up to twice its cap of active time when the API is down for
  most of it.
- A window closes on the turn that follows the successful retry. The model's
  time generating that one turn is discounted too, which is small and bounded.
- The time a request waits before it fails, ahead of the first `api_retry`, is
  still charged.
