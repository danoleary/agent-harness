package hostio

import (
	"errors"
	"testing"
	"time"
)

// #486: after an API transport error, the review re-launch waits until the API
// host resolves again, sleeping the bounded backoff between lookups, and goes as
// soon as one lookup succeeds.
func TestAwaitResolveWaitsUntilTheHostResolves(t *testing.T) {
	down := errors.New("lookup api.anthropic.com: no such host")
	lookups := 0
	lookup := func() error {
		lookups++
		if lookups < 3 {
			return down
		}
		return nil
	}
	var slept []time.Duration
	waits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	if err := awaitResolve(lookup, waits, func(d time.Duration) { slept = append(slept, d) }); err != nil {
		t.Fatalf("awaitResolve = %v, want nil once the host resolves", err)
	}
	if lookups != 3 {
		t.Errorf("lookups = %d, want 3 (two failures, then the one that resolved)", lookups)
	}
	if want := waits[:2]; len(slept) != len(want) || slept[0] != want[0] || slept[1] != want[1] {
		t.Errorf("slept %v, want %v", slept, want)
	}
}

// A host that never resolves returns the last lookup's error once every wait is
// spent, so the caller stops re-launching into a dead network.
func TestAwaitResolveGivesUpAfterItsBackoff(t *testing.T) {
	down := errors.New("lookup api.anthropic.com: no such host")
	lookups := 0
	var slept time.Duration
	err := awaitResolve(func() error { lookups++; return down }, []time.Duration{time.Second, 2 * time.Second}, func(d time.Duration) { slept += d })
	if !errors.Is(err, down) {
		t.Fatalf("awaitResolve = %v, want the lookup's error", err)
	}
	if lookups != 3 || slept != 3*time.Second {
		t.Errorf("lookups = %d, slept %s; want 3 lookups and 3s slept", lookups, slept)
	}
}
