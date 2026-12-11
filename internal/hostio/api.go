package hostio

import (
	"context"
	"net"
	"time"
)

// apiHost is the host the sandboxed Claude CLI sends its requests to.
const apiHost = "api.anthropic.com"

// apiLookupTimeout bounds one DNS lookup of apiHost, so a resolver that hangs
// counts as one failed probe rather than wedging the stage.
const apiLookupTimeout = 10 * time.Second

// apiWaits is the backoff [Real.AwaitAPI] sleeps between lookups of apiHost
// after a session lost the API (#486): about eight minutes in all, long enough
// for a DNS or Wi-Fi blip to clear, short enough that an outage still ends the
// stage within its own budget.
var apiWaits = []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

// AwaitAPI blocks until the API host resolves again, or returns the last lookup's
// error once apiWaits is spent (#486).
func (h *Real) AwaitAPI() error {
	return awaitResolve(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), apiLookupTimeout)
		defer cancel()
		_, err := net.DefaultResolver.LookupHost(ctx, apiHost)
		return err
	}, apiWaits, time.Sleep)
}

// awaitResolve calls lookup until it succeeds, sleeping waits[i] after the i-th
// failure, and returns the last failure once every wait is spent.
func awaitResolve(lookup func() error, waits []time.Duration, sleep func(time.Duration)) error {
	err := lookup()
	for _, w := range waits {
		if err == nil {
			return nil
		}
		sleep(w)
		err = lookup()
	}
	return err
}
