package ci

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// scriptedHead yields the given CI-run head SHAs in order (repeating the last once
// exhausted) and counts its calls — the head-poll analogue of scriptedFetch.
func scriptedHead(heads ...string) (func() (string, error), *int) {
	calls := 0
	return func() (string, error) {
		i := calls
		if i >= len(heads) {
			i = len(heads) - 1
		}
		calls++
		return heads[i], nil
	}, &calls
}

func TestAwaitHeadRunReturnsWhenCICatchesUp(t *testing.T) {
	clock := newFakeClock()
	// CI shows the prior run's head twice, then registers a run for the pushed commit.
	ciHead, calls := scriptedHead("oldsha", "oldsha", "newsha")
	if err := awaitHeadRun("newsha", ciHead, testPollCfg(), clock.sleep, clock.now); err != nil {
		t.Fatalf("awaitHeadRun: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("fetched %d times, want 3 (waited through 2 stale heads)", *calls)
	}
}

func TestAwaitHeadRunReturnsImmediatelyNoSleep(t *testing.T) {
	clock := newFakeClock()
	slept := 0
	sleep := func(d time.Duration) { slept++; clock.sleep(d) }
	ciHead, _ := scriptedHead("newsha")
	if err := awaitHeadRun("newsha", ciHead, testPollCfg(), sleep, clock.now); err != nil {
		t.Fatalf("awaitHeadRun: %v", err)
	}
	if slept != 0 {
		t.Fatalf("slept %d times, want 0 when CI already has the new head", slept)
	}
}

func TestAwaitHeadRunTimesOutIfCINeverReruns(t *testing.T) {
	clock := newFakeClock()
	ciHead, _ := scriptedHead("oldsha") // never catches up to the pushed commit
	err := awaitHeadRun("newsha", ciHead, testPollCfg(), clock.sleep, clock.now)
	if !errors.Is(err, ErrCIRerunTimeout) {
		t.Fatalf("err = %v, want ErrCIRerunTimeout", err)
	}
}

func TestAwaitHeadRunTreatsNoRunYetAsNotCaughtUp(t *testing.T) {
	clock := newFakeClock()
	// "" = Actions hasn't registered any run for the branch yet; keep waiting, then
	// converge once the run for the pushed commit appears.
	ciHead, calls := scriptedHead("", "", "newsha")
	if err := awaitHeadRun("newsha", ciHead, testPollCfg(), clock.sleep, clock.now); err != nil {
		t.Fatalf("awaitHeadRun: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("fetched %d times, want 3", *calls)
	}
}

func TestAwaitHeadRunPropagatesFetchError(t *testing.T) {
	clock := newFakeClock()
	boom := errors.New("gh run list: auth required")
	ciHead := func() (string, error) { return "", boom }
	err := awaitHeadRun("newsha", ciHead, testPollCfg(), clock.sleep, clock.now)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the fetch error", err)
	}
}

func TestInterpretRunHeadParsesLatestSha(t *testing.T) {
	head, err := interpretRunHead([]byte(`[{"headSha":"abc123"}]`), nil, nil)
	if err != nil {
		t.Fatalf("interpretRunHead: %v", err)
	}
	if head != "abc123" {
		t.Fatalf("head = %q, want abc123", head)
	}
}

func TestInterpretRunHeadEmptyListMeansNoRunYet(t *testing.T) {
	head, err := interpretRunHead([]byte(`[]`), nil, nil)
	if err != nil {
		t.Fatalf("interpretRunHead: %v", err)
	}
	if head != "" {
		t.Fatalf("head = %q, want empty (no run registered yet)", head)
	}
}

func TestInterpretRunHeadSurfacesGhFailure(t *testing.T) {
	_, err := interpretRunHead([]byte(""), []byte("gh: authentication required"), errors.New("exit status 4"))
	if err == nil {
		t.Fatal("expected an error when stdout has no parseable JSON")
	}
	if !strings.Contains(err.Error(), "authentication required") {
		t.Fatalf("error should surface gh stderr, got %q", err.Error())
	}
}

// runListReadTimeout is the #517 incident's error: one `gh run list` after the fix
// was pushed timed out reading GitHub's answer.
const runListReadTimeout = `Get "https://api.github.com/repos/o/r/actions/runs?branch=feat%2Fgh-1&per_page=1": read tcp 192.168.1.20:52144->140.82.112.6:443: read: operation timed out`

func TestInterpretRunHeadFlagsATransportErrorTransient(t *testing.T) {
	_, err := interpretRunHead(nil, []byte(runListReadTimeout), errors.New("exit status 1"))
	if !errors.Is(err, errPollTransient) {
		t.Fatalf("err = %v, want errPollTransient", err)
	}
}

// #517, replayed: one run-list read after the push timed out, and the next would
// have answered. The wait must ride it out instead of ending the watch.
func TestAwaitHeadRunRetriesATransportError(t *testing.T) {
	clock := newFakeClock()
	calls := 0
	ciHead := func() (string, error) {
		calls++
		if calls == 1 {
			return interpretRunHead(nil, []byte(runListReadTimeout), errors.New("exit status 1"))
		}
		return "newsha", nil
	}
	if err := awaitHeadRun("newsha", ciHead, testPollCfg(), clock.sleep, clock.now); err != nil {
		t.Fatalf("awaitHeadRun: %v, want nil after one retried timeout", err)
	}
}

func TestAwaitHeadRunSurfacesTransportErrorsAfterTooManyInARow(t *testing.T) {
	clock := newFakeClock()
	calls := 0
	ciHead := func() (string, error) {
		calls++
		return interpretRunHead(nil, []byte(runListReadTimeout), errors.New("exit status 1"))
	}
	err := awaitHeadRun("newsha", ciHead, testPollCfg(), clock.sleep, clock.now)
	if !errors.Is(err, errPollTransient) {
		t.Fatalf("err = %v, want errPollTransient", err)
	}
	if calls != maxTransientPolls {
		t.Fatalf("read %d times, want %d", calls, maxTransientPolls)
	}
}
