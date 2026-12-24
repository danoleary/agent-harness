package loop

import (
	"fmt"
	"strings"

	"github.com/danoleary/agent-harness/internal/stages"
)

// breaker is the daemon's runaway guard: it counts consecutive items that
// failed to reach a pushed PR and trips once that count hits the threshold, so the
// loop winds down rather than burning its whole Source on an identical failure
// (DESIGN.md §Circuit breaker). The success signal is "did this item reach a
// pushed PR?", never the raw pipeline exit code.
type breaker struct {
	// threshold is the consecutive no-PR count that trips the breaker. A
	// non-positive threshold disables it (tripped never fires).
	threshold int
	// streak holds the item keys of the current consecutive-failure run, in order,
	// so the trip report can name a repeat offender when they all share one key.
	streak []string
}

func newBreaker(threshold int) *breaker { return &breaker{threshold: threshold} }

// record folds one finished item into the counter, as a match on the run's one
// Disposition. Only a no-PR run extends the streak: a ship resets it, and the
// control signals are neutral by design — a cap abort is the backoff's business,
// not the breaker's; a preflight abort is an environmental full-disk/daemon-down
// refusal before any item work (so a poison top-of-queue item can't trip the
// breaker in seconds on identical 2s failures); a recommend-close is a correct
// terminal no-op, neither a ship nor a failure (BEH-603); an interruption is a
// session a stop signal killed from outside, which says nothing about the item (#99);
// a red-base hold is main's fault, shared by every item cut from it (#125); a
// checkout git refused on the host's local state launched no session and says
// nothing about the item (#247); and a ticket the session found already resolved
// on main is the sanctioned stop the tdd skill asks for (#329), as is one the
// implementation stage skipped because main already carries a commit naming it
// (#331); and a run that stopped because another live run holds the item launched
// nothing and is no verdict on it (#366); a PR run whose CI was still pending
// past the poll budget, with nothing pushed, read no verdict on the PR (#421);
// and a session that stopped for a human to decide made the sanctioned stop for
// a ticket it cannot settle (#368); and an umbrella skipped because every
// sub-issue is done is done work (#498).
func (b *breaker) record(key string, o stages.Result) {
	switch o.Disposition {
	case stages.Shipped:
		b.streak = nil
	case stages.CapAborted, stages.PreflightAborted, stages.RecommendClose, stages.Interrupted, stages.BaseRed,
		stages.CheckoutBlocked, stages.ResolvedOnMain, stages.AlreadyOnMain, stages.RunLive,
		stages.CIPending, stages.SessionBlocked, stages.ChildrenResolved:
		// neutral — blind by design
	default:
		b.streak = append(b.streak, key)
	}
}

// tripped reports whether the consecutive-failure streak has reached the
// threshold. A non-positive threshold can never trip.
func (b *breaker) tripped() bool {
	return b.threshold > 0 && len(b.streak) >= b.threshold
}

// report is the loud wind-down message. When every failure in the tripping streak
// shares one key, it names that repeat offender ("BEH-NNN failed N× — start
// here") so a poison top-of-queue item (released on a no-worktree crash, then
// re-selected) is immediately visible; otherwise it lists the distinct keys.
func (b *breaker) report() string {
	n := len(b.streak)
	if n > 0 && allSame(b.streak) {
		return fmt.Sprintf("circuit breaker tripped: %s failed %d× — start here", b.streak[0], n)
	}
	return fmt.Sprintf(
		"circuit breaker tripped: %d consecutive tickets failed to reach a pushed PR (%s)",
		n, strings.Join(b.streak, ", "),
	)
}

// allSame reports whether every element of ids equals the first.
func allSame(ids []string) bool {
	for _, id := range ids {
		if id != ids[0] {
			return false
		}
	}
	return true
}
