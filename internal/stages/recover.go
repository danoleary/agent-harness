package stages

import "github.com/danoleary/agent-harness/internal/ship"

// Recover runs the committed-fix recovery (ship.Recover) over the push decision
// the review last recorded in logDir. A recovery that replayed the branch and then
// could not land it re-records that decision over the tip the replay left, so a
// cleared branch the network kept from origin is still ship pending on the next
// run however the replay rewrote it (#541, ADR-0083).
func Recover(h ship.Port, log ship.EventSink, logDir, key string) ship.Recovery {
	rec := ship.Recover(h, log, key, LastPushGate(logDir))
	if rec.Left != nil {
		if err := recordPushGate(logDir, *rec.Left); err != nil {
			log.Event("loop … warning: could not record the push decision for a re-run: " + err.Error())
		}
	}
	return rec
}
