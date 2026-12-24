package session

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danoleary/agent-harness/internal/loopstream"
)

// Host-sleep time must NOT count against the cap or the idle window (BEH-608).
// watchReason is fed MONOTONIC elapsed durations, which freeze while the host
// sleeps — so a session that was active right up until the host slept, then slept
// ~2h past its wall-clock cap, has only ~2 min of active time and is not killed.
// The earlier wall-clock behaviour (sleep counted, so the cap tripped on wake)
// burned the whole session cap re-deriving identical work across re-launches; the
// no-indefinite-hang guarantee BEH-386 secured comes from the polling ticker
// resuming after wake, not from charging slept time.
func TestWatchReasonExcludesSleepFromLimits(t *testing.T) {
	cap := 30 * time.Minute
	idle := 20 * time.Minute
	// Host slept ~2h, but the monotonic (active) clock advanced only ~2 min, and the
	// stream was alive right up to the sleep (idle elapsed ~2 min too).
	activeElapsed := 2 * time.Minute
	idleElapsed := 2 * time.Minute

	if reason := watchReason(activeElapsed, idleElapsed, cap, idle); reason != "" {
		t.Errorf("host-sleep time must not trip the cap or idle window, got: %q", reason)
	}
}

type fakeLog struct {
	teed    []string
	events  []string
	records []loopstream.Record
}

func (f *fakeLog) Event(msg string) { f.events = append(f.events, msg) }
func (f *fakeLog) Structured(r loopstream.Record) {
	f.events = append(f.events, r.Message)
	f.records = append(f.records, r)
}
func (f *fakeLog) TeeLine(_, raw string) { f.teed = append(f.teed, strings.TrimSuffix(raw, "\n")) }

const (
	lineSystem   = `{"type":"system","subtype":"init"}`
	lineToolUse  = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit"}]}}`
	lineResult   = `{"type":"result","subtype":"success","duration_ms":1000}`
	lineRefusal  = `{"type":"result","subtype":"success","is_error":true,"result":"API Error: Claude Code is unable to respond to this request, which appears to violate our Usage Policy. If you are seeing this refusal repeatedly, try running /model to switch models."}`
	lineCap      = `{"type":"result","subtype":"success","is_error":true,"result":"Spending cap reached resets 8:20am"}`
	lineTurnZero = `{"type":"result","subtype":"success","is_error":false,"num_turns":3,"result":"","duration_ms":400}`
	lineVerdict  = `{"type":"assistant","message":{"content":[{"type":"text","text":"## Review: feat/x  (BEH-1 — intent)   2 files, +5/-1"}]}}`
	lineBlocked  = `{"type":"assistant","message":{"content":[{"type":"text","text":"## Review: feat/x  (BEH-1 — intent)   2 files, +5/-1\n\nDisposition: blocked — needs a human call"}]}}`
)

// Narrated stream events are mirrored into the global loop.jsonl with their
// structured kind (ADR-0005): a tool_use turn is KindToolUse, a terminal result is
// KindSessionResult — so the viewer counts activity and sees the session end
// without re-parsing the console prose.
func TestPumpStdoutMirrorsStructuredKinds(t *testing.T) {
	log := &fakeLog{}
	pumpStdout(strings.NewReader(lineSystem+"\n"+lineToolUse+"\n"+lineResult), "x.jsonl", false, log, &bytes.Buffer{}, nil)

	var kinds []loopstream.Kind
	for _, r := range log.records {
		kinds = append(kinds, r.Kind)
	}
	// system/init narrates nothing; tool_use then result narrate two structured events.
	want := []loopstream.Kind{loopstream.KindToolUse, loopstream.KindSessionResult}
	if len(kinds) != len(want) {
		t.Fatalf("structured kinds = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Errorf("structured kind[%d] = %q, want %q", i, kinds[i], want[i])
		}
	}
}

// A spending-cap abort carries the exact reset time in its message ("resets 8:20am");
// pumpStdout resolves it alongside the abort flag so Run can surface it and the loop can
// back off until the cap actually clears rather than a fixed guess (BEH-708). The hour
// and minute are invariant regardless of what "now" the resolution ran against.
func TestPumpStdoutCapturesSpendingCapResetTime(t *testing.T) {
	flags := pumpStdout(strings.NewReader(lineCap+"\n"), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !flags.spendingCapAbort {
		t.Fatal("expected the spending-cap abort flag to be set")
	}
	if flags.spendingCapResetTime.IsZero() {
		t.Fatal("expected a resolved reset time alongside the abort")
	}
	if h, m := flags.spendingCapResetTime.Hour(), flags.spendingCapResetTime.Minute(); h != 8 || m != 20 {
		t.Errorf("reset time = %02d:%02d, want 08:20 (from the cap message)", h, m)
	}
}

// #407: the CLI's five-hour usage window rejected the session at launch, and the
// stream said so in structured form before any prose: a rejected rate_limit_event,
// a synthetic assistant turn with error "rate_limit", then an is_error result that
// billed $0. The pump reports a spending-cap abort with the event's exact epoch as
// the reset. The $0 result still reads as no real turns; the stages check the cap
// first, so it is not BEH-691's "needs a human".
func TestPumpStdoutReadsTheSessionLimitAbortAsACapAbort(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"a1b2","model":"claude-opus-5-5"}`,
		`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1795755600,"rateLimitType":"five_hour","overageStatus":"rejected","isUsingOverage":false},"uuid":"7c1d","session_id":"a1b2"}`,
		`{"type":"assistant","message":{"id":"msg_1","model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"You've hit your session limit · resets 3am (UTC)"}]},"error":"rate_limit","session_id":"a1b2"}`,
		`{"type":"result","subtype":"success","is_error":true,"duration_ms":412,"num_turns":1,"result":"You've hit your session limit · resets 3am (UTC)","total_cost_usd":0,"session_id":"a1b2"}`,
	}, "\n") + "\n"
	flags := pumpStdout(strings.NewReader(stream), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !flags.spendingCapAbort {
		t.Fatal("the session-limit abort must be reported as a spending-cap abort")
	}
	if want := time.Unix(1795755600, 0); !flags.spendingCapResetTime.Equal(want) {
		t.Errorf("reset time = %s, want the event's epoch %s", flags.spendingCapResetTime, want)
	}
}

// #486: the host lost DNS mid-review. The CLI retried the request ten times
// (api_retry), then ended the session on its synthetic API-error turn and an
// api_error result. The pump reports an API transport error, and none of the
// classes that would read it as a cap or a usage-policy refusal.
func TestPumpStdoutReportsAnAPITransportError(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"a1b2","model":"claude-opus-5-5"}`,
		lineToolUse,
		`{"type":"system","subtype":"api_retry","attempt":10,"max_retries":10,"retry_delay_ms":32000,"error_status":null,"error":"unknown","session_id":"a1b2"}`,
		`{"type":"assistant","message":{"id":"msg_9","model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"}]},"error":"server_error","is_api_error_message":true,"session_id":"a1b2"}`,
		`{"type":"result","subtype":"success","is_error":true,"duration_ms":1834000,"num_turns":41,"result":"API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)","terminal_reason":"api_error","total_cost_usd":3.12,"session_id":"a1b2"}`,
	}, "\n") + "\n"
	flags := pumpStdout(strings.NewReader(stream), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !flags.apiTransportError {
		t.Fatal("the ENOTFOUND end must be reported as an API transport error")
	}
	if flags.spendingCapAbort || flags.usagePolicyRefusal || flags.noRealTurns {
		t.Errorf("flags = %+v, want only the transport error", flags)
	}

	clean := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if clean.apiTransportError {
		t.Error("a clean run must not report an API transport error")
	}
}

// pumpStdout reports whether the review session emitted its seven-lens verdict
// (the "## Review:" report header — BEH-525), so Run can tell a completed review
// from one cut short before the report (e.g. an OOM mid-gate). A stream that never
// reaches the report reports false even though it ends on a benign result.
func TestPumpStdoutReportsReviewVerdict(t *testing.T) {
	reviewed := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineVerdict+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !reviewed.reviewVerdictEmitted {
		t.Error("expected the review verdict to be reported when the report header appears")
	}

	clean := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if clean.reviewVerdictEmitted {
		t.Error("a stream that never emitted the report header must not report a verdict")
	}
}

// pumpStdout reports whether the review verdict declared a blocked disposition
// (BEH-580) — an unresolved Blocker/Important finding the autonomous reviewer could
// not resolve — so Run can fail the push closed instead of opening a PR with the
// finding unaddressed. A clear verdict reports the verdict but not the block.
func TestPumpStdoutReportsBlockedReviewVerdict(t *testing.T) {
	blocked := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineBlocked+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !blocked.reviewBlocked {
		t.Error("expected a blocked disposition to be reported when the verdict declares it")
	}
	if !blocked.reviewVerdictEmitted {
		t.Error("a blocked verdict is still a verdict — reviewVerdictEmitted must also be set")
	}

	clear := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineVerdict+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if clear.reviewBlocked {
		t.Error("a clear verdict (no blocked disposition) must not report a block")
	}
}

// pumpStdout reports whether the stream carried a terminal usage-policy refusal
// (BEH-389) so Run can flag the session as retryable. A stream without one
// reports false even though it ends on a (benign) result.
func TestPumpStdoutReportsUsagePolicyRefusal(t *testing.T) {
	log := &fakeLog{}
	var echo bytes.Buffer

	refused := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineRefusal), "x.jsonl", false, log, &echo, nil)
	if !refused.usagePolicyRefusal {
		t.Error("expected a usage-policy refusal to be reported")
	}

	clean := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if clean.usagePolicyRefusal {
		t.Error("a clean run must not report a usage-policy refusal")
	}
}

// pumpStdout reports whether the stream carried a terminal spending-cap abort
// (BEH-494) so Run can flag it as a distinct retry-after-reset class. A clean run
// (and a usage-policy refusal) reports no cap abort.
func TestPumpStdoutReportsSpendingCapAbort(t *testing.T) {
	capped := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineCap), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !capped.spendingCapAbort {
		t.Error("expected a spending-cap abort to be reported")
	}
	if capped.usagePolicyRefusal {
		t.Error("a spending-cap abort must not be reported as a usage-policy refusal")
	}

	clean := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if clean.spendingCapAbort {
		t.Error("a clean run must not report a spending-cap abort")
	}
}

// pumpStdout reports whether the stream ended on a turn-0 no-op (BEH-709) — the
// masked-success crash that exits 0 with is_error=false — so Run can surface it on
// its Outcome and the retrospective completion check can name it distinctly rather
// than as "✓ session success". A clean run reports no turn-0 no-op.
func TestPumpStdoutReportsTurnZeroNoOp(t *testing.T) {
	crashed := pumpStdout(strings.NewReader(lineSystem+"\n"+lineTurnZero), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if !crashed.turnZeroNoOp {
		t.Error("expected a turn-0 no-op to be reported")
	}

	clean := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if clean.turnZeroNoOp {
		t.Error("a clean run must not report a turn-0 no-op")
	}
}

// The idle heartbeat must fire when the stream stops producing output (in active,
// monotonic time) for longer than the idle limit, even though the hard cap is
// nowhere near. This is the path that catches a genuinely dead API stream: the cap
// may have hours left, but no bytes have arrived while the host was awake, so the
// container is killed.
func TestWatchReasonFiresIdleWhenStreamSilent(t *testing.T) {
	cap := 2 * time.Hour     // plenty of cap left
	idle := 10 * time.Minute // heartbeat window
	activeElapsed := 15 * time.Minute
	idleElapsed := 11 * time.Minute // 11 min of active silence since last byte

	reason := watchReason(activeElapsed, idleElapsed, cap, idle)
	if reason == "" {
		t.Fatal("expected the idle heartbeat to fire on a silent stream")
	}
	if !strings.Contains(reason, "activity") {
		t.Errorf("expected an idle/activity reason, got: %q", reason)
	}
}

// A genuine awake overrun — the agent kept streaming past the cap, no sleep
// involved — must still trip the cap. Active time exceeds hardCap while the stream
// was live until moments ago, so the cap path fires.
func TestWatchReasonFiresCapOnAwakeOverrun(t *testing.T) {
	cap := 30 * time.Minute
	idle := 20 * time.Minute
	activeElapsed := 31 * time.Minute // 31 min of real, active work
	idleElapsed := 1 * time.Minute    // stream alive a minute ago

	reason := watchReason(activeElapsed, idleElapsed, cap, idle)
	if !strings.Contains(reason, "cap") {
		t.Errorf("expected the cap to fire on a genuine awake overrun, got: %q", reason)
	}
}

// When both limits are breached at the observation tick, the one whose deadline
// came first must be reported (the truthful cause). A session that went idle ~5
// min in and then ran past the cap was dead before the cap; the idle window was
// crossed first (active 5 min + 20 min idle = 25 min < 30 min cap), so the reason
// must name the dead stream, not the cap (the BEH-538 truthfulness property,
// preserved on the active-time axis).
func TestWatchReasonReportsTheLimitCrossedFirst(t *testing.T) {
	cap := 30 * time.Minute
	idle := 20 * time.Minute
	// Last byte at active-minute 5, then silence; observed at active-minute 40 (both
	// limits now past). lastActivityAt = 40 - 35 = 5 min.
	activeElapsed := 40 * time.Minute
	idleElapsed := 35 * time.Minute

	reason := watchReason(activeElapsed, idleElapsed, cap, idle)
	if !strings.Contains(reason, "activity") {
		t.Errorf("a session that went idle before the cap must be reported as a dead stream, got: %q", reason)
	}
	if strings.Contains(reason, "cap") {
		t.Errorf("must not blame the cap for a stall the idle window caught first, got: %q", reason)
	}
}

// The watchdog contract: no kill when both limits have headroom; each limit is
// disabled by a non-positive value (so a caller can opt out of either); and when
// both are breached the one whose deadline came first is reported (the truthful
// cause — see TestWatchReasonReportsTheLimitCrossedFirst).
func TestWatchReasonContract(t *testing.T) {
	// Both within limits → no kill.
	if r := watchReason(5*time.Minute, 5*time.Minute, 30*time.Minute, 10*time.Minute); r != "" {
		t.Errorf("expected no kill with headroom, got: %q", r)
	}

	// cap disabled (<=0): a huge active elapsed must not trip the cap; idle still
	// governs (and here the stream is live, so no kill).
	if r := watchReason(100*time.Hour, 0, 0, 10*time.Minute); r != "" {
		t.Errorf("cap<=0 must disable the cap, got: %q", r)
	}

	// idle disabled (<=0): a long active silence must not trip idle; cap still
	// governs (and here the cap has headroom).
	if r := watchReason(20*time.Minute, 20*time.Minute, 30*time.Minute, 0); r != "" {
		t.Errorf("idle<=0 must disable the heartbeat, got: %q", r)
	}

	// Both breached, idle deadline first (idle from the start, lastActivityAt = 0) →
	// idle reported.
	if r := watchReason(100*time.Hour, 100*time.Hour, 30*time.Minute, 10*time.Minute); !strings.Contains(r, "activity") {
		t.Errorf("expected the idle stall (crossed first) to be reported, got: %q", r)
	}

	// Both breached, cap deadline first (stream alive until active-minute 25, so the
	// idle deadline is minute 35, later than the minute-30 cap) → cap reported.
	if r := watchReason(100*time.Hour, 100*time.Hour-25*time.Minute, 30*time.Minute, 10*time.Minute); !strings.Contains(r, "cap") {
		t.Errorf("expected the cap (crossed first) to be reported, got: %q", r)
	}
}

// watchLimit classifies which limit fired so the watchdog can flag a cap-kill (a
// 137 that must NOT be treated as a bare OOM — BEH-668). capHit is true only when
// the CAP is the fired limit; an idle-window kill, or no kill at all, leaves it
// false. The tie-break mirrors watchReason: when both are crossed, the limit whose
// deadline elapsed first wins.
func TestWatchLimitClassifiesCapVsIdle(t *testing.T) {
	cases := []struct {
		name                                    string
		activeElapsed, idleElapsed, cap, idleTO time.Duration
		wantReason                              string // substring, "" means no kill
		wantCap                                 bool
	}{
		{"cap alone", 30 * time.Minute, 1 * time.Minute, 30 * time.Minute, 10 * time.Minute, "cap", true},
		{"idle alone", 20 * time.Minute, 10 * time.Minute, 30 * time.Minute, 10 * time.Minute, "activity", false},
		{"both, cap deadline first", 100 * time.Hour, 100*time.Hour - 25*time.Minute, 30 * time.Minute, 10 * time.Minute, "cap", true},
		{"both, idle deadline first", 100 * time.Hour, 100 * time.Hour, 30 * time.Minute, 10 * time.Minute, "activity", false},
		{"neither", 5 * time.Minute, 5 * time.Minute, 30 * time.Minute, 10 * time.Minute, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := watchLimit(c.activeElapsed, c.idleElapsed, c.cap, c.idleTO)
			if c.wantReason == "" && v.reason != "" {
				t.Fatalf("expected no kill, got reason %q", v.reason)
			}
			if c.wantReason != "" && !strings.Contains(v.reason, c.wantReason) {
				t.Fatalf("reason %q does not contain %q", v.reason, c.wantReason)
			}
			if v.capHit != c.wantCap {
				t.Errorf("capHit = %v, want %v (reason %q)", v.capHit, c.wantCap, v.reason)
			}
		})
	}
}

// When a kill does land and the host also slept during the session, the kill log
// names the slept time as context — confirming it was excluded, not charged
// (BEH-608). The gap between wall-elapsed and monotonic (active) elapsed at kill
// time is exactly the time slept, so a 30 min active cap reached after 66 min of
// wall time reads as "host also slept ~36m — not counted".
func TestSleepNoteSurfacesHostSleep(t *testing.T) {
	note := sleepNote(66*time.Minute, 30*time.Minute)
	if !strings.Contains(note, "slept") {
		t.Errorf("expected the note to name host sleep, got: %q", note)
	}
	if !strings.Contains(note, "36m") {
		t.Errorf("expected the note to quantify ~36m of sleep, got: %q", note)
	}
}

// With no sleep, wall and monotonic elapsed track within scheduling jitter, so the
// kill log carries no sleep note — the common case (a genuine overrun or a stall
// while the host was awake) stays clean.
func TestSleepNoteEmptyWhenWallTracksMonotonic(t *testing.T) {
	if note := sleepNote(30*time.Minute+200*time.Millisecond, 30*time.Minute); note != "" {
		t.Errorf("expected no sleep note when wall tracks monotonic, got: %q", note)
	}
}

// The end-of-session accounting line reports the ACTIVE (monotonic) elapsed the cap
// actually bounds, against the cap — the only number comparable to `cap N min`
// (BEH-688). Without a sleep, active tracks wall, so the line stays a clean
// "active … of … cap" with no sleep note.
func TestSessionSummaryReportsActiveAgainstCap(t *testing.T) {
	s := sessionSummary(28*time.Minute, 0, 28*time.Minute+300*time.Millisecond, 30*time.Minute)
	if !strings.Contains(s, "active 28m") {
		t.Errorf("expected the active elapsed the cap bounds, got: %q", s)
	}
	if !strings.Contains(s, "30m0s cap") {
		t.Errorf("expected the cap named so active and cap are comparable, got: %q", s)
	}
	if strings.Contains(s, "slept") {
		t.Errorf("no host sleep → no sleep note, got: %q", s)
	}
}

// The whole point of the line (BEH-688): claude's own wall-clock `duration_ms`
// reads far above the cap when the host slept mid-session, since host sleep is
// excluded from the cap but not from wall time. A session with only 28m of active
// work but 64m of wall time must report 28m against the 30m cap (NOT blown) and
// name the ~36m of excluded sleep, so the large claude duration is explained rather
// than read as a 2x cap overrun.
func TestSessionSummaryExplainsWallInflationAsExcludedSleep(t *testing.T) {
	s := sessionSummary(28*time.Minute, 0, 64*time.Minute, 30*time.Minute)
	if !strings.Contains(s, "active 28m") {
		t.Errorf("active time (under the cap) must be reported, got: %q", s)
	}
	if !strings.Contains(s, "36m") || !strings.Contains(s, "slept") {
		t.Errorf("expected the ~36m of excluded host sleep named, got: %q", s)
	}
}

// A disabled cap (<=0) has nothing to compare against, so the line reports the bare
// active elapsed with no "cap" clause.
func TestSessionSummaryOmitsCapWhenDisabled(t *testing.T) {
	s := sessionSummary(12*time.Minute, 0, 12*time.Minute, 0)
	if !strings.Contains(s, "active 12m") {
		t.Errorf("expected the active elapsed, got: %q", s)
	}
	if strings.Contains(s, "cap") {
		t.Errorf("a disabled cap must not be named, got: %q", s)
	}
}

// heartbeatReader is the liveness tap on the docker stdout stream: every read
// that returns bytes counts as a heartbeat, and a read that returns no bytes
// (EOF / empty) must not — so a dead stream (which only ever returns 0/EOF or
// blocks) produces no heartbeats and the idle watchdog can kill it.
func TestHeartbeatReaderBeatsOnDataNotOnEmptyRead(t *testing.T) {
	var beats int
	hr := heartbeatReader{r: strings.NewReader("ab"), beat: func() { beats++ }}

	buf := make([]byte, 1)
	for {
		if _, err := hr.Read(buf); err != nil {
			break // io.EOF on the read past "ab"
		}
	}

	if beats != 2 {
		t.Errorf("expected one beat per non-empty read (2), got %d", beats)
	}
}

// Non-verbose: every stdout line is teed raw, and narratable lines surface as
// concise events (the default console view).
func TestPumpStdoutTeesAllAndNarrates(t *testing.T) {
	in := strings.Join([]string{lineSystem, lineToolUse, lineResult}, "\n")
	log := &fakeLog{}
	var echo bytes.Buffer

	pumpStdout(strings.NewReader(in), "implementation-x.jsonl", false, log, &echo, nil)

	if len(log.teed) != 3 {
		t.Fatalf("expected all 3 lines teed, got %d: %v", len(log.teed), log.teed)
	}
	joined := strings.Join(log.events, "\n")
	if !strings.Contains(joined, "⚒ Edit") {
		t.Errorf("expected tool_use narration, got: %q", joined)
	}
	if !strings.Contains(joined, "session success") {
		t.Errorf("expected result narration, got: %q", joined)
	}
	if echo.Len() != 0 {
		t.Errorf("non-verbose must not echo raw, got: %q", echo.String())
	}
}

// Verbose: every line is echoed raw to the console and still teed; the concise
// narration is suppressed (the raw stream is the whole point of --verbose).
func TestPumpStdoutVerboseEchoesRawAndSkipsNarration(t *testing.T) {
	in := strings.Join([]string{lineToolUse, lineResult}, "\n")
	log := &fakeLog{}
	var echo bytes.Buffer

	pumpStdout(strings.NewReader(in), "implementation-x.jsonl", true, log, &echo, nil)

	if len(log.teed) != 2 {
		t.Fatalf("expected both lines teed, got %d", len(log.teed))
	}
	if !strings.Contains(echo.String(), lineToolUse) || !strings.Contains(echo.String(), lineResult) {
		t.Errorf("verbose should echo raw lines, got: %q", echo.String())
	}
	if len(log.events) != 0 {
		t.Errorf("verbose must not narrate, got: %v", log.events)
	}
}

// stderr is forensic: every line is teed, and a bounded tail of the last
// non-empty lines is returned so a docker launch failure can be explained.
func TestPumpStderrTeesAllAndReturnsBoundedTail(t *testing.T) {
	var lines []string
	for i := 0; i < 15; i++ {
		lines = append(lines, "err line")
	}
	// Blank lines are teed but excluded from the tail.
	in := strings.Join(lines, "\n") + "\n\n" + "docker: final cause"
	log := &fakeLog{}

	tail := pumpStderr(strings.NewReader(in), "implementation-x.jsonl", log, 10)

	if len(log.teed) != 17 {
		t.Errorf("expected all 17 lines teed (incl. blank), got %d", len(log.teed))
	}
	if len(tail) != 10 {
		t.Fatalf("expected tail bounded to 10, got %d", len(tail))
	}
	if tail[len(tail)-1] != "docker: final cause" {
		t.Errorf("tail should end at the last non-empty line, got: %q", tail[len(tail)-1])
	}
}

// A verdict whose findings quote the blocked Disposition form above a clear
// terminal line is read by that terminal line (#308): not blocked, but flagged so
// the review stage can say the verdict quoted a block.
func TestPumpStdoutReadsTheTerminalDispositionOverAQuotedBlock(t *testing.T) {
	quoted := `{"type":"assistant","message":{"content":[{"type":"text","text":"## Review: #304\n\nFindings:\n- ` + "`Disposition: blocked — x`" + ` in bold slipped past the parser; fixed\n\nDisposition: clear — all findings resolved"}]}}`
	got := pumpStdout(strings.NewReader(lineToolUse+"\n"+quoted+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if got.reviewBlocked {
		t.Error("a clear terminal Disposition must not report a block")
	}
	if !got.reviewQuotedBlocked {
		t.Error("the quoted blocked line must be reported")
	}
	plain := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineBlocked+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if plain.reviewQuotedBlocked {
		t.Error("a plain blocked verdict quotes nothing")
	}
}

// pumpStdout carries the verdict's Disposition line through (#44), so the review
// stage can record what this review concluded for a re-run over the same commits.
func TestPumpStdoutReportsTheReviewDisposition(t *testing.T) {
	blocked := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineBlocked+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if want := "Disposition: blocked — needs a human call"; blocked.reviewDisposition != want {
		t.Errorf("reviewDisposition = %q, want %q", blocked.reviewDisposition, want)
	}
	none := pumpStdout(strings.NewReader(lineToolUse+"\n"+lineVerdict+"\n"+lineResult), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if none.reviewDisposition != "" {
		t.Errorf("a verdict with no Disposition line reports none, got %q", none.reviewDisposition)
	}
}

// fileLog is a Logger that keeps each teed line under the file it was teed to.
type fileLog struct {
	mu    sync.Mutex
	files map[string][]string
}

func (f *fileLog) Event(string)                 {}
func (f *fileLog) Structured(loopstream.Record) {}
func (f *fileLog) TeeLine(file, raw string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files == nil {
		f.files = map[string][]string{}
	}
	f.files[file] = append(f.files[file], raw)
}

// #305: the pinned CLI writes this warning to stderr before its first stream-json
// line, and it used to become line 1 of the transcript, so `jq` and every line-wise
// JSON reader failed on it. A session with a StderrFile keeps its stderr there: the
// transcript holds only the stream, and the warning still reaches the stderr tail.
func TestPumpStreamsKeepsStderrOutOfTheTranscript(t *testing.T) {
	const warning = `Ignoring 101 permissions.allow entries from .claude/settings.json: this workspace has not been trusted. Run Claude Code interactively here once and accept the trust dialog, or set projects["/Users/dan/herd/.claude/worktrees/beh-1363"].hasTrustDialogAccepted: true in /home/node/.claude.json.`
	log := &fileLog{}

	_, tail := pumpStreams(
		strings.NewReader(lineSystem+"\n"+lineResult+"\n"),
		strings.NewReader(warning+"\n"),
		Options{TranscriptFile: "implementation-x.jsonl", StderrFile: "implementation-x.stderr.log", Log: log},
		&bytes.Buffer{},
		nil,
	)

	transcript := log.files["implementation-x.jsonl"]
	if len(transcript) != 2 {
		t.Fatalf("transcript = %q, want the two stream lines", transcript)
	}
	for i, line := range transcript {
		if !json.Valid([]byte(line)) {
			t.Errorf("transcript line %d is not JSON: %q", i+1, line)
		}
	}
	if got := log.files["implementation-x.stderr.log"]; !slices.Equal(got, []string{warning}) {
		t.Errorf("stderr log = %q, want the warning", got)
	}
	if !slices.Equal(tail, []string{warning}) {
		t.Errorf("stderr tail = %q, want the warning", tail)
	}
}

// A step log is a command's whole output, so without a StderrFile its stderr is
// teed into the same file as its stdout, where the command printed it.
func TestPumpStreamsTeesStderrIntoTheTranscriptByDefault(t *testing.T) {
	log := &fileLog{}

	pumpStreams(
		strings.NewReader("ok\n"),
		strings.NewReader("make: *** [check] Error 1\n"),
		Options{TranscriptFile: "gate-check-x.log", Log: log},
		&bytes.Buffer{},
		nil,
	)

	got := log.files["gate-check-x.log"]
	slices.Sort(got)
	if !slices.Equal(got, []string{"make: *** [check] Error 1", "ok"}) {
		t.Errorf("step log = %q, want both streams", got)
	}
	if len(log.files) != 1 {
		t.Errorf("teed to %d files, want only the step log", len(log.files))
	}
}

// #501: the rebasefix session's test run was moved to the background, the session
// ended its turn to wait for it, and the headless CLI killed the run as the
// session exited 0. The pump names the run the session ended on; a run that
// completed where the session could read it is not named.
func TestPumpStdoutNamesABackgroundRunKilledAtSessionEnd(t *testing.T) {
	started := `{"type":"system","subtype":"task_started","task_id":"bq3x","description":"go test ./internal/fix/","task_type":"local_bash","is_backgrounded":false}`
	moved := `{"type":"system","subtype":"task_updated","task_id":"bq3x","patch":{"is_backgrounded":true}}`
	endTurn := `{"type":"assistant","message":{"content":[{"type":"text","text":"I'll report when the run finishes."}]}}`
	killed := `{"type":"system","subtype":"task_updated","task_id":"bq3x","patch":{"status":"killed"}}`
	stopped := `{"type":"system","subtype":"task_notification","task_id":"bq3x","status":"stopped","output_file":"/tmp/x.output","summary":"go test ./internal/fix/"}`
	flags := pumpStdout(strings.NewReader(strings.Join([]string{started, moved, endTurn, lineResult, killed, stopped}, "\n")+"\n"), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if want := []string{"go test ./internal/fix/"}; !slices.Equal(flags.lostBackground, want) {
		t.Errorf("lostBackground = %q, want %q", flags.lostBackground, want)
	}

	completed := `{"type":"system","subtype":"task_notification","task_id":"bq3x","status":"completed","output_file":"/tmp/x.output","summary":"go test ./internal/fix/"}`
	clean := pumpStdout(strings.NewReader(strings.Join([]string{started, moved, endTurn, completed, lineToolUse, lineResult}, "\n")+"\n"), "x.jsonl", false, &fakeLog{}, &bytes.Buffer{}, nil)
	if len(clean.lostBackground) != 0 {
		t.Errorf("a run the session read must not be named lost, got %q", clean.lostBackground)
	}
}
