package session

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is the monotonic clock a replayed stream runs on.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// timedLine is one stream-json line and the active time it arrived at.
type timedLine struct {
	at   time.Duration
	line string
}

// replayReader hands pumpStdout one line per Read. Before it moves the clock to
// the next line's time it runs the watchdog's poll at every tick in the gap, so a
// tick sees exactly the lines the pump had read by then, as in Run.
type replayReader struct {
	lines []timedLine
	clock *fakeClock
	base  time.Time
	// tick is called at each watchdog poll with the active time and the time since
	// the last line (the heartbeat).
	tick     func(active, idle time.Duration)
	last     time.Duration
	nextTick time.Duration
}

func (r *replayReader) pollUntil(to time.Duration) {
	for ; r.nextTick <= to; r.nextTick += watchdogPollInterval {
		r.clock.set(r.base.Add(r.nextTick))
		r.tick(r.nextTick, r.nextTick-r.last)
	}
}

func (r *replayReader) Read(p []byte) (int, error) {
	if len(r.lines) == 0 {
		return 0, io.EOF
	}
	l := r.lines[0]
	r.lines = r.lines[1:]
	r.pollUntil(l.at - time.Nanosecond)
	r.clock.set(r.base.Add(l.at))
	r.last = l.at
	return copy(p, l.line+"\n"), nil
}

func apiRetryLine(attempt int) string {
	return fmt.Sprintf(`{"type":"system","subtype":"api_retry","attempt":%d,"max_retries":10,"retry_delay_ms":32000,"error_status":null,"error":"unknown","session_id":"a1b2"}`, attempt)
}

const (
	lineAssistantTool = `{"type":"assistant","message":{"model":"claude-opus-5-5","content":[{"type":"tool_use","name":"Bash"}]},"session_id":"a1b2"}`
	lineUserResult    = `{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]},"session_id":"a1b2"}`
)

// replay pumps lines through pumpStdout on a fake clock, polling the watchdog
// every watchdogPollInterval as Run does, and returns the first verdict that
// reaps the session (with the active time it fired at) or a zero verdict.
func replay(t *testing.T, lines []timedLine, hardCap, idle time.Duration) (watchVerdict, time.Duration) {
	t.Helper()
	base := time.Unix(1_800_000_000, 0)
	clock := &fakeClock{t: base}
	retry := newRetryWindows(clock.now)
	var (
		reaped   watchVerdict
		reapedAt time.Duration
	)
	r := &replayReader{lines: lines, clock: clock, base: base, nextTick: watchdogPollInterval}
	r.tick = func(active, idleElapsed time.Duration) {
		if reaped.reason != "" {
			return
		}
		if v, _ := watchTick(active, idleElapsed, retry, hardCap, idle); v.reason != "" {
			reaped, reapedAt = v, active
		}
	}
	pumpStdout(r, "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, retry)
	return reaped, reapedAt
}

// The #489 incident, replayed: six minutes of real tool turns, then the host's
// DNS went away. The CLI sat in api_retry backoff (error "unknown", error_status
// null, attempts climbing to max_retries) for 14 minutes, got one short burst of
// tool turns through when the network came back, then retried for 14 more
// minutes before the final turns and the result. About 8 minutes of the session's
// 36 active minutes were real work. A 30-minute cap killed it at minute 30,
// in the second retry window; the retry time is now not charged, so it runs to
// its result.
func TestWatchdogDoesNotChargeAPIRetryBackoffToTheCap(t *testing.T) {
	const hardCap, idle = 30 * time.Minute, 20 * time.Minute
	var lines []timedLine
	add := func(at time.Duration, line string) { lines = append(lines, timedLine{at, line}) }
	add(0, `{"type":"system","subtype":"init","session_id":"a1b2","model":"claude-opus-5-5"}`)
	for at := 30 * time.Second; at <= 6*time.Minute; at += 30 * time.Second {
		add(at-15*time.Second, lineAssistantTool)
		add(at, lineUserResult)
	}
	retryRound := func(from time.Duration) {
		for k := 0; k < 10; k++ {
			add(from+time.Duration(k)*90*time.Second, apiRetryLine(k+1))
		}
	}
	retryRound(6*time.Minute + 10*time.Second) // last attempt at 19:40
	add(20*time.Minute, lineAssistantTool)     // the network came back
	add(20*time.Minute+15*time.Second, lineUserResult)
	add(20*time.Minute+30*time.Second, lineAssistantTool)
	add(20*time.Minute+45*time.Second, lineUserResult)
	retryRound(21 * time.Minute) // last attempt at 34:30
	add(35*time.Minute, lineAssistantTool)
	add(35*time.Minute+20*time.Second, lineUserResult)
	add(36*time.Minute, `{"type":"assistant","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"Done."}]},"session_id":"a1b2"}`)
	add(36*time.Minute+10*time.Second, `{"type":"result","subtype":"success","is_error":false,"num_turns":30,"result":"Done.","total_cost_usd":1.2,"session_id":"a1b2"}`)

	if v, at := replay(t, lines, hardCap, idle); v.reason != "" {
		t.Fatalf("session reaped at %s active with %q; the api_retry backoff must not count toward the cap", at, v.reason)
	}
}

// The discount is bounded by the cap, so a CLI that retries forever, its events
// keeping the heartbeat alive, is still reaped: at twice the cap of active time,
// as a cap hit.
func TestWatchdogStillReapsACLIThatRetriesForever(t *testing.T) {
	const hardCap, idle = 30 * time.Minute, 20 * time.Minute
	lines := []timedLine{{0, lineAssistantTool}, {30 * time.Second, lineUserResult}}
	for at, k := time.Minute, 1; at <= 3*time.Hour; at, k = at+32*time.Second, k+1 {
		lines = append(lines, timedLine{at, apiRetryLine(k%10 + 1)})
	}
	v, at := replay(t, lines, hardCap, idle)
	if !v.capHit {
		t.Fatalf("verdict = %+v, want the cap to reap a CLI that never stops retrying", v)
	}
	if at < 2*hardCap || at > 2*hardCap+2*time.Minute {
		t.Errorf("reaped at %s active, want about twice the %s cap", at, hardCap)
	}
}

// A stream that dies inside a retry window is reaped by the idle window, not
// kept alive by the discount.
func TestWatchdogReapsAStreamThatDiesInARetryWindow(t *testing.T) {
	const hardCap, idle = 30 * time.Minute, 20 * time.Minute
	lines := []timedLine{
		{0, lineAssistantTool},
		{30 * time.Second, lineUserResult},
		{time.Minute, apiRetryLine(1)},
		{3 * time.Hour, lineAssistantTool},
	}
	v, at := replay(t, lines, hardCap, idle)
	if v.reason == "" || v.capHit {
		t.Fatalf("verdict = %+v, want the idle window to reap a dead stream", v)
	}
	if at > time.Minute+idle+watchdogPollInterval {
		t.Errorf("reaped at %s active, want within the %s idle window of the last line", at, idle)
	}
}

// Without any api_retry, the cap is charged every active minute, as before.
func TestWatchdogChargesTheCapWithoutRetries(t *testing.T) {
	const hardCap, idle = 30 * time.Minute, 20 * time.Minute
	var lines []timedLine
	for at := time.Duration(0); at <= time.Hour; at += time.Minute {
		lines = append(lines, timedLine{at, lineAssistantTool})
	}
	v, at := replay(t, lines, hardCap, idle)
	if !v.capHit || at > hardCap+watchdogPollInterval {
		t.Fatalf("verdict = %+v at %s, want the cap hit at %s", v, at, hardCap)
	}
}

// The end-of-session line charges the cap the active time less the retry
// discount, and names the discount, so an operator can tell the API outage from
// the session's own work.
func TestSessionSummaryNamesTheAPIRetryDiscount(t *testing.T) {
	s := sessionSummary(36*time.Minute, 28*time.Minute, 36*time.Minute, 30*time.Minute)
	if !strings.Contains(s, "active 8m0s of 30m0s cap") {
		t.Errorf("want the charged 8m against the cap, got: %q", s)
	}
	if !strings.Contains(s, "~28m0s of API retry backoff not counted toward the cap") {
		t.Errorf("want the 28m discount named, got: %q", s)
	}
	if strings.Contains(s, "slept") {
		t.Errorf("the discount is not host sleep, got: %q", s)
	}
}
