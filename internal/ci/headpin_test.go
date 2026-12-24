package ci

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The SHAs of the #515 incident: the PR's head before pr-doctor resolved its
// conflict (green, since it still carried an earlier CI fix, and conflicting with
// main), and the conflict-resolved head it pushed, which had dropped that fix.
const (
	oldHead    = "4b1d2e0c0ffee0000000000000000000000000aa"
	pushedHead = "9e7f3a1d00d1e0000000000000000000000000bb"
)

// ghScript is a GhDriver's gh, scripted per call: each read returns the next of
// its answers, repeating the last once exhausted.
type ghScript struct {
	heads                  []string // the PR head gh pr view reports
	checks                 []string // gh pr checks stdout; "" is gh's "no checks reported" exit
	merges                 []string // gh pr view mergeable JSON
	nHead, nChecks, nMerge int
}

func next(list []string, n *int) string {
	i := *n
	if i >= len(list) {
		i = len(list) - 1
	}
	*n++
	return list[i]
}

func (g *ghScript) driver(clock *fakeClock, local string) *GhDriver {
	d := &GhDriver{
		branch:    "feat/gh-1",
		pollCfg:   pollConfig{interval: 10 * time.Second, budget: 10 * time.Minute},
		sleep:     clock.sleep,
		now:       clock.now,
		localHead: func() (string, error) { return local, nil },
		runChecks: func() ([]byte, []byte, error) {
			out := next(g.checks, &g.nChecks)
			if out == "" {
				return nil, []byte("no checks reported on the 'feat/gh-1' branch"), errors.New("exit status 1")
			}
			return []byte(out), nil, nil
		},
		viewPR: func(fields string) ([]byte, []byte, error) {
			if strings.Contains(fields, "mergeable") {
				return []byte(next(g.merges, &g.nMerge)), nil, nil
			}
			return []byte(`{"headRefOid":"` + next(g.heads, &g.nHead) + `"}`), nil, nil
		},
		diffEmpty: func() bool { return false },
		docsOnly:  func() bool { return false },
	}
	return d
}

// TestWatchAfterConflictPushDoesNotReadTheOldHeadAsGreen replays #515: pr-doctor
// pushed a conflict-resolved head and, 18 seconds later, the watch read GitHub
// before the PR had moved to it. gh still answered for the old head: its checks
// green and its mergeability CONFLICTING. The watch reported "CI is green" and
// went on to rebase. The pushed head's own CI, once it ran, was red.
func TestWatchAfterConflictPushDoesNotReadTheOldHeadAsGreen(t *testing.T) {
	clock := newFakeClock()
	start := clock.now()
	// gh answers by when it is asked: for the first 30s GitHub still has the PR at
	// the old head; the watch's first read came 18s after the push.
	at := func() time.Duration { return clock.now().Sub(start) }
	moved := func() bool { return at() >= 30*time.Second }
	d := (&ghScript{}).driver(clock, pushedHead)
	d.runChecks = func() ([]byte, []byte, error) {
		switch {
		case !moved():
			return []byte(`[{"name":"Check, build","bucket":"pass","state":"SUCCESS"},{"name":"Workflow security audit","bucket":"pass","state":"SUCCESS"}]`), nil, nil
		case at() < time.Minute: // the pushed head, before Actions registers anything
			return nil, []byte("no checks reported on the 'feat/gh-1' branch"), errors.New("exit status 1")
		case at() < 5*time.Minute:
			return []byte(`[{"name":"Check, build","bucket":"pending","state":"IN_PROGRESS"},{"name":"Workflow security audit","bucket":"pass","state":"SUCCESS"}]`), nil, nil
		}
		return []byte(`[{"name":"Check, build","bucket":"fail","state":"FAILURE"},{"name":"Workflow security audit","bucket":"pass","state":"SUCCESS"}]`), nil, nil
	}
	d.viewPR = func(fields string) ([]byte, []byte, error) {
		head, merge := oldHead, `"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"`
		if moved() {
			head, merge = pushedHead, `"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"`
		}
		if strings.Contains(fields, "mergeable") {
			return []byte(`{` + merge + `,"headRefOid":"` + head + `"}`), nil, nil
		}
		return []byte(`{"headRefOid":"` + head + `"}`), nil, nil
	}
	clock.sleep(18 * time.Second)
	var fixed []Check
	d.runFix = func(FixInput) error { return errors.New("stop after the red") }
	rebased := false
	d.rebase = func() (RebaseVerdict, error) { rebased = true; return RebaseConflict, nil }
	d.push = func() error { return nil }
	d.narrate = func(string) {}

	out := WatchAndFix(&fixRecorder{GhDriver: d, failed: &fixed}, Config{MaxFixAttempts: 1, Budget: time.Hour}, clock.now)

	if out.OK {
		t.Fatalf("outcome = %+v, want the pushed head's red, not the old head's green", out)
	}
	if rebased {
		t.Fatal("the watch rebased on the old head's CONFLICTING mergeability")
	}
	if len(fixed) != 1 || fixed[0].Name != "Check, build" {
		t.Fatalf("fix ran over %v, want the pushed head's failing Check, build", fixed)
	}
}

// fixRecorder records the checks the watch hands Fix, and skips the flake re-run.
type fixRecorder struct {
	*GhDriver
	failed *[]Check
}

func (f *fixRecorder) Rerun([]Check) error { return nil }

func (f *fixRecorder) Fix(failed []Check, redOnRerun bool) error {
	*f.failed = failed
	return f.GhDriver.runFix(FixInput{})
}

func TestPollWaitsUntilThePRHeadIsThePushedHead(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{
		heads:  []string{oldHead, pushedHead},
		checks: []string{`[{"name":"ci","bucket":"pass"}]`},
	}
	d := g.driver(clock, pushedHead)
	v, _, err := d.Poll()
	if err != nil || v != Passed {
		t.Fatalf("Poll = %v, %v; want Passed once the PR is at the pushed head", v, err)
	}
	if g.nChecks != 1 {
		t.Fatalf("read the checks %d times, want once: never while the PR is at the old head", g.nChecks)
	}
}

func TestPollTimesOutPendingWhenThePRNeverReachesThePushedHead(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{heads: []string{oldHead}, checks: []string{`[{"name":"ci","bucket":"pass"}]`}}
	d := g.driver(clock, pushedHead)
	d.pollCfg.noChecksGrace = time.Minute
	_, _, err := d.Poll()
	if !errors.Is(err, ErrPollTimeout) {
		t.Fatalf("err = %v, want a poll timeout (unknown), never a pass on the old head's checks", err)
	}
}

func TestPollRetriesTheHeadReadThroughATransportError(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{checks: []string{`[{"name":"ci","bucket":"pass"}]`}}
	d := g.driver(clock, pushedHead)
	calls := 0
	d.viewPR = func(string) ([]byte, []byte, error) {
		calls++
		if calls == 1 {
			return nil, []byte("Post \"https://api.github.com/graphql\": read tcp 10.0.0.2:5050->140.82.112.6:443: i/o timeout"), errors.New("exit status 1")
		}
		return []byte(`{"headRefOid":"` + pushedHead + `"}`), nil, nil
	}
	if v, _, err := d.Poll(); err != nil || v != Passed {
		t.Fatalf("Poll = %v, %v; want Passed after one retried timeout", v, err)
	}
}

// An empty check list on the pushed head is not a green one: nothing has
// registered yet.
func TestPollTreatsAnEmptyCheckListAsNotYetRegistered(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{heads: []string{pushedHead}, checks: []string{`[]`, `[{"name":"ci","bucket":"fail"}]`}}
	d := g.driver(clock, pushedHead)
	if v, _, err := d.Poll(); err != nil || v != Failed {
		t.Fatalf("Poll = %v, %v; want the red that registered after the empty list", v, err)
	}
}

// After a fix is pushed, the checks it answers must be back on the new head before
// a green counts: a fast check that passed alone is not the whole CI.
func TestPollAfterAFixWaitsForTheChecksItAnswers(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{
		heads: []string{pushedHead},
		checks: []string{
			`[{"name":"Workflow security audit","bucket":"pass"}]`,
			`[{"name":"Workflow security audit","bucket":"pass"},{"name":"Check, build","bucket":"fail"}]`,
		},
	}
	d := g.driver(clock, pushedHead)
	d.runFix = func(FixInput) error { return nil }
	if err := d.Fix([]Check{{Name: "Check, build", Bucket: BucketFail}}, false); err != nil {
		t.Fatal(err)
	}
	if v, _, err := d.Poll(); err != nil || v != Failed {
		t.Fatalf("Poll = %v, %v; want Failed, not the lone fast check's pass", v, err)
	}
}

func TestMergeStateWaitsForThePushedHead(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{merges: []string{
		`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","headRefOid":"` + oldHead + `"}`,
		`{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefOid":"` + pushedHead + `"}`,
	}}
	d := g.driver(clock, pushedHead)
	if v, err := d.MergeState(); err != nil || v != MergeClean {
		t.Fatalf("MergeState = %v, %v; want the pushed head's clean merge, not the old head's conflict", v, err)
	}
}

func TestMergeStateOnANeverMovedHeadIsUnknown(t *testing.T) {
	clock := newFakeClock()
	g := &ghScript{merges: []string{`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","headRefOid":"` + oldHead + `"}`}}
	d := g.driver(clock, pushedHead)
	if v, err := d.MergeState(); err != nil || v != MergeUnknown {
		t.Fatalf("MergeState = %v, %v; want MergeUnknown: the old head's conflict says nothing of the pushed one", v, err)
	}
}

// The no-checks grace is Actions' time to register runs for the pushed head, so it
// counts from when GitHub caught up with that head: a PR slow to move to it must not
// spend the grace and pass the pushed head on its first, empty read (#515).
func TestNoChecksGraceCountsFromWhenThePRReachedThePushedHead(t *testing.T) {
	clock := newFakeClock()
	start := clock.now()
	grace := 3 * time.Minute
	fetch := func() ([]Check, error) {
		switch at := clock.now().Sub(start); {
		case at < 4*time.Minute: // GitHub still has the PR at the old head
			return nil, errHeadNotReady
		case at < 5*time.Minute: // the pushed head, before Actions registers its run
			return nil, errNoChecksYet
		}
		return []Check{{Name: "ci", Bucket: BucketFail}}, nil
	}
	headRuns := func() (string, bool, error) { return pushedHead, false, nil }
	cfg := pollConfig{interval: 10 * time.Second, budget: 30 * time.Minute, noChecksGrace: grace}
	v, _, err := poll(fetch, headRuns, cfg, clock.sleep, clock.now)
	if err != nil || v != Failed {
		t.Fatalf("poll = %v, %v; want the pushed head's red, not a no-CI pass on its first empty read", v, err)
	}
}
