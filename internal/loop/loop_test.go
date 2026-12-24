package loop

import (
	"errors"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/danoleary/agent-harness/internal/loopstream"

	"github.com/danoleary/agent-harness/internal/stages"
)

// recorder captures the order of injected calls and the narration emitted, so a
// test can assert WHAT the loop did and IN WHAT ORDER without Docker, Linear, or
// real signals — the same seam the pipeline tests use.
type recorder struct {
	order   []string
	events  []string
	records []loopstream.Record
}

func (r *recorder) Event(msg string) { r.events = append(r.events, msg) }

func (r *recorder) Structured(rec loopstream.Record) {
	r.events = append(r.events, rec.Message)
	r.records = append(r.records, rec)
}

// kindFor returns the structured kind recorded for the first record whose message
// contains substr, so a test can assert the loop tagged an event correctly.
func (r *recorder) kindFor(substr string) (loopstream.Kind, bool) {
	for _, rec := range r.records {
		if strings.Contains(rec.Message, substr) {
			return rec.Kind, true
		}
	}
	return "", false
}

func (r *recorder) saw(substr string) bool {
	for _, e := range r.events {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

// stopAfter returns a StopRequested predicate that reports "not yet" for the
// first n checks and "stop" thereafter, modelling a SIGINT/sentinel that lands
// after a fixed number of checkpoints.
func stopAfter(n int) func() bool {
	var calls int
	return func() bool {
		calls++
		return calls > n
	}
}

// TestStartupClearsStaleStopThenFetchesMain is the tracer bullet: before the loop
// body runs, startup must (1) clear any stale STOP sentinel left by a prior run,
// then (2) fetch+fast-forward origin/main — in that order. With stop already
// requested at the first checkpoint, the loop exits cleanly (code 0) without
// selecting a ticket.
func TestStartupClearsStaleStopThenFetchesMain(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { r.order = append(r.order, "clear-stop"); return nil },
			fetchMain:     func() error { r.order = append(r.order, "fetch-main"); return nil },
			stopRequested: func() bool { return true }, // stop already requested at the first checkpoint
		},
		Source: &fakeSource{
			next: func() (string, bool) { r.order = append(r.order, "resolve"); return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				r.order = append(r.order, "pipeline")
				return stages.Result{Disposition: stages.Shipped}
			},
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) { r.order = append(r.order, "sleep") }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a deliberate stop is a clean exit)", code)
	}
	if want := []string{"clear-stop", "fetch-main"}; !reflect.DeepEqual(r.order, want) {
		t.Errorf("startup order = %v, want %v (clear stale STOP, then fetch main; no ticket selected)", r.order, want)
	}
}

// #461: a host running a harness binary older than main's own harness fixes
// says so once at startup, after the fetch it is measured against, and keeps
// going: a stale build is a warning, never a stop.
func TestStartupWarnsOfAStaleHarnessBuildAfterFetchingMain(t *testing.T) {
	r := &recorder{}
	const warning = "⚠ this agent-harness binary was built from a9e5c7378763, which lacks 1 harness commit on origin/main"
	code := Run(Deps{
		Host: &fakeHost{
			fetchMain:     func() error { r.order = append(r.order, "fetch-main"); return nil },
			staleBuild:    func() string { r.order = append(r.order, "stale-build"); return warning },
			stopRequested: stopAfter(1),
		},
		Source:   &fakeSource{next: func() (string, bool) { r.order = append(r.order, "resolve"); return "", false }},
		Pipeline: &fakePipeline{},
		Limits:   Limits{PollInterval: time.Minute, TickInterval: time.Minute},
		Clock:    testClock{sleep: func(time.Duration) {}},
		Log:      r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if !r.saw(warning) {
		t.Errorf("events %q; want the stale-build warning", r.events)
	}
	if len(r.order) < 3 || r.order[0] != "fetch-main" || r.order[1] != "stale-build" || r.order[2] != "resolve" {
		t.Errorf("order %v; want fetch-main, then the stale-build check, then the loop still selecting", r.order)
	}
}

// TestEmptyQueueIdlesThenRePollsNotExit is the defining daemon behaviour: an
// empty queue must NOT exit (that's `pipeline --next`) — it idles for PollInterval
// then re-polls. Here selection returns empty on the first turn (→ idle + re-poll)
// and the test arranges a stop to land at the SECOND checkpoint so the loop
// terminates after one idle cycle, proving it looped rather than exited.
func TestEmptyQueueIdlesThenRePollsNotExit(t *testing.T) {
	r := &recorder{}
	var slept []time.Duration
	// The idle wait is broken into TickInterval chunks (see the tick-responsiveness
	// test); with no mid-idle stop, a full idle is PollInterval/TickInterval ticks.
	// 10s/2s = 5 ticks. Stop is arranged to land at the SECOND between-ticket
	// checkpoint, after one full idle cycle, proving the loop re-polled (didn't exit).
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6), // 1 checkpoint + 5 idle-tick checks pass, then stop at the next checkpoint
		},
		Source: &fakeSource{
			next: func() (string, bool) { r.order = append(r.order, "resolve"); return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				r.order = append(r.order, "pipeline")
				return stages.Result{Disposition: stages.Shipped}
			},
		},
		Limits: Limits{
			PollInterval: 10 * time.Second,
			TickInterval: 2 * time.Second,
		},
		Clock: testClock{sleep: func(d time.Duration) { r.order = append(r.order, "sleep"); slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (an empty queue then stop is a clean exit)", code)
	}
	if r.order[0] != "resolve" {
		t.Errorf("first action = %q, want a resolve (select before idling)", r.order[0])
	}
	for _, step := range r.order {
		if step == "pipeline" {
			t.Errorf("RunPipeline ran on an empty queue; order = %v", r.order)
		}
	}
	// A full 10s idle in 2s ticks is 5 ticks; each tick is one TickInterval Sleep.
	if len(slept) != 5 {
		t.Errorf("idle slept %d ticks, want 5 (PollInterval/TickInterval = 10s/2s)", len(slept))
	}
	for i, d := range slept {
		if d != 2*time.Second {
			t.Errorf("idle tick %d slept %v, want one TickInterval (2s)", i, d)
		}
	}
	if !r.saw("queue empty") {
		t.Errorf("expected a 'queue empty — idling' narration; events = %v", r.events)
	}
	// The idle narration is tagged for the viewer's global stream (ADR-0005).
	if k, ok := r.kindFor("queue empty"); !ok || k != loopstream.KindIdle {
		t.Errorf("idle event kind = %q (found=%v), want %q", k, ok, loopstream.KindIdle)
	}
}

// TestTicketRunsPipelineThenFetchesMainAndContinues proves the happy path: a
// selected ticket is run through RunPipeline (with its identifier), origin/main
// is fetched again after the session ("pull main after every session"), and the
// loop CONTINUES to the next turn rather than exiting — where the arranged stop
// lands. The startup fetch plus the after-ticket fetch is two fetches total.
func TestTicketRunsPipelineThenFetchesMainAndContinues(t *testing.T) {
	r := &recorder{}
	var ranWith string
	var fetches int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { fetches++; r.order = append(r.order, "fetch"); return nil },
			stopRequested: stopAfter(1), // run one ticket, then stop at the 2nd checkpoint
		},
		Source: &fakeSource{
			next: func() (string, bool) { r.order = append(r.order, "resolve"); return "BEH-100", true },
		},
		Pipeline: &fakePipeline{
			run: func(id string) stages.Result {
				r.order = append(r.order, "pipeline")
				ranWith = id
				return stages.Result{Disposition: stages.Shipped}
			},
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) { r.order = append(r.order, "sleep") }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a ticket then a stop is a clean exit)", code)
	}
	if ranWith != "BEH-100" {
		t.Errorf("RunPipeline ran with %q, want the selected ticket %q", ranWith, "BEH-100")
	}
	// startup fetch, then resolve → pipeline → after-ticket fetch, then stop.
	if want := []string{"fetch", "resolve", "pipeline", "fetch"}; !reflect.DeepEqual(r.order, want) {
		t.Errorf("order = %v, want %v (startup fetch, then select→run→fetch, then loop continues to the stop)", r.order, want)
	}
	if fetches != 2 {
		t.Errorf("FetchMain called %d times, want 2 (startup + after the ticket)", fetches)
	}
	if r.saw("queue empty") {
		t.Errorf("a non-empty queue must not narrate 'queue empty'; events = %v", r.events)
	}
}

// TestGracefulStopBetweenTicketsRunsTwoThenStops proves the stop is a per-ticket
// checkpoint: with a stop arranged to land at the THIRD checkpoint, the loop runs
// two whole tickets and stops cleanly between the second and a (never-attempted)
// third — never mid-ticket, and the stop narration fires exactly once.
func TestGracefulStopBetweenTicketsRunsTwoThenStops(t *testing.T) {
	r := &recorder{}
	var ran int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(2), // two tickets, stop at the 3rd checkpoint
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if ran != 2 {
		t.Errorf("RunPipeline ran %d tickets, want 2 (stop lands between the 2nd and 3rd, never mid-ticket)", ran)
	}
	if !r.saw("stop requested") {
		t.Errorf("expected a 'stop requested' wind-down narration; events = %v", r.events)
	}
}

// TestBreakerTripsAndExitsAfterThreeNoPRTickets proves the circuit breaker keys on
// "did the ticket reach a pushed PR?" — NOT the exit code — and trips the daemon
// down the graceful wind-down path (exit 0) after three consecutive no-PR tickets.
// No stop is ever requested here: the ONLY thing that ends this otherwise-infinite
// loop is the breaker. When all three failures share one ticket id (a poison
// top-of-queue ticket, re-selected after each crash), the loud report names it.
func TestBreakerTripsAndExitsAfterThreeNoPRTickets(t *testing.T) {
	r := &recorder{}
	var ran int
	var released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return false }, // never stopped — only the breaker can end this
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-99", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.NoPR} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a breaker trip is a deliberate wind-down, same path as STOP)", code)
	}
	if ran != 3 {
		t.Errorf("RunPipeline ran %d tickets, want exactly 3 (the breaker must stop consuming the queue at the threshold)", ran)
	}
	// Each no-PR run releases the ticket back to Todo (BEH-590), even on the way to a
	// breaker trip — so a tripped daemon leaves the offender in Todo, not stranded.
	if want := []string{"BEH-99", "BEH-99", "BEH-99"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (every no-PR run releases the ticket, including the trip-causing ones)", released, want)
	}
	if !r.saw("circuit breaker") {
		t.Errorf("expected a loud 'circuit breaker' wind-down report; events = %v", r.events)
	}
	if !r.saw("BEH-99") {
		t.Errorf("the trip report must name the repeat offender BEH-99; events = %v", r.events)
	}
	// The trip report and the no-PR releases are tagged for the viewer (ADR-0005).
	if k, ok := r.kindFor("circuit breaker"); !ok || k != loopstream.KindBreakerTrip {
		t.Errorf("breaker-trip event kind = %q (found=%v), want %q", k, ok, loopstream.KindBreakerTrip)
	}
	if k, ok := r.kindFor("produced no PR"); !ok || k != loopstream.KindTicketReleased {
		t.Errorf("no-PR release event kind = %q (found=%v), want %q", k, ok, loopstream.KindTicketReleased)
	}
}

// TestNoPRRunReleasesTicketBackToTodo is the tracer bullet for BEH-590: a run that
// ends WITHOUT reaching a pushed PR — and is NOT a spending-cap abort (OOM, sandbox
// crash, review crash, empty-diff verification failure) — must release the ticket
// back to Todo rather than strand it In Progress. The dispatch claimed it on select,
// so when the run dies without a PR the claim has to be undone or the board reads as
// "in flight" forever and the dispatch guard never re-grabs it. A single failure
// with a generous breaker threshold isolates the release from the breaker trip.
func TestNoPRRunReleasesTicketBackToTodo(t *testing.T) {
	r := &recorder{}
	var released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1), // one ticket, then stop at the 2nd checkpoint
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-42", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				return stages.Result{Disposition: stages.NoPR} // ran, but no PR (not a cap abort)
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3, // generous — one failure must not trip it
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a no-PR run then stop is a clean exit)", code)
	}
	if want := []string{"BEH-42"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (a run that produced no PR must be released to Todo, not left In Progress)", released, want)
	}
}

// #25: the implementation stage already returned the ticket to Todo (an
// environmental crash with nothing to salvage), and the run folded to NoPR. The
// loop settles the same lease, so it must not release the ticket a second time —
// by then another selector may have claimed it.
func TestNoPRRunDoesNotReleaseATicketTheRunAlreadyReleased(t *testing.T) {
	r := &recorder{}
	var released []string
	src := &fakeSource{
		next:    func() (string, bool) { return "BEH-43", true },
		release: func(id string) error { released = append(released, id); return nil },
	}
	pipe := &fakePipeline{run: func(string) stages.Result {
		_ = src.leased.Release() // what the implementation stage does on an env crash
		return stages.Result{Disposition: stages.NoPR}
	}}
	Run(Deps{
		Host:     &fakeHost{stopRequested: stopAfter(1)},
		Source:   src,
		Pipeline: pipe,
		Limits:   Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 3},
		Clock:    testClock{sleep: func(time.Duration) {}},
		Log:      r,
	})
	if want := []string{"BEH-43"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (one release per run, whoever issues it)", released, want)
	}
}

// commentRec records the (identifier, body) of each comment posted, so a test can
// assert the release leaves a visible breadcrumb on the ticket.
type commentRec struct {
	ids    []string
	bodies []string
}

func (c *commentRec) post(id, body string) error {
	c.ids = append(c.ids, id)
	c.bodies = append(c.bodies, body)
	return nil
}

// TestNoPRRunCommentsOnRelease proves the release-on-no-PR path leaves a comment on
// the ticket (BEH-590 acceptance: "leave a comment noting the run died"), so a
// repeatedly-failing ticket is visible on the board rather than silently bouncing
// Todo↔In Progress forever. The comment names the ticket and explains it produced
// no PR.
func TestNoPRRunCommentsOnRelease(t *testing.T) {
	r := &recorder{}
	c := &commentRec{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-42", true },
			release: func(string) error { return nil },
			comment: c.post,
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if want := []string{"BEH-42"}; !reflect.DeepEqual(c.ids, want) {
		t.Errorf("commented on %v, want %v (the no-PR release must leave a breadcrumb on the ticket)", c.ids, want)
	}
	if len(c.bodies) != 1 || !strings.Contains(c.bodies[0], "no PR") {
		t.Errorf("comment body = %q, want one mentioning 'no PR'", c.bodies)
	}
}

// TestRecommendCloseThatCannotCloseFallsBackToKeepingInProgress pins the BEH-682
// best-effort fallback: when the close FAILS, a recommend-close run must STILL never
// release the ticket back to Todo. Releasing would let the dispatch guard re-grab it
// and re-run the whole pipeline to the same "nothing to ship" conclusion forever;
// with no way to close it, keeping it In Progress for a human is the safe degrade —
// never a bounce back to Todo.
func TestRecommendCloseThatCannotCloseFallsBackToKeepingInProgress(t *testing.T) {
	r := &recorder{}
	var released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-365", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				return stages.Result{Disposition: stages.RecommendClose}
			}, // No close wired — the tracker accepts the close by default.
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a recommend-close run then stop is a clean exit)", code)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none (a recommend-close ticket must never bounce back to Todo, even when it can't be auto-closed)", released)
	}
}

// TestRecommendCloseRunClosesTicket is the BEH-682 fix: a recommend-close run must
// actually close the superseded ticket (move it to Canceled through the run's lease) so it
// exits the --next selection pool AND the reaper pool for good — never releasing it
// to Todo (which would re-loop it). Keeping it merely In Progress was defeated by the
// stale-claim reaper, which released it back to Todo past the TTL, re-running the
// whole pipeline to the same "nothing to ship" conclusion indefinitely.
func TestRecommendCloseRunClosesTicket(t *testing.T) {
	r := &recorder{}
	var closed, released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-365", true },
			close:   func(id string) error { closed = append(closed, id); return nil },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				return stages.Result{Disposition: stages.RecommendClose}
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a recommend-close run then stop is a clean exit)", code)
	}
	if want := []string{"BEH-365"}; !reflect.DeepEqual(closed, want) {
		t.Errorf("closed = %v, want %v (a recommend-close ticket must be closed as superseded)", closed, want)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none (a recommend-close ticket is closed, never bounced back to Todo)", released)
	}
}

// TestRecommendCloseRunCommentsRecommendingClose proves the recommend-close path
// leaves a distinct breadcrumb advising the human to close the ticket, rather than
// the generic "released back to Todo" no-PR comment (which would mislead — the ticket
// is NOT released and should NOT be re-grabbed).
func TestRecommendCloseRunCommentsRecommendingClose(t *testing.T) {
	r := &recorder{}
	c := &commentRec{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-365", true },
			close:   func(string) error { return nil },
			release: func(string) error { return nil },
			comment: c.post,
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.RecommendClose} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if want := []string{"BEH-365"}; !reflect.DeepEqual(c.ids, want) {
		t.Errorf("commented on %v, want %v (a recommend-close run must leave a breadcrumb)", c.ids, want)
	}
	if len(c.bodies) != 1 || !regexp.MustCompile(`(?i)close|duplicate|superseded`).MatchString(c.bodies[0]) {
		t.Errorf("comment body = %q, want one recommending the ticket be closed", c.bodies)
	}
	if len(c.bodies) == 1 && strings.Contains(c.bodies[0], "released back to Todo") {
		t.Errorf("recommend-close comment must NOT claim the ticket was released to Todo, got %q", c.bodies[0])
	}
}

// TestRecommendCloseFailedCloseCommentsInProgressNotCanceled guards the fallback
// breadcrumb (BEH-682): when the close call FAILS, the loop leaves the ticket In
// Progress — so the human-facing comment must NOT claim the ticket was moved to
// Canceled (that would suppress the human safety valve, letting the ticket linger
// until the reaper re-loops it). The comment must instead tell a human to close it.
func TestRecommendCloseFailedCloseCommentsInProgressNotCanceled(t *testing.T) {
	r := &recorder{}
	c := &commentRec{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-365", true },
			close:   func(string) error { return errors.New("tracker hiccup") },
			release: func(string) error { return nil },
			comment: c.post,
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.RecommendClose} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if len(c.bodies) != 1 {
		t.Fatalf("comment bodies = %v, want exactly one breadcrumb", c.bodies)
	}
	if strings.Contains(c.bodies[0], "moved it to Canceled") {
		t.Errorf("failed-close comment must NOT claim the ticket was moved to Canceled, got %q", c.bodies[0])
	}
	if !regexp.MustCompile(`(?i)close it manually|left In Progress`).MatchString(c.bodies[0]) {
		t.Errorf("failed-close comment must tell a human to close it, got %q", c.bodies[0])
	}
}

// TestCapAbortReleaseCommentsWithReason proves the spending-cap abort release also
// leaves a breadcrumb (BEH-590 acceptance: note the run died + why), distinct from
// the generic no-PR comment so the board shows a cap abort will auto-retry rather
// than reading as a plain failure. A stop arranged after one backoff cycle ends the
// loop.
func TestCapAbortReleaseCommentsWithReason(t *testing.T) {
	r := &recorder{}
	c := &commentRec{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6), // 1 top checkpoint + 5 backoff ticks, then stop
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
			comment: c.post,
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.CapAborted} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
			CapBackoff:   10 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if want := []string{"BEH-7"}; !reflect.DeepEqual(c.ids, want) {
		t.Errorf("commented on %v, want %v (a cap-abort release must leave a breadcrumb)", c.ids, want)
	}
	if len(c.bodies) != 1 || !strings.Contains(c.bodies[0], "spending cap") {
		t.Errorf("comment body = %q, want one mentioning 'spending cap'", c.bodies)
	}
}

// TestSpendingCapAbortReleasesTicketBacksOffAndLeavesBreakerNeutral is the
// tracer bullet for the cap-abort control flow (DESIGN.md §Spending-cap abort
// backoff): a run that ends in a spending-cap abort (no PR) must (1) release the
// ticket back to Todo so it isn't stranded In Progress, (2) NOT trip the circuit
// breaker — proven here with the most aggressive possible threshold of 1, which a
// single counted failure would trip — and (3) enter a long interruptible backoff
// (slept in TickInterval chunks) before re-polling. A stop arranged to land after
// one full backoff cycle ends the otherwise-infinite loop.
func TestSpendingCapAbortReleasesTicketBacksOffAndLeavesBreakerNeutral(t *testing.T) {
	r := &recorder{}
	var released []string
	var ran int
	var slept []time.Duration
	// CapBackoff/TickInterval = 10s/2s = 5 ticks for a full, uninterrupted backoff.
	// One top checkpoint (pass) + 5 backoff-tick stop-checks pass, then stop at the
	// next top checkpoint: stopAfter(6).
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				ran++
				return stages.Result{Disposition: stages.CapAborted}
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			CapBackoff:             10 * time.Second, // Threshold 1: a single counted failure would trip immediately. It must NOT.
			MaxConsecutiveFailures: 1,
		},
		Clock: testClock{sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a cap abort then stop is a clean exit)", code)
	}
	if ran != 1 {
		t.Errorf("RunPipeline ran %d times, want 1", ran)
	}
	if want := []string{"BEH-7"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (a cap abort must release the ticket to Todo)", released, want)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a cap abort must NOT trip the breaker (threshold 1); events = %v", r.events)
	}
	// All sleeps here are backoff ticks (the queue is never empty). A full 10s backoff
	// in 2s ticks is 5 ticks — proving the loop actually entered the backoff wait.
	if len(slept) != 5 {
		t.Errorf("backoff slept %d ticks, want 5 (CapBackoff/TickInterval = 10s/2s)", len(slept))
	}
	for i, d := range slept {
		if d != 2*time.Second {
			t.Errorf("backoff tick %d slept %v, want one TickInterval (2s)", i, d)
		}
	}
	if !r.saw("spending-cap") {
		t.Errorf("expected a 'spending-cap abort — backing off' narration; events = %v", r.events)
	}
}

// TestPreflightAbortReclaimsBacksOffAndLeavesBreakerNeutral is the tracer bullet for
// the Docker-preflight-abort control flow: a run the sandbox preflight refused before
// any work (full disk / daemon down) must (1) NOT trip the circuit breaker — proven
// with the most aggressive threshold of 1, which a single counted failure would trip;
// (2) reclaim disk (the usual cause), running the Docker prune escalation the cheaper
// prunes can't reach; (3) back off interruptibly before re-polling so it doesn't spin
// re-selecting the same top-of-queue ticket into an identical failure; and (4) NOT
// release the ticket at the loop level — the implementation stage already released the
// selected ticket (ADR-0003), so a loop-level release would be a wrong double-move.
func TestPreflightAbortReclaimsBacksOffAndLeavesBreakerNeutral(t *testing.T) {
	r := &recorder{}
	var ran, dockerPrunes int
	var slept []time.Duration
	// PollInterval/TickInterval = 10s/2s = 5 ticks for a full backoff; stopAfter(6) =
	// one top checkpoint + 5 backoff-tick checks pass, then stop at the next top.
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(6),
			freeDisk:       func() (uint64, error) { return 1 * gib, nil }, // always under pressure
			pruneWorktrees: func() (int, error) { return 0, nil },
			cachePrune:     func() error { return nil },
			dockerPrune:    func() error { dockerPrunes++; return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-7", true },
			// would be a wrong double-move, so fail loudly if the loop ever calls it.
			release: func(id string) error {
				t.Fatalf("loop must not release %s — the impl stage already did (ADR-0003)", id)
				return nil
			},
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				ran++
				return stages.Result{Disposition: stages.PreflightAborted}
			}, // The impl stage owns the release on a preflight abort; a loop-level release here
		},
		Limits: Limits{
			DiskReclaimThreshold:   8 * gib,
			PollInterval:           10 * time.Second,
			TickInterval:           2 * time.Second, // Threshold 1: a single counted failure would trip immediately. It must NOT.
			MaxConsecutiveFailures: 1,
		},
		Clock: testClock{sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a preflight abort then stop is a clean exit)", code)
	}
	if ran != 1 {
		t.Errorf("RunPipeline ran %d times, want 1", ran)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a preflight abort must NOT trip the breaker (threshold 1); events = %v", r.events)
	}
	if dockerPrunes == 0 {
		t.Errorf("a preflight abort (disk full) must run the Docker prune escalation; events = %v", r.events)
	}
	if len(slept) != 5 {
		t.Errorf("backoff slept %d ticks, want 5 (PollInterval/TickInterval = 10s/2s)", len(slept))
	}
	if !r.saw("Docker preflight abort") {
		t.Errorf("expected a 'Docker preflight abort … backing off' narration; events = %v", r.events)
	}
	if k, ok := r.kindFor("Docker preflight abort"); !ok || k != loopstream.KindTicketReleased {
		t.Errorf("preflight-abort record kind = %q (found=%v), want %q", k, ok, loopstream.KindTicketReleased)
	}
}

// A red-base hold (#125) backs off one poll. The stage already released the
// claim, so the loop must not release it again, and the breaker stays blind. The
// polls that follow it are basehold_test.go's (#190).
func TestBaseRedHoldBacksOffAndLeavesBreakerNeutral(t *testing.T) {
	r := &recorder{}
	var ran int
	var slept []time.Duration
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			stopRequested: stopAfter(6),
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-8", true },
			release: func(id string) error {
				t.Fatalf("loop must not release %s — the impl stage already did", id)
				return nil
			},
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				ran++
				return stages.Result{Disposition: stages.BaseRed}
			},
		},
		Limits: Limits{
			PollInterval:           10 * time.Second,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1,
		},
		Clock: testClock{sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 || ran != 1 {
		t.Errorf("code = %d, ran = %d; want a clean exit after one run", code, ran)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a red-base hold must NOT trip the breaker (threshold 1); events = %v", r.events)
	}
	if len(slept) != 5 {
		t.Errorf("backoff slept %d ticks, want 5 (PollInterval/TickInterval)", len(slept))
	}
	if k, ok := r.kindFor("held — the base fails its gates"); !ok || k != loopstream.KindTicketReleased {
		t.Errorf("red-base record kind = %q (found=%v), want %q", k, ok, loopstream.KindTicketReleased)
	}
}

// TestCapBackoffWaitsUntilParsedResetTime proves the loop honours the exact reset time
// the abort message carried (BEH-708): when the cap outcome carries a CapResetAt, the
// backoff waits until that reset plus the margin — resuming right when the cap clears —
// instead of the fixed CapBackoff guess. The fixed CapBackoff is set SHORTER than the
// reset-derived wait, so a regression that ignored the reset time would re-poll early and
// run the pipeline more than once; asserting a single run and the exact total slept pins
// the reset-derived wait.
func TestCapBackoffWaitsUntilParsedResetTime(t *testing.T) {
	r := &recorder{}
	now := time.Date(2026, 7, 5, 7, 30, 0, 0, time.UTC)
	reset := now.Add(30 * time.Second) // reset+margin = 30s + 2m = 2m30s = 150s = 75 ticks
	var ran int
	var slept []time.Duration
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil }, // 1 top checkpoint + 75 backoff ticks elapse, then stop at the next top checkpoint.
			stopRequested: stopAfter(76),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				ran++
				return stages.Result{Disposition: stages.CapAborted, CapResetAt: reset}
			},
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
			CapBackoff:   10 * time.Second, // the fixed guess — must be ignored in favour of the reset time
		},
		Clock: testClock{now: func() time.Time { return now }, sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if ran != 1 {
		t.Fatalf("RunPipeline ran %d times, want 1 — a reset-derived backoff should outlast the short fixed CapBackoff, not re-poll early", ran)
	}
	var sum time.Duration
	for _, d := range slept {
		sum += d
	}
	if want := 30*time.Second + capResetMargin; sum != want {
		t.Errorf("backoff slept %v total, want %v (reset+margin); the fixed 10s CapBackoff must be ignored", sum, want)
	}
}

// TestCapBackoffFallsBackToFixedWhenResetImplausible proves the sanity ceiling: a
// CapResetAt that resolves further out than maxCapResetBackoff (a timezone-skewed or
// wrapped-to-tomorrow parse) is not trusted, so the loop uses the fixed CapBackoff
// instead of sleeping for an absurd stretch (BEH-708).
func TestCapBackoffFallsBackToFixedWhenResetImplausible(t *testing.T) {
	r := &recorder{}
	now := time.Date(2026, 7, 5, 7, 30, 0, 0, time.UTC)
	reset := now.Add(23 * time.Hour) // well past maxCapResetBackoff → distrust, fall back
	var slept []time.Duration
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6), // 1 top + 5 fixed-backoff ticks (10s/2s), then stop
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.CapAborted, CapResetAt: reset} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
			CapBackoff:   10 * time.Second,
		},
		Clock: testClock{now: func() time.Time { return now }, sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	var sum time.Duration
	for _, d := range slept {
		sum += d
	}
	if want := 10 * time.Second; sum != want {
		t.Errorf("backoff slept %v total, want the fixed %v — an implausible reset time must fall back", sum, want)
	}
}

// TestCapBackoffNarratesEntryAndWake proves the cap-abort backoff is observable
// (BEH-605): instead of one silent ~45-minute sleep, the loop narrates a structured
// KindCapBackoff record on entry (naming the backoff duration so a watcher sees how
// long the wait is) and another when the backoff elapses and it re-polls, so a long
// backoff is never indistinguishable from a dead daemon. No stop lands mid-backoff:
// the backoff elapses naturally (5 ticks for 10s/2s), then a stop at the next top
// checkpoint ends the loop.
func TestCapBackoffNarratesEntryAndWake(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6), // 1 top checkpoint + 5 backoff ticks elapse, then stop
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.CapAborted} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
			CapBackoff:   10 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	// Entry: a KindCapBackoff record announcing the wait and naming the duration.
	entryKind, ok := r.kindFor("backing off 10s")
	if !ok {
		t.Fatalf("no cap-backoff entry narration naming the duration; events = %v", r.events)
	}
	if entryKind != loopstream.KindCapBackoff {
		t.Errorf("entry kind = %q, want %q", entryKind, loopstream.KindCapBackoff)
	}
	// Wake: a KindCapBackoff record when the backoff elapses and the loop re-polls,
	// so each backoff cycle bookends cleanly in the log.
	wakeKind, ok := r.kindFor("backoff elapsed")
	if !ok {
		t.Fatalf("no cap-backoff wake narration on re-poll; events = %v", r.events)
	}
	if wakeKind != loopstream.KindCapBackoff {
		t.Errorf("wake kind = %q, want %q", wakeKind, loopstream.KindCapBackoff)
	}
}

// TestCapBackoffEmitsPeriodicHeartbeat proves the backoff narrates a periodic
// "still capped" heartbeat while it waits (BEH-605) so a watcher can see the daemon
// is alive and counting down — the whole point at the 45m default. With a 10s
// backoff ticking every 2s and a 4s heartbeat cadence, a heartbeat falls due twice
// (at ~4s and ~8s elapsed) before the wait ends; the final tick is suppressed so it
// doesn't double up with the wake record.
func TestCapBackoffEmitsPeriodicHeartbeat(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6), // 1 top checkpoint + 5 backoff ticks elapse, then stop
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.CapAborted} },
		},
		Limits: Limits{
			PollInterval:        time.Minute,
			TickInterval:        2 * time.Second,
			CapBackoff:          10 * time.Second,
			CapBackoffHeartbeat: 4 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	var beats int
	for _, rec := range r.records {
		if rec.Kind == loopstream.KindCapBackoff && strings.Contains(rec.Message, "still capped") {
			beats++
		}
	}
	if beats < 2 {
		t.Fatalf("want >=2 cap-backoff heartbeat records during the wait, got %d; events = %v", beats, r.events)
	}
}

// TestCapBackoffEmitsNoHeartbeatWhenCadenceUnset proves the heartbeat is opt-in: with
// CapBackoffHeartbeat left zero, the wait still bookends (entry + wake) but emits no
// intermediate "still capped" spam — the contract the existing callers rely on.
func TestCapBackoffEmitsNoHeartbeatWhenCadenceUnset(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.CapAborted} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
			CapBackoff:   10 * time.Second, // CapBackoffHeartbeat unset (zero) → no intermediate heartbeats.
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if r.saw("still capped") {
		t.Fatalf("a zero heartbeat cadence must emit no intermediate heartbeat; events = %v", r.events)
	}
}

// TestCapBackoffIsInterruptibleByStop proves the cap-abort backoff is responsive to
// STOP/SIGINT (same short-tick mechanism as the idle wait): instead of one opaque
// ~45-minute sleep, the backoff sleeps in TickInterval chunks and re-checks stop
// between them, so a stop landing mid-backoff is observed within one tick. With
// CapBackoff=10*Tick and a stop arranged to land after a few backoff ticks, the
// loop must wake well before the 10 ticks a full backoff would take.
func TestCapBackoffIsInterruptibleByStop(t *testing.T) {
	r := &recorder{}
	tick := 10 * time.Millisecond
	backoff := 10 * tick // a full backoff would be 10 ticks

	// Pass the first (top) checkpoint so we run the ticket and enter the backoff,
	// then report stop once we've slept a few backoff ticks — modelling a mid-backoff SIGINT.
	var stopChecks int
	stop := func() bool {
		stopChecks++
		return stopChecks > 4 // 1 top checkpoint + a few backoff-tick checks, then stop
	}

	var ticks int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stop,
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-7", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.CapAborted} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: tick,
			CapBackoff:   backoff,
		},
		Clock: testClock{sleep: func(time.Duration) { ticks++ }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if ticks == 0 {
		t.Errorf("backoff slept 0 ticks, want a few (the backoff must actually wait in TickInterval chunks)")
	}
	if ticks >= 10 {
		t.Errorf("backoff slept %d ticks, want fewer than a full %d-tick backoff (a mid-backoff stop must wake early)", ticks, 10)
	}
	// A stop landing mid-backoff suppresses the wake record (the top-of-loop
	// wind-down narrates the exit instead) — so the backoff must NOT bookend.
	if r.saw("backoff elapsed") {
		t.Errorf("a stop mid-backoff must suppress the wake record, but a 'backoff elapsed' record was emitted; events = %v", r.events)
	}
}

// TestCapAbortThenNormalRunAutoResumes proves auto-resume (DESIGN.md §Spending-cap
// abort backoff): after a cap abort releases its ticket and the daemon backs off,
// the loop re-polls and a subsequent non-capped run behaves exactly as before — it
// runs the next ticket, fetches main after the session, and resets the breaker. The
// cap-aborted run skips the after-ticket fetch (no work shipped), so only startup +
// the normal run fetch main: two fetches total.
func TestCapAbortThenNormalRunAutoResumes(t *testing.T) {
	r := &recorder{}
	var released []string
	var ranWith []string
	var fetches int
	var run int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { fetches++; return nil },
			stopRequested: stopAfter(4), // top, 2 backoff ticks, top → run the 2nd ticket, then stop at the 3rd top checkpoint
		},
		Source: &fakeSource{
			next: func() (string, bool) {
				if run == 0 {
					return "BEH-A", true
				}
				return "BEH-B", true
			},
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(id string) stages.Result {
				run++
				ranWith = append(ranWith, id)
				if id == "BEH-A" {
					return stages.Result{Disposition: stages.CapAborted} // first run: capped
				}
				return stages.Result{Disposition: stages.Shipped} // auto-resumed run: ships normally
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			CapBackoff:             4 * time.Second, // 2 ticks
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if want := []string{"BEH-A", "BEH-B"}; !reflect.DeepEqual(ranWith, want) {
		t.Errorf("ran tickets %v, want %v (cap abort, back off, then auto-resume the next ticket)", ranWith, want)
	}
	if want := []string{"BEH-A"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (only the capped ticket is released; the shipped one is not)", released, want)
	}
	if fetches != 2 {
		t.Errorf("FetchMain called %d times, want 2 (startup + after the normal run; the cap-aborted run skips the fetch)", fetches)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a cap abort then a shipped ticket must not trip the breaker; events = %v", r.events)
	}
}

// TestBreakerDoesNotTripWhenTicketsKeepShipping proves a healthy daemon never
// trips: a long run of pushed-PR tickets keeps the counter at 0, so the loop only
// ends on the arranged stop, not the breaker.
func TestBreakerDoesNotTripWhenTicketsKeepShipping(t *testing.T) {
	r := &recorder{}
	var ran int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(5), // five shipped tickets, then stop
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if ran != 5 {
		t.Errorf("RunPipeline ran %d tickets, want 5 (shipping tickets never trip the breaker)", ran)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a daemon shipping every ticket must NOT trip the breaker; events = %v", r.events)
	}
}

// TestMaxTicketsStopsCleanlyAfterCeiling proves the optional attempted-ticket
// ceiling: with MaxTickets=2 and no stop ever requested, the loop runs exactly two
// tickets then winds down on the clean stop path (exit 0), narrating the ceiling.
// It's the AFK safety valve — a non-zero ceiling bounds an overnight run.
func TestMaxTicketsStopsCleanlyAfterCeiling(t *testing.T) {
	r := &recorder{}
	var ran int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return false }, // never stopped — only the ceiling ends this
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
			MaxTickets:             2,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a ceiling is a deliberate wind-down, like STOP)", code)
	}
	if ran != 2 {
		t.Errorf("RunPipeline ran %d tickets, want exactly 2 (the ceiling must stop consuming the queue)", ran)
	}
	if !r.saw("max tickets") {
		t.Errorf("expected a 'max tickets reached' wind-down narration; events = %v", r.events)
	}
}

// TestMaxTicketsZeroIsUnlimited proves the default ceiling of 0 imposes no bound:
// with MaxTickets=0 the loop runs well past any small N and only ends on the
// arranged stop, exactly as the long-running daemon should.
func TestMaxTicketsZeroIsUnlimited(t *testing.T) {
	r := &recorder{}
	var ran int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(5), // five tickets, then stop — not the ceiling
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 10,
			MaxTickets:             0, // unlimited
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if ran != 5 {
		t.Errorf("RunPipeline ran %d tickets, want 5 (MaxTickets=0 imposes no ceiling)", ran)
	}
	if r.saw("max tickets") {
		t.Errorf("MaxTickets=0 must never narrate a ceiling; events = %v", r.events)
	}
}

// clockFrom returns a Now func that reports start on its first call and advances by
// step on each subsequent call — a deterministic fake clock so the runtime-ceiling
// test needs no real time.
func clockFrom(start time.Time, step time.Duration) func() time.Time {
	t := start
	first := true
	return func() time.Time {
		if first {
			first = false
			return t
		}
		t = t.Add(step)
		return t
	}
}

// TestMaxRuntimeStopsCleanlyAfterCeiling proves the optional wall-clock ceiling:
// with the clock advancing 1m per between-ticket check and MaxRuntime=90s, the loop
// runs one ticket (elapsed 1m < 90s) and on the next checkpoint (elapsed 2m ≥ 90s)
// winds down on the clean stop path (exit 0), narrating the ceiling. No stop is ever
// requested — only the runtime ceiling ends this.
func TestMaxRuntimeStopsCleanlyAfterCeiling(t *testing.T) {
	r := &recorder{}
	var ran int
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return false },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 10,
			MaxRuntime:             90 * time.Second,
		},
		Clock: testClock{now: clockFrom(origin, time.Minute), sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a runtime ceiling is a deliberate wind-down)", code)
	}
	if ran != 1 {
		t.Errorf("RunPipeline ran %d tickets, want 1 (elapsed crosses 90s before the 2nd ticket)", ran)
	}
	if !r.saw("max runtime") {
		t.Errorf("expected a 'max runtime reached' wind-down narration; events = %v", r.events)
	}
}

// TestMaxRuntimeZeroIsUnlimited proves the default of 0 imposes no wall-clock bound:
// even with the clock leaping an hour per check, the loop only ends on the arranged
// stop, never on runtime.
func TestMaxRuntimeZeroIsUnlimited(t *testing.T) {
	r := &recorder{}
	var ran int
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(3),
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 10,
			MaxRuntime:             0, // unlimited
		},
		Clock: testClock{now: clockFrom(origin, time.Hour), sleep: func(time.Duration) {}}, // leaps an hour per check,
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if ran != 3 {
		t.Errorf("RunPipeline ran %d tickets, want 3 (MaxRuntime=0 imposes no ceiling)", ran)
	}
	if r.saw("max runtime") {
		t.Errorf("MaxRuntime=0 must never narrate a ceiling; events = %v", r.events)
	}
}

// TestIdleSleepIsBrokenIntoTicksAndStopsEarly proves the idle wait is responsive:
// instead of one opaque PollInterval sleep, the loop sleeps in TickInterval chunks
// and re-checks stop between them, so a stop landing mid-idle is observed within
// one tick — not a whole poll interval later. With PollInterval=10*Tick and a stop
// arranged to land after a few idle ticks, the loop must wake early: far fewer than
// the 10 ticks a full idle would take.
func TestIdleSleepIsBrokenIntoTicksAndStopsEarly(t *testing.T) {
	r := &recorder{}
	tick := 10 * time.Millisecond
	poll := 10 * tick // a full idle would be 10 ticks

	// Stop is checked at the top of each loop turn (the between-ticket checkpoint)
	// AND on every idle tick. Let the first checkpoint pass (so we enter the idle),
	// then report stop once we've slept a few ticks — modelling a SIGINT mid-idle.
	var stopChecks int
	stop := func() bool {
		stopChecks++
		return stopChecks > 4 // pass the 1st (checkpoint) + a few idle-tick checks, then stop
	}

	var ticks int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stop,
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false }, // always empty → idle
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				t.Fatal("RunPipeline must not run on an empty queue")
				return stages.Result{}
			},
		},
		Limits: Limits{
			PollInterval: poll,
			TickInterval: tick,
		},
		Clock: testClock{sleep: func(d time.Duration) { ticks++ }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	// Each Sleep call is one tick. Stop is observed after a few idle ticks, so the
	// loop must wake well before the 10 ticks a full PollInterval idle would take.
	if ticks == 0 {
		t.Errorf("idle slept 0 ticks, want a few (the idle must actually wait in TickInterval chunks)")
	}
	if ticks >= 10 {
		t.Errorf("idle slept %d ticks, want fewer than a full %d-tick poll (a mid-idle stop must wake early)", ticks, 10)
	}
}

// gib is a readable byte-count for the disk-reclaim tests.
const gib = 1 << 30

// freeDiskSeq returns a FreeDisk stub that yields the given free-byte readings in
// order, repeating the last value once exhausted — so a test can model the disk
// changing across the reclaim step's successive statfs calls (gate → after-prune →
// after-store-prune) without real I/O.
func freeDiskSeq(vals ...uint64) func() (uint64, error) {
	var i int
	return func() (uint64, error) {
		v := vals[i]
		if i < len(vals)-1 {
			i++
		}
		return v, nil
	}
}

// TestDiskReclaimPrunesBelowThresholdBeforeSelecting is the tracer bullet for
// ADR-0027: at the top of an iteration, when free disk is below the soft
// DiskReclaimThreshold, the loop prunes merged worktrees BEFORE selecting the next
// ticket. Here the first statfs reads below the threshold (→ prune) and the
// re-check after the prune reads above it (→ no secondary cache prune). Prune must
// run, and it must run before ResolveNext.
func TestDiskReclaimPrunesBelowThresholdBeforeSelecting(t *testing.T) {
	r := &recorder{}
	var cachePruned bool
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(1),              // one iteration, then stop
			freeDisk:       freeDiskSeq(1*gib, 9*gib), // below at the gate, healthy after the prune
			pruneWorktrees: func() (int, error) { r.order = append(r.order, "prune"); return 2, nil },
			cachePrune:     func() error { cachePruned = true; return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { r.order = append(r.order, "resolve"); return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold: 8 * gib,
			PollInterval:         time.Minute,
			TickInterval:         2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	pruneIdx, resolveIdx := indexOf(r.order, "prune"), indexOf(r.order, "resolve")
	if pruneIdx < 0 {
		t.Fatalf("PruneMergedWorktrees never ran below the threshold; order = %v", r.order)
	}
	if resolveIdx < 0 || pruneIdx > resolveIdx {
		t.Errorf("prune must run before ticket selection; order = %v", r.order)
	}
	if cachePruned {
		t.Errorf("cache prune must NOT run when the worktree prune already brought free disk above the threshold")
	}
	if !r.saw("reclaimed 2 merged worktree(s)") {
		t.Errorf("expected a 'reclaimed 2 merged worktree(s)' narration; events = %v", r.events)
	}
}

// indexOf returns the first index of want in xs, or -1.
func indexOf(xs []string, want string) int {
	for i, x := range xs {
		if x == want {
			return i
		}
	}
	return -1
}

// TestDiskReclaimSilentAtOrAboveThreshold proves the statfs gate: when free disk is
// at or above the threshold the loop makes NO prune / store-prune calls and emits no
// reclaim narration — disk pressure self-heals only when there actually is pressure.
func TestDiskReclaimSilentAtOrAboveThreshold(t *testing.T) {
	r := &recorder{}
	var pruned, cachePruned bool
	var statfsCalls int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(1),
			freeDisk:       func() (uint64, error) { statfsCalls++; return 8 * gib, nil }, // exactly at the floor — healthy
			pruneWorktrees: func() (int, error) { pruned = true; return 0, nil },
			cachePrune:     func() error { cachePruned = true; return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold: 8 * gib,
			PollInterval:         time.Minute,
			TickInterval:         2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if pruned {
		t.Errorf("PruneMergedWorktrees ran with free disk at the threshold — the statfs gate must suppress all shell-out when disk is healthy")
	}
	if cachePruned {
		t.Errorf("CachePrune ran with free disk at the threshold")
	}
	if statfsCalls != 1 {
		t.Errorf("FreeDisk called %d times, want exactly 1 (the cheap gate check, nothing more) at/above the threshold", statfsCalls)
	}
	if r.saw("reclaimed") {
		t.Errorf("a healthy-disk iteration must be silent; events = %v", r.events)
	}
}

// TestDiskReclaimZeroThresholdDisables proves the 0-disables contract: with the
// threshold zeroed, the loop never even statfs's — reclaim is fully off.
func TestDiskReclaimZeroThresholdDisables(t *testing.T) {
	r := &recorder{}
	var statfsCalls int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(1),
			freeDisk:       func() (uint64, error) { statfsCalls++; return 0, nil },
			pruneWorktrees: func() (int, error) { t.Fatal("prune must not run when reclaim is disabled"); return 0, nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold: 0, // disabled
			PollInterval:         time.Minute,
			TickInterval:         2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if statfsCalls != 0 {
		t.Errorf("FreeDisk called %d times, want 0 (a zero threshold disables reclaim entirely — not even a statfs)", statfsCalls)
	}
}

// TestDiskReclaimRunsCachePruneWhenStillBelowAfterWorktreePrune proves the secondary
// reclaim is conditional: when the worktree prune leaves free disk STILL below the
// threshold, the loop runs the Consumer's cache-prune command as a cheap follow-up.
func TestDiskReclaimRunsCachePruneWhenStillBelowAfterWorktreePrune(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(1),
			freeDisk:       freeDiskSeq(1*gib, 2*gib, 3*gib),
			pruneWorktrees: func() (int, error) { r.order = append(r.order, "prune"); return 1, nil },
			cachePrune:     func() error { r.order = append(r.order, "cache-prune"); return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold: 8 * gib, // Below at the gate, and STILL below after the worktree prune → store prune runs.
			PollInterval:         time.Minute,
			TickInterval:         2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	pruneIdx, storeIdx := indexOf(r.order, "prune"), indexOf(r.order, "cache-prune")
	if storeIdx < 0 {
		t.Fatalf("CachePrune never ran though free disk stayed below the threshold after the worktree prune; order = %v", r.order)
	}
	if pruneIdx < 0 || pruneIdx > storeIdx {
		t.Errorf("cache prune must run AFTER the worktree prune; order = %v", r.order)
	}
}

// TestDiskReclaimRunsDockerPruneWhenStillBelowAfterCachePrune proves the tertiary
// escalation: when the worktree AND cache prunes both leave free disk STILL below the
// threshold, the loop runs the Docker build-cache/image prune last — the harness's
// usual disk hog and the one the cheaper prunes can't reach. The freeDiskSeq stays
// below the threshold through the worktree (2 GiB) and store (3 GiB) prunes, then the
// Docker prune finally clears it (9 GiB).
func TestDiskReclaimRunsDockerPruneWhenStillBelowAfterCachePrune(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(1),
			freeDisk:       freeDiskSeq(1*gib, 2*gib, 3*gib, 9*gib),
			pruneWorktrees: func() (int, error) { r.order = append(r.order, "prune"); return 1, nil },
			cachePrune:     func() error { r.order = append(r.order, "cache-prune"); return nil },
			dockerPrune:    func() error { r.order = append(r.order, "docker-prune"); return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold: 8 * gib,
			PollInterval:         time.Minute,
			TickInterval:         2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	storeIdx, dockerIdx := indexOf(r.order, "cache-prune"), indexOf(r.order, "docker-prune")
	if dockerIdx < 0 {
		t.Fatalf("DockerPrune never ran though free disk stayed below the threshold after the cache prune; order = %v", r.order)
	}
	if storeIdx < 0 || storeIdx > dockerIdx {
		t.Errorf("docker prune must run AFTER the cheaper store prune; order = %v", r.order)
	}
	if !r.saw("freed") {
		t.Errorf("a reclaim that freed disk must narrate the bytes freed; events = %v", r.events)
	}
}

// TestDiskReclaimSkipsDockerPruneOnceCheaperPrunesClearTheFloor proves the escalation
// is conditional: when the worktree prune alone brings free disk back above the
// threshold, neither the cache prune NOR the heavier Docker prune runs.
func TestDiskReclaimSkipsDockerPruneOnceCheaperPrunesClearTheFloor(t *testing.T) {
	r := &recorder{}
	var cachePruned, dockerPruned bool
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(1),
			freeDisk:       freeDiskSeq(1*gib, 9*gib), // worktree prune alone clears the floor
			pruneWorktrees: func() (int, error) { return 2, nil },
			cachePrune:     func() error { cachePruned = true; return nil },
			dockerPrune:    func() error { dockerPruned = true; return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold: 8 * gib,
			PollInterval:         time.Minute,
			TickInterval:         2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if cachePruned {
		t.Errorf("cache prune must NOT run once the worktree prune cleared the floor")
	}
	if dockerPruned {
		t.Errorf("the heavy Docker prune must NOT run once the worktree prune cleared the floor")
	}
}

// stubErr is a sentinel error for the prune-failure test.
type stubErr string

func (e stubErr) Error() string { return string(e) }

// TestDiskReclaimPruneFailureIsSwallowedAndBreakerUntouched proves reclaim is never a
// ticket outcome (ADR-0027): a failing prune is narrated as a warning, the loop keeps
// running the queue, and the circuit breaker is never touched. With the most
// aggressive threshold of 1, a reclaim failure that wrongly counted as a ticket
// failure would trip the breaker after a single iteration — it must not. Two
// successful tickets run despite the prune failing on every iteration; the breaker
// (which keys only on "reached a pushed PR?") stays reset and the loop never trips.
func TestDiskReclaimPruneFailureIsSwallowedAndBreakerUntouched(t *testing.T) {
	r := &recorder{}
	var ran int
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:      func() error { return nil },
			fetchMain:      func() error { return nil },
			stopRequested:  stopAfter(2),                                   // two tickets, then stop at the 3rd checkpoint
			freeDisk:       func() (uint64, error) { return 1 * gib, nil }, // always under pressure
			pruneWorktrees: func() (int, error) { return 0, stubErr("gh unreachable") },
			cachePrune:     func() error { return nil },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			DiskReclaimThreshold:   8 * gib,
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1, // a single counted failure would trip — reclaim failure must NOT count
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a failed prune must not end the loop)", code)
	}
	if ran != 2 {
		t.Errorf("RunPipeline ran %d tickets, want 2 (a failed prune must not stop the loop consuming the queue)", ran)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a reclaim failure must NOT trip the breaker (threshold 1); events = %v", r.events)
	}
	if !r.saw("pruning merged worktrees failed") {
		t.Errorf("a failed prune must be logged as a warning; events = %v", r.events)
	}
	if r.saw("reclaimed") {
		t.Errorf("a prune that removed nothing must not narrate a reclaim; events = %v", r.events)
	}
}

// assertTerminalLoopStopped checks the loop's LAST structured record is the
// definitive KindLoopStopped terminal marker and that its message carries the
// reason. A plain console Event would never reach the global loop.jsonl stream the
// viewer tails, so only a structured terminal record makes the stop visible in both
// the logs and the animation (BEH-613).
func assertTerminalLoopStopped(t *testing.T, r *recorder, reasonSubstr string) {
	t.Helper()
	if len(r.records) == 0 {
		t.Fatal("expected at least one structured record")
	}
	last := r.records[len(r.records)-1]
	if last.Kind != loopstream.KindLoopStopped {
		t.Fatalf("last structured record kind = %q, want KindLoopStopped; records = %v", last.Kind, r.records)
	}
	if !strings.Contains(last.Message, reasonSubstr) {
		t.Fatalf("terminal record message = %q, want it to mention %q", last.Message, reasonSubstr)
	}
}

// BEH-613: a STOP-requested wind-down must end with a definitive terminal record.
func TestStopRequestedEmitsTerminalLoopStoppedRecord(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return true },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "", false },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{} },
		},
		Limits: Limits{
			PollInterval: time.Minute,
			TickInterval: 2 * time.Second,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	assertTerminalLoopStopped(t, r, "stop requested")
}

// BEH-613: the max-tickets ceiling must end with a terminal record too.
func TestMaxTicketsEmitsTerminalLoopStoppedRecord(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return false },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
			MaxTickets:             2,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	assertTerminalLoopStopped(t, r, "max tickets")
}

// BEH-613: the max-runtime ceiling must end with a terminal record too.
func TestMaxRuntimeEmitsTerminalLoopStoppedRecord(t *testing.T) {
	r := &recorder{}
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return false },
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-1", true },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 10,
			MaxRuntime:             90 * time.Second,
		},
		Clock: testClock{now: clockFrom(origin, time.Minute), sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	assertTerminalLoopStopped(t, r, "max runtime")
}

// BEH-613: a breaker trip already narrates its cause (KindBreakerTrip), but it must
// ALSO emit the terminal KindLoopStopped as its final record so the animation lands
// on "stopped" rather than freezing on the hurt-mascot breaker narration.
func TestBreakerTripEmitsTerminalLoopStoppedRecord(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return false },
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-99", true },
			release: func(string) error { return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	// The breaker cause is still narrated for the viewer…
	if k, ok := r.kindFor("circuit breaker"); !ok || k != loopstream.KindBreakerTrip {
		t.Fatalf("breaker cause kind = %q (found=%v), want KindBreakerTrip", k, ok)
	}
	// …and the terminal stopped record is the LAST thing emitted.
	assertTerminalLoopStopped(t, r, "circuit breaker")
}

// TestCommittedFixIsCompletedNotReleased is the BEH-713 tracer bullet: a no-PR run
// whose branch already carries a committed, gate-green fix that was never pushed (the
// recovered-checkpoint / verify-only state) must be FINISHED — pushed + PR opened via
// RecoverCommittedFix — not released back to Todo. Completing it means the ticket is
// NOT released, the breaker is NOT advanced (it records a ship), and the completion is
// narrated as a PR-opened event.
func TestCommittedFixIsCompletedNotReleased(t *testing.T) {
	r := &recorder{}
	var released, recovered []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1), // one ticket, then stop at the 2nd checkpoint
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-649", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				return stages.Result{Disposition: stages.NoPR} // ran, committed, but never pushed
			},
			recover: func(id string) (stages.Result, bool) {
				recovered = append(recovered, id)
				return stages.Result{Disposition: stages.Shipped}, true // there WAS a committed fix; completing it opened a PR
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1, // threshold 1: a single counted failure would trip — completing it must NOT
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (a completed fix then a stop is a clean exit)", code)
	}
	if want := []string{"BEH-649"}; !reflect.DeepEqual(recovered, want) {
		t.Errorf("RecoverCommittedFix called with %v, want %v (a no-PR run must attempt recovery before releasing)", recovered, want)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none (a completed committed-but-unpushed fix must never bounce back to Todo)", released)
	}
	if r.saw("circuit breaker") {
		t.Errorf("completing a committed fix ships a PR, so the breaker must not trip (threshold 1); events = %v", r.events)
	}
	if k, ok := r.kindFor("completed it"); !ok || k != loopstream.KindPROpened {
		t.Errorf("completion event kind = %q (found=%v), want %q", k, ok, loopstream.KindPROpened)
	}
}

// TestNothingToRecoverFallsThroughToRelease pins backward compatibility: a genuine no-PR
// failure with nothing to recover (an OOM/sandbox-crash/empty-diff run — the branch has
// no committed-but-unpushed fix) reports attempted=false from RecoverCommittedFix and
// must STILL be released back to Todo exactly as before (BEH-590). Recovery is a
// targeted addition, never a blanket suppression of the no-PR release.
func TestNothingToRecoverFallsThroughToRelease(t *testing.T) {
	r := &recorder{}
	var released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-42", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run:     func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} }, // Nothing to recover: no committed-but-unpushed fix on the branch.
			recover: func(string) (stages.Result, bool) { return stages.Result{}, false },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if want := []string{"BEH-42"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (a no-PR run with nothing to recover must still release to Todo)", released, want)
	}
}

// TestFailedCompletionFallsThroughToRelease guards the completion-failure path: recovery
// found a committed fix (attempted=true) but the push/PR could not be completed
// (the completion is not Shipped — a flaky push, gh outage). Rather than strand the ticket In
// Progress, the loop must fall through to the normal no-PR release so a later run can
// re-grab it. A completion attempt that fails must never be worse than no attempt.
func TestFailedCompletionFallsThroughToRelease(t *testing.T) {
	r := &recorder{}
	var released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-42", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run:     func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} }, // Found a committed fix, but completing it (push/PR) failed.
			recover: func(string) (stages.Result, bool) { return stages.Result{Disposition: stages.NoPR}, true },
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if want := []string{"BEH-42"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v (a failed completion must fall through to the normal release, not strand the ticket)", released, want)
	}
}

// TestRefusedRecoveryHandsTheTicketToAHuman is #230: the recovery found the
// committed-but-unpushed state, but the review had refused that very tip — a
// blocked verdict, a red Gate — so it would not land it. Releasing the ticket to Todo
// would re-run it to the same refusal, and pr-doctor cannot fix a red CI that needs
// a human, so the loop keeps the claim, labels the ticket blocked and says why on it.
func TestRefusedRecoveryHandsTheTicketToAHuman(t *testing.T) {
	r := &recorder{}
	var released, blocked, comments []string
	why := `the review declared a blocked Disposition (Disposition: blocked — the sandbox cannot regenerate database.types.ts, so a human must) and the host gate "unit" was red (exit 1)`
	code := Run(Deps{
		Host: &fakeHost{stopRequested: stopAfter(1)},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-1305", true },
			release: func(id string) error { released = append(released, id); return nil },
			block:   func(id string) error { blocked = append(blocked, id); return nil },
			comment: func(id, body string) error { comments = append(comments, id+": "+body); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} },
			recover: func(string) (stages.Result, bool) {
				return stages.Result{Disposition: stages.NeedsHuman, Refusal: why}, true
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 3},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none (a refused branch must not go back to Todo)", released)
	}
	if want := []string{"BEH-1305"}; !reflect.DeepEqual(blocked, want) {
		t.Errorf("blocked = %v, want %v (a refused branch is labelled blocked for a human)", blocked, want)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], why) || strings.Contains(comments[0], "released back to Todo") {
		t.Errorf("comments = %q, want one breadcrumb carrying the refusal %q", comments, why)
	}
	if !r.saw("handing it to a human") {
		t.Errorf("events = %v, want the hand-off narrated", r.events)
	}
}

// A ticket the tracker would not label blocked is still not released: the claim
// and the breadcrumb are what keep it from being re-run, and the failed label is
// narrated and named in the breadcrumb so the human knows to apply it.
func TestRefusedRecoveryKeepsTheClaimWhenTheBlockedLabelFails(t *testing.T) {
	r := &recorder{}
	var released, comments []string
	Run(Deps{
		Host: &fakeHost{stopRequested: stopAfter(1)},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-1198", true },
			release: func(id string) error { released = append(released, id); return nil },
			block:   func(string) error { return errors.New("no blocked_label configured") },
			comment: func(id, body string) error { comments = append(comments, body); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} },
			recover: func(string) (stages.Result, bool) {
				return stages.Result{Disposition: stages.NeedsHuman, Refusal: `the host gate "storybook" was red (exit 1)`}, true
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if len(released) != 0 {
		t.Errorf("released = %v, want none", released)
	}
	if !r.saw("could not label BEH-1198 blocked") {
		t.Errorf("events = %v, want the failed label narrated", r.events)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "could not be labelled blocked") {
		t.Errorf("comments = %q, want the breadcrumb to say the label is missing", comments)
	}
}

// TestRepeatedCommittedFixCompletionsNeverTripBreaker is the BEH-713 regression for the
// exact BEH-649 loop state: a ticket that keeps arriving committed-but-unpushed with no
// PR. Before this fix the loop released it every time and, after three consecutive no-PR
// runs, tripped the breaker and wound the whole daemon down (BEH-649 bounced ~9× and then
// the breaker tripped). With recovery wired, every such run is COMPLETED (push + PR), so
// each records a ship and the breaker never advances — the daemon keeps running and no
// ticket is stranded. No stop is ever requested: only a breaker trip could end this loop,
// and it must not, so the arranged stop after several runs is what ends it.
func TestRepeatedCommittedFixCompletionsNeverTripBreaker(t *testing.T) {
	r := &recorder{}
	var released, completed []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(5), // five committed-but-unpushed runs, then stop — NOT the breaker
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-649", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{Disposition: stages.NoPR} },
			recover: func(id string) (stages.Result, bool) {
				completed = append(completed, id)
				return stages.Result{Disposition: stages.Shipped}, true
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 3, // three consecutive no-PR runs would have tripped the pre-fix loop
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if len(completed) != 5 {
		t.Errorf("completed %d runs, want 5 (every committed-but-unpushed run must be finished)", len(completed))
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none (a completed fix is never released to Todo)", released)
	}
	if r.saw("circuit breaker") {
		t.Errorf("completing every committed fix must never trip the breaker; events = %v", r.events)
	}
}

// A comment that fails to post is a lost breadcrumb, never a lost daemon: the
// release already happened, so the failure is warned and the loop carries on
// (mirroring AddComment's best-effort contract).
func TestFailedCommentIsWarnedNotFatal(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			stopRequested: stopAfter(1),
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-42", true },
			comment: func(string, string) error { return errors.New("tracker 503") },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { return stages.Result{} },
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 — a failed breadcrumb must not sink the daemon", code)
	}
	if !r.saw("could not comment on BEH-42") {
		t.Errorf("expected a warning about the failed comment; events = %v", r.events)
	}
}

// An unset Clock is real time, not a nil dereference: the daemon a caller forgot
// to hand a clock still runs, it just can't be fast-forwarded by a test.
func TestUnsetClockDefaultsToSystemTime(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host:     &fakeHost{stopRequested: func() bool { return true }},
		Source:   &fakeSource{},
		Pipeline: &fakePipeline{},
		Limits:   Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second},
		Log:      r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}

	var c Clock = SystemClock{}
	if c.Now().IsZero() {
		t.Error("SystemClock.Now() is the zero instant, want real time")
	}
	start := time.Now()
	c.Sleep(time.Millisecond)
	if time.Since(start) < time.Millisecond {
		t.Error("SystemClock.Sleep() returned early, want a real wait")
	}
}

// A rejected credential at startup stops the daemon before it polls: exit 1, the
// reason narrated, and no selection attempted. Discovered later, a dead token
// read as an idle queue.
func TestStartupAccessFailureExitsBeforePolling(t *testing.T) {
	r := &recorder{}
	resolved := false
	code := Run(Deps{
		Host: &fakeHost{
			checkAccess: func() error { return errors.New("GH_TOKEN check failed: GitHub HTTP 401") },
		},
		Source: &fakeSource{
			next: func() (string, bool) { resolved = true; return "", false },
		},
		Pipeline: &fakePipeline{},
		Clock:    testClock{},
		Log:      r,
	})
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if resolved {
		t.Error("the daemon polled the queue after its credentials were rejected")
	}
	if k, ok := r.kindFor("not starting: GH_TOKEN check failed"); !ok || k != loopstream.KindLoopStopped {
		t.Errorf("want a loop-stopped record naming the failure; events = %v", r.events)
	}
}

// A queue read failure is narrated as one, never as "queue empty", and the
// daemon still idles and re-polls rather than exiting.
func TestQueueReadFailureIsNotNarratedAsAnEmptyQueue(t *testing.T) {
	r := &recorder{}
	code := Run(Deps{
		Host: &fakeHost{
			stopRequested: stopAfter(2),
		},
		Source: &fakeSource{
			nextErr: errors.New("GitHub HTTP 401: Bad credentials"),
		},
		Pipeline: &fakePipeline{},
		Limits:   Limits{PollInterval: time.Second, TickInterval: time.Second},
		Clock:    testClock{},
		Log:      r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0 (it idled, then stopped on request)", code)
	}
	if r.saw("queue empty") {
		t.Errorf("a failed read was narrated as an empty queue; events = %v", r.events)
	}
	if k, ok := r.kindFor("could not read the ticket queue (not an empty queue): GitHub HTTP 401"); !ok || k != loopstream.KindIdle {
		t.Errorf("want an idle record carrying the read failure; events = %v", r.events)
	}
}

// #99: a run whose session a stop signal killed is left where it stopped. The loop
// neither releases the claim (the stale-claim reaper returns it to a later run)
// nor finishes it host-side nor posts a "no PR" breadcrumb, and the breaker stays
// blind to it. It backs off one poll before selecting again, so a host that keeps
// killing sessions does not strand the whole queue In Progress at full speed.
func TestInterruptedRunLeavesTheClaimAndBreakerAlone(t *testing.T) {
	r := &recorder{}
	var ran int
	var slept []time.Duration
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(6),
		},
		Source: &fakeSource{
			next: func() (string, bool) { return "BEH-7", true },
			release: func(id string) error {
				t.Fatalf("loop must not release %s after an interruption — the claim is left for the next run", id)
				return nil
			},
			comment: func(id, body string) error {
				t.Fatalf("loop must not comment on %s after an interruption: %q", id, body)
				return nil
			},
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				ran++
				return stages.Result{Disposition: stages.Interrupted, Signal: syscall.SIGTERM}
			},
			recover: func(string) (stages.Result, bool) {
				t.Fatal("an interrupted run must not be finished host-side")
				return stages.Result{}, false
			},
		},
		Limits: Limits{
			PollInterval:           10 * time.Second,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1,
		},
		Clock: testClock{sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if ran != 1 {
		t.Errorf("pipeline ran %d times, want 1", ran)
	}
	if r.saw("circuit breaker") {
		t.Errorf("an interruption must NOT trip the breaker (threshold 1); events = %v", r.events)
	}
	if !r.saw("BEH-7 interrupted by signal 15") {
		t.Errorf("expected the interruption narrated; events = %v", r.events)
	}
	if len(slept) != 5 {
		t.Errorf("backoff slept %d ticks, want 5 (PollInterval/TickInterval)", len(slept))
	}
}

// #247: three checkout refusals in a row on local state — herd PR-1384's dirty
// worktree — leave the breaker untouched, even at threshold 1, and each names the
// PR, the worktree and git's error in the stream. The loop backs off one poll
// after each; the PR's Source owns keeping it from being selected again.
func TestCheckoutBlockedThreeTimesInARowDoesNotTripTheBreaker(t *testing.T) {
	r := &recorder{}
	ran := 0
	refusal := errors.New("worktree /herd/.claude/worktrees/pr-1384: remove the previous worktree: fatal: '/herd/.claude/worktrees/pr-1384' contains modified or untracked files, use --force to delete it")
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			stopRequested: func() bool { return ran >= 3 },
		},
		Source: &fakeSource{next: func() (string, bool) { return "PR-1384", true }},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				ran++
				return stages.Result{Err: refusal, Disposition: stages.CheckoutBlocked}
			},
		},
		Limits: Limits{
			PollInterval:           10 * time.Second,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 || ran != 3 {
		t.Errorf("code = %d, ran = %d; want three runs and a clean stop", code, ran)
	}
	if r.saw("circuit breaker") {
		t.Errorf("checkout refusals must NOT trip the breaker (threshold 1); events = %v", r.events)
	}
	if !r.saw("PR-1384 checkout blocked by local state on the host: " + refusal.Error()) {
		t.Errorf("the stream must name the PR, the worktree and git's error; events = %v", r.events)
	}
	if k, ok := r.kindFor("checkout blocked by local state"); !ok || k != loopstream.KindTicketReleased {
		t.Errorf("record kind = %q (found=%v), want %q", k, ok, loopstream.KindTicketReleased)
	}
}

// heldSource is a Source whose empty polls are held, not empty.
type heldSource struct {
	*fakeSource
	held string
}

func (s heldSource) Held() string { return s.held }

// A Source that held every ready item says so on the idle line instead of
// "queue empty": the herd loop idled for hours over 20 overlap-deferred tickets
// with no reason in loop.jsonl (#281).
func TestHeldQueueIdlesSayingWhy(t *testing.T) {
	r := &recorder{}
	Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: stopAfter(1),
		},
		Source:   heldSource{fakeSource: &fakeSource{next: func() (string, bool) { return "", false }}, held: "2 ticket(s) deferred by overlaps (#1, #2)"},
		Pipeline: &fakePipeline{run: func(string) stages.Result { return stages.Result{Disposition: stages.Shipped} }},
		Limits:   Limits{PollInterval: time.Minute, TickInterval: time.Minute},
		Clock:    testClock{sleep: func(time.Duration) {}},
		Log:      r,
	})
	if r.saw("queue empty") {
		t.Errorf("a held queue must not narrate 'queue empty'; events = %v", r.events)
	}
	if k, ok := r.kindFor("loop — queue held: 2 ticket(s) deferred by overlaps (#1, #2); re-polling in 1m0s"); !ok || k != loopstream.KindIdle {
		t.Errorf("held idle kind = %q (found=%v), want %q; events = %v", k, ok, loopstream.KindIdle, r.events)
	}
}

// #329: a run whose session found the ticket already fixed on main by another
// ticket's commit is not released (it would re-run to the same stop) and not
// closed on the session's word: the loop keeps the claim, labels it blocked and
// comments the commit and the session's reason, asking a human to close it.
func TestResolvedOnMainHandsTheTicketToAHumanToClose(t *testing.T) {
	r := &recorder{}
	var released, blocked, comments []string
	code := Run(Deps{
		Host: &fakeHost{stopRequested: stopAfter(1)},
		Source: &fakeSource{
			next:    func() (string, bool) { return "BEH-329", true },
			release: func(id string) error { released = append(released, id); return nil },
			block:   func(id string) error { blocked = append(blocked, id); return nil },
			comment: func(id, body string) error { comments = append(comments, body); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				return stages.Result{Disposition: stages.ResolvedOnMain, ResolvedBy: "0123456789abcdef", ResolvedWhy: "BEH-314 added the helper"}
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 1},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none", released)
	}
	if want := []string{"BEH-329"}; !reflect.DeepEqual(blocked, want) {
		t.Errorf("blocked = %v, want %v", blocked, want)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "0123456789abcdef") || !strings.Contains(comments[0], "BEH-314 added the helper") || !strings.Contains(comments[0], "close") {
		t.Errorf("comments = %q, want one breadcrumb naming the commit and the reason and asking for a close", comments)
	}
	if !r.saw("already resolved on main") || r.saw("circuit breaker") {
		t.Errorf("events = %v, want the resolved stop narrated and the breaker untouched", r.events)
	}
}

// #368: a run whose session stopped blocked on a human is not released (it would
// re-run to the same stop): the loop keeps the claim, labels the ticket blocked so
// selection passes over it until a human removes the label, and posts the reason
// and questions as one comment. Selection here offers the ticket for as long as it
// is unlabelled, so a missing label would dispatch it again.
func TestSessionBlockedLabelsTheTicketBlockedAndCommentsTheQuestions(t *testing.T) {
	r := &recorder{}
	var released, blocked, comments []string
	runs := 0
	code := Run(Deps{
		Host: &fakeHost{stopRequested: stopAfter(3)},
		Source: &fakeSource{
			next: func() (string, bool) {
				if len(blocked) > 0 {
					return "", false
				}
				return "BEH-368", true
			},
			release: func(id string) error { released = append(released, id); return nil },
			block:   func(id string) error { blocked = append(blocked, id); return nil },
			comment: func(id, body string) error { comments = append(comments, body); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				runs++
				return stages.Result{OK: true, Disposition: stages.SessionBlocked, BlockedWhy: "the premise is false", BlockedQuestions: []string{"Keep the helper?", "Who owns the port?"}}
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 1},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if runs != 1 {
		t.Errorf("pipeline runs = %d, want 1: a blocked-labelled ticket is not dispatched again", runs)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none", released)
	}
	if want := []string{"BEH-368"}; !reflect.DeepEqual(blocked, want) {
		t.Errorf("blocked = %v, want %v", blocked, want)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "the premise is false") || !strings.Contains(comments[0], "- Keep the helper?") || !strings.Contains(comments[0], "- Who owns the port?") || !strings.Contains(comments[0], "remove the blocked label") {
		t.Errorf("comments = %q, want one comment carrying the reason and each question", comments)
	}
	if !r.saw("blocked on a human") || r.saw("circuit breaker") {
		t.Errorf("events = %v, want the block narrated and the breaker untouched", r.events)
	}
}

// #331, replaying BEH-1391: a merged ticket the tracker left in Todo is offered
// by selection every poll. The implementation stage skips it as already merged on
// main. Before the fix the loop released it to Todo and selected it again within
// seconds, until the breaker tripped. Now one pass settles it: the claim is kept,
// the ticket is labelled blocked with the merge commit on it, and the breaker does
// not count it.
func TestAlreadyOnMainSettlesTheTicketInOnePass(t *testing.T) {
	r := &recorder{}
	var released, blocked, comments []string
	runs := 0
	code := Run(Deps{
		Host: &fakeHost{stopRequested: stopAfter(4)},
		Source: &fakeSource{
			// Selection offers the ticket for as long as it sits in Todo unblocked.
			next: func() (string, bool) {
				if len(blocked) > 0 {
					return "", false
				}
				return "BEH-1391", true
			},
			release: func(id string) error { released = append(released, id); return nil },
			block:   func(id string) error { blocked = append(blocked, id); return nil },
			comment: func(id, body string) error { comments = append(comments, body); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				runs++
				return stages.Result{OK: true, Disposition: stages.AlreadyOnMain, ResolvedBy: "6996419aabbccddeeff00112233445566778899", ResolvedWhy: "BEH-1391: the fix (#88)"}
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 1},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if code != 0 || runs != 1 {
		t.Errorf("code = %d, runs = %d; want one pass and a clean stop", code, runs)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none: released, it is selected again", released)
	}
	if want := []string{"BEH-1391"}; !reflect.DeepEqual(blocked, want) {
		t.Errorf("blocked = %v, want %v", blocked, want)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "6996419aabbccddeeff00112233445566778899") || !strings.Contains(comments[0], "BEH-1391: the fix (#88)") {
		t.Errorf("comments = %q, want one breadcrumb naming the merge commit", comments)
	}
	if !r.saw("already merged on main") || r.saw("circuit breaker") {
		t.Errorf("events = %v, want the skip narrated and the breaker untouched", r.events)
	}
}

// #498: an umbrella whose every child is done is skipped before any session.
// As for AlreadyOnMain, one pass settles it: the claim is kept, the ticket is
// labelled blocked with a recommend-close breadcrumb naming the children, and the
// breaker does not count it.
func TestChildrenResolvedSettlesTheUmbrellaInOnePass(t *testing.T) {
	r := &recorder{}
	var released, blocked, comments []string
	runs := 0
	code := Run(Deps{
		Host: &fakeHost{stopRequested: stopAfter(4)},
		Source: &fakeSource{
			next: func() (string, bool) {
				if len(blocked) > 0 {
					return "", false
				}
				return "#490", true
			},
			release: func(id string) error { released = append(released, id); return nil },
			block:   func(id string) error { blocked = append(blocked, id); return nil },
			comment: func(id, body string) error { comments = append(comments, body); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result {
				runs++
				return stages.Result{OK: true, Disposition: stages.ChildrenResolved, ResolvedWhy: "#491, #492"}
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 1},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if code != 0 || runs != 1 {
		t.Errorf("code = %d, runs = %d; want one pass and a clean stop", code, runs)
	}
	if len(released) != 0 {
		t.Errorf("released = %v, want none: released, it is selected again", released)
	}
	if want := []string{"#490"}; !reflect.DeepEqual(blocked, want) {
		t.Errorf("blocked = %v, want %v", blocked, want)
	}
	if len(comments) != 1 || !strings.Contains(comments[0], "#491, #492") || !strings.Contains(comments[0], "close") {
		t.Errorf("comments = %q, want one recommend-close breadcrumb naming the children", comments)
	}
	if !r.saw("resolved by its sub-issues") || r.saw("circuit breaker") {
		t.Errorf("events = %v, want the skip narrated and the breaker untouched", r.events)
	}
}

// #366: a second run of a ticket whose run lock another live run holds launched
// no session. The loop leaves the claim to the live run — releasing it would put
// a ticket a run is still working back in Todo — tries no recovery, counts no
// attempt and no failure, and moves on to the next ticket without backing off.
func TestARunSkippedForALiveRunLeavesItsClaimAndMovesOn(t *testing.T) {
	r := &recorder{}
	queue := []string{"#366", "#367"}
	var ran, released, recovered []string
	slept := time.Duration(0)
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			stopRequested: func() bool { return len(queue) == 0 },
		},
		Source: &fakeSource{
			next: func() (string, bool) {
				key := queue[0]
				queue = queue[1:]
				return key, true
			},
			release: func(key string) error { released = append(released, key); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(key string) stages.Result {
				ran = append(ran, key)
				if key == "#366" {
					return stages.Result{Disposition: stages.RunLive}
				}
				return stages.Result{OK: true, Disposition: stages.Shipped}
			},
			recover: func(key string) (stages.Result, bool) {
				recovered = append(recovered, key)
				return stages.Result{}, false
			},
		},
		Limits: Limits{
			PollInterval:           time.Minute,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1,
			MaxTickets:             1,
		},
		Clock: testClock{sleep: func(d time.Duration) { slept += d }},
		Log:   r,
	})
	if code != 0 || len(ran) != 2 || ran[1] != "#367" {
		t.Fatalf("code = %d, ran = %v; want #366 skipped and #367 run — the skip is no attempt toward MaxTickets", code, ran)
	}
	if len(released) != 0 || len(recovered) != 0 {
		t.Errorf("released = %v, recovered = %v; the live run owns #366's claim and its worktree", released, recovered)
	}
	if slept != 0 {
		t.Errorf("slept %s; a skip moves straight on to the next ticket", slept)
	}
	if r.saw("circuit breaker") {
		t.Errorf("a skip must not trip the breaker; events = %v", r.events)
	}
	if k, ok := r.kindFor("#366 skipped — another live run holds its run lock"); !ok || k != loopstream.KindItemSkipped {
		t.Errorf("record kind = %q (found=%v), want %q; events = %v", k, ok, loopstream.KindItemSkipped, r.events)
	}
}

// #366: the committed-fix recovery takes the run lock too. One that finds another
// run live on the ticket leaves the claim to it, rather than falling through to
// the no-PR release.
func TestARecoverySkippedForALiveRunLeavesItsClaim(t *testing.T) {
	r := &recorder{}
	var released []string
	ran := 0
	Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			stopRequested: func() bool { return ran >= 1 },
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "#366", true },
			release: func(key string) error { released = append(released, key); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{} },
			recover: func(string) (stages.Result, bool) {
				return stages.Result{Disposition: stages.RunLive}, true
			},
		},
		Limits: Limits{PollInterval: time.Minute, TickInterval: 2 * time.Second, MaxConsecutiveFailures: 1},
		Clock:  testClock{sleep: func(time.Duration) {}},
		Log:    r,
	})
	if len(released) != 0 {
		t.Errorf("released = %v; another live run holds #366", released)
	}
	if r.saw("circuit breaker") || !r.saw("#366 skipped — another live run holds its run lock") {
		t.Errorf("want the skip narrated and the breaker untouched; events = %v", r.events)
	}
}

// A Pipeline runs its work under its RunLock, which sees the item's key and the
// run's id, and runs it bare when it has none (#416).
func TestRunLockUnderRunsTheWorkInsideTheLock(t *testing.T) {
	var held []string
	lock := RunLock(func(key, runID string, run func() stages.Result) stages.Result {
		held = append(held, key+" "+runID)
		res := run()
		held = append(held, "released")
		return res
	})
	ran := false
	got := lock.Under("PR-416", "run-a", func() stages.Result {
		ran = true
		if len(held) != 1 {
			t.Errorf("the work ran outside the lock: %v", held)
		}
		return stages.Result{OK: true, Disposition: stages.Shipped}
	})
	if !ran || got.Disposition != stages.Shipped || !reflect.DeepEqual(held, []string{"PR-416 run-a", "released"}) {
		t.Errorf("ran %v, got %+v, held %v; want the work run once inside PR-416's lock and its Result returned", ran, got, held)
	}

	var none RunLock
	if got := none.Under("PR-416", "run-b", func() stages.Result { return stages.Result{OK: true} }); !got.OK {
		t.Errorf("a nil RunLock = %+v, want the work run bare", got)
	}
}

// #421: three PR runs in a row whose CI was still pending past the poll budget,
// with nothing pushed, leave the breaker untouched even at threshold 1. Each
// releases its claim without the no-PR breadcrumb, and the stream says CI is
// pending, not that the run failed to ship.
func TestCIPendingThreeTimesInARowDoesNotTripTheBreaker(t *testing.T) {
	r := &recorder{}
	ran := 0
	var released []string
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return ran >= 3 },
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "PR-1384", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.CIPending} },
		},
		Limits: Limits{
			PollInterval:           10 * time.Second,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 1,
		},
		Clock: testClock{sleep: func(time.Duration) {}},
		Log:   r,
	})
	if code != 0 || ran != 3 {
		t.Errorf("code = %d, ran = %d; want three runs and a clean stop", code, ran)
	}
	if r.saw("circuit breaker") || r.saw("pushed nothing") {
		t.Errorf("CI still pending is neither a breaker strike nor a no-PR release; events = %v", r.events)
	}
	if want := []string{"PR-1384", "PR-1384", "PR-1384"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v", released, want)
	}
	if k, ok := r.kindFor("PR-1384 CI still pending past the poll budget"); !ok || k != loopstream.KindTicketReleased {
		t.Errorf("record kind = %q (found=%v), want %q; events = %v", k, ok, loopstream.KindTicketReleased, r.events)
	}
}

// #466: a PR run whose checks poll GitHub refused, with nothing pushed, read no CI
// state. It is a failed run, so the breaker counts it: a credential fault would
// sink every PR. Each releases its claim, says so in the stream, and waits one
// poll before the PR is worked again.
func TestCIAuthFailedReleasesTheClaimWaitsAPollAndCountsTowardTheBreaker(t *testing.T) {
	r := &recorder{}
	ran := 0
	var released []string
	var slept []time.Duration
	code := Run(Deps{
		Host: &fakeHost{
			clearStop:     func() error { return nil },
			fetchMain:     func() error { return nil },
			stopRequested: func() bool { return ran >= 5 },
		},
		Source: &fakeSource{
			next:    func() (string, bool) { return "PR-1466", true },
			release: func(id string) error { released = append(released, id); return nil },
		},
		Pipeline: &fakePipeline{
			run: func(string) stages.Result { ran++; return stages.Result{Disposition: stages.CIAuthFailed} },
		},
		Limits: Limits{
			PollInterval:           10 * time.Second,
			TickInterval:           2 * time.Second,
			MaxConsecutiveFailures: 2,
		},
		Clock: testClock{sleep: func(d time.Duration) { slept = append(slept, d) }},
		Log:   r,
	})
	if ran != 2 || !r.saw("circuit breaker tripped") {
		t.Errorf("code = %d, ran = %d; want the breaker tripped on the second refused poll; events = %v", code, ran, r.events)
	}
	if want := []string{"PR-1466", "PR-1466"}; !reflect.DeepEqual(released, want) {
		t.Errorf("released = %v, want %v", released, want)
	}
	if k, ok := r.kindFor("PR-1466 CI watch read no CI state"); !ok || k != loopstream.KindTicketReleased {
		t.Errorf("record kind = %q (found=%v), want %q; events = %v", k, ok, loopstream.KindTicketReleased, r.events)
	}
	// The first run waits one poll, in ticks; the second trips the breaker first.
	var waited time.Duration
	for _, d := range slept {
		waited += d
	}
	if waited != 10*time.Second {
		t.Errorf("slept %v, want one poll interval before the PR is worked again", slept)
	}
}
