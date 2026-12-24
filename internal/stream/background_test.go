package stream

import (
	"slices"
	"testing"
)

const (
	bgStarted      = `{"type":"system","subtype":"task_started","task_id":"bq3x","tool_use_id":"toolu_07","description":"go test ./internal/fix/ ./internal/prloop/ ./internal/stages/","task_type":"local_bash","is_backgrounded":false,"uuid":"u1","session_id":"s1"}`
	bgBackgrounded = `{"type":"system","subtype":"task_updated","task_id":"bq3x","patch":{"is_backgrounded":true},"uuid":"u2","session_id":"s1"}`
	bgEndTurn      = `{"type":"assistant","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"The test run moved to the background; I'll report when it finishes."}]},"session_id":"s1"}`
	bgResult       = `{"type":"result","subtype":"success","is_error":false,"duration_ms":912000,"num_turns":38,"result":"The test run moved to the background; I'll report when it finishes.","total_cost_usd":2.41,"session_id":"s1"}`
	bgKilled       = `{"type":"system","subtype":"task_updated","task_id":"bq3x","patch":{"status":"killed","end_time":1798012345678},"uuid":"u3","session_id":"s1"}`
	bgStopped      = `{"type":"system","subtype":"task_notification","task_id":"bq3x","tool_use_id":"toolu_07","status":"stopped","output_file":"/tmp/claude/tasks/bq3x.output","summary":"go test ./internal/fix/ ./internal/prloop/ ./internal/stages/","uuid":"u4","session_id":"s1"}`
	bgCompleted    = `{"type":"system","subtype":"task_notification","task_id":"bq3x","tool_use_id":"toolu_07","status":"completed","output_file":"/tmp/claude/tasks/bq3x.output","summary":"go test ./internal/fix/ ./internal/prloop/ ./internal/stages/","uuid":"u4","session_id":"s1"}`
	bgFailed       = `{"type":"system","subtype":"task_notification","task_id":"bq3x","tool_use_id":"toolu_07","status":"failed","output_file":"/tmp/claude/tasks/bq3x.output","summary":"go test ./internal/fix/ ./internal/prloop/ ./internal/stages/","uuid":"u4","session_id":"s1"}`
	bgCarryOn      = `{"type":"assistant","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"The tests passed."}]},"session_id":"s1"}`
)

func lost(lines ...string) []string {
	var b BackgroundTasks
	for _, l := range lines {
		b.Observe(l)
	}
	return b.LostAtEnd()
}

// #501, replayed: the rebasefix session's scoped test run passed the CLI's 600 s
// foreground limit and was moved to the background. The session ended its turn
// saying it would report when the run finished, and the headless CLI killed the
// run on its way out (task_updated killed, then task_notification stopped). The
// session exited 0, but the run it meant to test the resolution with is lost.
func TestABackgroundRunKilledAtSessionEndIsLost(t *testing.T) {
	got := lost(bgStarted, bgBackgrounded, bgEndTurn, bgResult, bgKilled, bgStopped)
	if want := []string{"go test ./internal/fix/ ./internal/prloop/ ./internal/stages/"}; !slices.Equal(got, want) {
		t.Errorf("LostAtEnd = %q, want %q", got, want)
	}
}

func TestABackgroundRunTheSessionSawEndIsNotLost(t *testing.T) {
	for name, lines := range map[string][]string{
		// The run finished, its notification woke the session, and it carried on.
		"completed": {bgStarted, bgBackgrounded, bgEndTurn, bgCompleted, bgCarryOn, bgResult},
		// A red run is the session's to read, not lost.
		"failed": {bgStarted, bgBackgrounded, bgEndTurn, bgFailed, bgCarryOn, bgResult},
		// The session stopped its own run (TaskStop) and took another turn after.
		"stopped by the session": {bgStarted, bgBackgrounded, bgKilled, bgStopped, bgCarryOn, bgResult},
		// A foreground run that finished in time never left the foreground.
		"foreground": {bgStarted, `{"type":"system","subtype":"task_updated","task_id":"bq3x","patch":{"status":"completed"}}`, bgCarryOn, bgResult},
		// An ambient housekeeping task is the CLI's, not the session's work.
		"ambient": {`{"type":"system","subtype":"task_started","task_id":"a1","description":"index","task_type":"local_bash","is_backgrounded":true,"ambient":true}`, bgEndTurn, bgResult, `{"type":"system","subtype":"task_notification","task_id":"a1","status":"stopped","output_file":"x","summary":"index"}`},
		// A task of another kind (an MCP or remote task) is not a run the session tests with.
		"other kind": {`{"type":"system","subtype":"task_started","task_id":"m1","description":"watch","task_type":"monitor_mcp","is_backgrounded":true}`, bgEndTurn, bgResult, `{"type":"system","subtype":"task_notification","task_id":"m1","status":"stopped","output_file":"x","summary":"watch"}`},
		// An update for a task the stream never started is nothing to follow.
		"unknown task": {bgEndTurn, bgResult, bgKilled, bgStopped},
		"malformed":    {bgStarted, bgBackgrounded, `{"type":"system",`, bgCompleted, bgResult},
	} {
		if got := lost(lines...); len(got) != 0 {
			t.Errorf("%s: LostAtEnd = %q, want none", name, got)
		}
	}
}

// A background run still going when the stream closes, with no terminal event,
// is lost with the session: the CLI kills it at teardown.
func TestABackgroundRunStillGoingAtStreamCloseIsLost(t *testing.T) {
	started := `{"type":"system","subtype":"task_started","task_id":"b2","description":"npm test","task_type":"local_bash","is_backgrounded":true}`
	if got := lost(started, bgCarryOn, bgResult); !slices.Equal(got, []string{"npm test"}) {
		t.Errorf("LostAtEnd = %q, want the still-running run", got)
	}
	// A subagent the session left running is lost the same way.
	agent := `{"type":"system","subtype":"task_started","task_id":"g1","description":"review the diff","task_type":"local_agent","is_backgrounded":true}`
	if got := lost(agent, bgEndTurn, bgResult); !slices.Equal(got, []string{"review the diff"}) {
		t.Errorf("LostAtEnd = %q, want the subagent", got)
	}
}
