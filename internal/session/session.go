// Package session runs one sandboxed claude session: it launches the docker
// container, tees the stream-json transcript to disk, narrates progress to the
// console, and enforces a session cap on active time (monotonic, so host sleep is
// excluded — BEH-608). It is the shared container-launch +
// transcript-tee plumbing the three cmd/ tools (implementation, review,
// retrospective) build on (DESIGN.md "Build order").
package session

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/danoleary/agent-harness/internal/loopstream"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/stream"
)

// Logger is the narration + transcript sink a session writes through
// (*runlog.Logger satisfies it). Structured mirrors tool-use / session-result
// events into the global loop.jsonl the viewer tails (ADR-0005).
type Logger interface {
	Event(msg string)
	Structured(loopstream.Record)
	TeeLine(file, raw string)
}

// Options parameterises one Run.
type Options struct {
	// ContainerName is the docker --name, so the harness can `docker kill` it on timeout.
	ContainerName string
	// TranscriptFile is the filename (under the ticket's log dir) the stream-json
	// transcript is teed to.
	TranscriptFile string
	// StderrFile is the filename (under the ticket's log dir) the container's
	// stderr is teed to. Empty tees it into TranscriptFile, which suits a step log:
	// the command's whole output. A stream-json session sets it, because a CLI
	// warning on stderr would otherwise land in the .jsonl as a line that is not
	// JSON (#305).
	StderrFile string
	// Timeout is the hard cap on active (monotonic) session time; on expiry the
	// container is killed. It is measured against the monotonic clock, which freezes
	// during host sleep, so time the host spent asleep does NOT count toward it
	// (BEH-608) — a session that merely slept past its cap is not killed for it.
	Timeout time.Duration
	// IdleTimeout is the heartbeat window: if no bytes arrive on the stream for this
	// much active (monotonic) time, the stream is treated as dead (e.g. an API
	// connection silently severed) and the container is killed even though the hard
	// cap may have time left. Host sleep does not count toward the window, so a dead
	// stream is reaped within this window of wake, not mid-sleep. Non-positive
	// disables the heartbeat.
	IdleTimeout time.Duration
	// Verbose echoes the raw agent stream to the console instead of the concise narration.
	Verbose bool
	// Log is the narration + transcript sink.
	Log Logger
}

// watchdogPollInterval is how often the watchdog re-evaluates the cap and idle
// window. The ticker is monotonic and freezes during host sleep; after a host wake
// it resumes, and the next tick (within this interval) re-evaluates the monotonic
// elapsed — reaping a still-dead stream within the idle window of wake. This
// polling is the no-indefinite-hang guarantee (a one-shot timer would not fire
// again after sleep — BEH-386).
const watchdogPollInterval = 15 * time.Second

// stderrTailLines is how many trailing non-empty stderr lines to keep so a launch
// failure can be explained on the console (docker prints the real cause then a
// generic "See '… --help'." trailer, so one line isn't enough).
const stderrTailLines = 10

// Outcome is the result of a finished session: the container's exit code, plus
// whether the stream ended on a terminal usage-policy refusal (BEH-389) or a
// spending-cap abort (BEH-494) — pre-work aborts the caller may choose to retry
// rather than treat as a real failure.
type Outcome struct {
	// ExitCode is the container's exit code (1 on any launch failure).
	ExitCode int
	// UsagePolicyRefusal is true iff the stream carried the terminal usage-policy
	// refusal result event. The diff survives on disk (ADR-0002 real-path mount),
	// so the caller can retry the session rather than discard the run.
	UsagePolicyRefusal bool
	// SpendingCapAbort is true iff the stream carried a spending-cap abort (BEH-494):
	// the terminal is_error cap result, or the `model:"<synthetic>"` "Spending cap
	// reached" turn the API can ship at session start (BEH-568). Either way the
	// session was killed by a billing/usage cap before doing any work — a distinct
	// retry-after-reset class, not a real failure.
	SpendingCapAbort bool
	// SpendingCapResetTime is the exact reset instant the cap-abort message named
	// ("resets 8:40am"), resolved at detection (BEH-708). Zero when there was no cap
	// abort or its message carried no parseable reset time. The caller threads it to
	// the loop's backoff so the daemon resumes when the cap actually clears rather than
	// after a fixed guess.
	SpendingCapResetTime time.Time
	// ReviewVerdictEmitted is true iff the stream carried the /review-worktree
	// verdict — the "## Review:" report header (BEH-525). The caller uses it to tell
	// a completed qualitative review from one cut short before the report (e.g. an
	// OOM mid-gate), so a green host-side gate re-run isn't mistaken for a full
	// review. Only meaningful for review sessions.
	ReviewVerdictEmitted bool
	// ReviewBlocked is true iff the /review-worktree verdict declared a blocked
	// disposition (BEH-580) — an unresolved Blocker/Important finding the autonomous
	// reviewer could not resolve. The caller fails the push closed on it so the
	// finding isn't shipped to a PR unaddressed. Only meaningful for review sessions.
	ReviewBlocked bool
	// ReviewQuotedBlocked is true iff a verdict carried a blocked Disposition line
	// above a terminal one that is not blocked (#308): its findings quoted the
	// blocked form, or it contradicts itself. ReviewBlocked reads the terminal line
	// only, so the caller logs this to tell an operator why a block was not taken.
	ReviewQuotedBlocked bool
	// ReviewDisposition is the verdict's last "Disposition: …" line, reason and all
	// (#44); empty when the verdict carried none. The review stage records it so a
	// re-run's review over the same commits is told what this one concluded. Only
	// meaningful for review sessions.
	ReviewDisposition string
	// CapKilled is true iff the watchdog killed the container for crossing the hard
	// session cap (BEH-668). A cap-kill is delivered via `docker kill` (SIGKILL), so
	// it exits 137 — identical to a genuine OOM-kill (ExitOOMKill) — but its meaning
	// is the opposite: the session ran the FULL cap doing real work, so it is never a
	// bare pre-work transient. Retryable() reads this flag to avoid re-running the
	// from-scratch prompt over a worktree that already holds ~a full session of work.
	CapKilled bool
	// TurnZeroNoOp is true iff the stream ended on the pinned CLI's turn-0 no-op
	// (BEH-709): a subtype="success", is_error=false terminal result that produced no
	// output in <=3 turns because the prompt's `!`+backtick directive errored
	// host-of-sandbox and the session degenerated to zero real work while still
	// exiting 0. The caller (retrospective) feeds it to the completion check so the
	// masked "session success" is named as the crash it is, not a genuine skip.
	TurnZeroNoOp bool
	// NoRealTurns is true iff the stream carried a terminal result event that billed
	// $0 — the model was never invoked, so the session did zero real work (BEH-691).
	// The signature of a prompt-expansion no-op (a mis-expanded `!`-backtick slash
	// command degenerating the whole session — see prompt.defang): deterministic, so
	// re-launching the identical prompt fails identically. Retryable() reads it to
	// keep such a crash off the environmental-crash retry path (BEH-543) that only
	// helps genuine transients.
	NoRealTurns bool
	// APITransportError is true iff the stream ended on the API being unreachable
	// or failing server-side after the CLI spent its own retries (#486): the DNS
	// lookup, the connection or a 5xx, not anything the session did. It is
	// infrastructure, so a caller waits for the API host to resolve and re-launches
	// rather than reading the session's missing work as its failure.
	APITransportError bool
	// LostBackground names each background run the session ended on (#501): a
	// headless session ends at its last end_turn, and the CLI kills a background
	// run still going then, so the session exits 0 with the run's result lost
	// (stream.BackgroundTasks). Whatever the session meant that run to check went
	// unchecked in the sandbox, and a caller reads its work as unverified. Empty
	// when every run it started ended where it could read it.
	LostBackground []string
	// DockerReason is docker's own error line on a launch failure (exit 125 —
	// sandbox.ExitCannotStart), extracted from the stderr tail. It lets the caller
	// tell a transient launch failure (overlay2/read-only-fs, BEH-542) from a
	// genuine one (daemon down, image missing) so only the former is retried. Empty
	// when the container started.
	DockerReason string
	// ImageFailed is true iff the image a worktree command runs in could not be
	// prepared, so nothing launched: a branch that changes the sandbox Dockerfile
	// whose own image would not build (#61, #507). Its exit is
	// sandbox.ExitCannotStart, and the caller stops rather than run a session in
	// one image and gate it in another.
	ImageFailed bool
	// StderrTail is the container's last few non-empty stderr lines, newline-joined
	// (stderrTailLines). For a worktree command it is the command's own stderr, which
	// is where a shell or make reports that it could not find or execute the tool
	// (#46) — the signature verify reads to tell an environment failure from a red
	// gate, and the tail the stage logs so nobody has to open the step log to see it.
	StderrTail string
}

// Retryable reports whether this outcome is an environmental, transient failure
// worth a bare retry — the 137 OOM-kill (sandbox.ExitOOMKill, BEH-524) or a
// transient exit-125 launch failure (overlay2/read-only-fs of BEH-542, or the
// container dying mid-run with `unexpected EOF` of BEH-550). Both are the
// host momentarily wedging, not a code/config fault; the same `docker run`
// succeeds once it recovers. A genuine 125 (daemon down, image missing, bad flag)
// and any real non-zero code the process itself returned stay terminal.
func (o Outcome) Retryable() bool {
	// A deterministic zero-work crash (a prompt-expansion no-op that billed $0 —
	// BEH-691) is never a transient: re-launching the identical prompt fails
	// identically, so it must not consume the environmental-crash retry. Checked
	// first so it wins even over an OOM exit code (defensive — a clean $0 result and
	// a 137 SIGKILL cannot co-occur, but the flag is the ground truth of "did no work").
	if o.NoRealTurns {
		return false
	}
	// A watchdog cap-kill exits 137 (docker kill → SIGKILL) — indistinguishable from
	// a genuine OOM by exit code alone — but it ran the full session doing real work,
	// not a host wedging at launch. Retrying it re-runs the from-scratch prompt and
	// clobbers the in-flight worktree (BEH-668); it must stay terminal so the
	// checkpoint-commit rescue captures the diff instead.
	if o.CapKilled {
		return false
	}
	if o.ExitCode == sandbox.ExitOOMKill {
		return true
	}
	return o.ExitCode == sandbox.ExitCannotStart && sandbox.IsRetryableStartFailure(o.DockerReason)
}

// interruptSignals are the stop signals whose 128+N exit means the session was
// interrupted from outside — an operator's Ctrl-C, a `docker stop`, a host
// shutting down — rather than failing (#99). SIGKILL is deliberately absent: its
// 137 is the OOM-kill and the watchdog's own `docker kill`, each with its own
// class (Retryable, CapKilled).
var interruptSignals = []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM}

// Interrupted reports whether the session was killed by a stop signal (exit
// 128+N, chiefly 130 for SIGINT and 143 for SIGTERM) and which one (#99). Such a
// session did not finish, so nothing about its worktree is a verdict on the
// work: the caller skips verification and leaves the ticket for a later run.
// It is never Retryable — whatever sent the signal is usually taking the whole
// process down with it.
func (o Outcome) Interrupted() (syscall.Signal, bool) {
	for _, sig := range interruptSignals {
		if o.ExitCode == 128+int(sig) {
			return sig, true
		}
	}
	return 0, false
}

// waitExitCode is the exit status cmd.Wait's err means. A process a signal killed has
// no exit code of its own (ExitCode is -1), so it is reported the way a shell
// would, 128+N: a docker client SIGTERMed alongside its container then reads the
// same as the container dying of the signal (#99). Any other error is a launch
// failure, 1.
func waitExitCode(err error) int {
	if err == nil {
		return 0
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		return 1
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return exitErr.ExitCode()
}

// streamFlags are the notable stream signals pumpStdout detects while scanning the
// stdout transcript, surfaced onto Outcome: the retryable pre-work aborts plus
// whether the review session reached its verdict.
type streamFlags struct {
	usagePolicyRefusal bool
	spendingCapAbort   bool
	// spendingCapResetTime is the exact reset instant parsed from the cap-abort
	// message ("resets 8:40am"), resolved against detection-time now (BEH-708). Zero
	// when there was no abort or its message carried no parseable reset time.
	spendingCapResetTime time.Time
	reviewVerdictEmitted bool
	reviewBlocked        bool
	reviewQuotedBlocked  bool
	reviewDisposition    string
	turnZeroNoOp         bool
	noRealTurns          bool
	apiTransportError    bool
	lostBackground       []string
}

// realNow returns the current wall-clock time with the monotonic reading stripped
// (time.Now().Round(0)). The watchdog enforces its limits on the monotonic clock
// (so host sleep is excluded — see watchReason), and uses realNow only to measure
// total wall-elapsed for the sleep diagnostic: wall minus monotonic elapsed is the
// time the host spent asleep.
func realNow() time.Time { return time.Now().Round(0) }

// heartbeat is a concurrency-safe holder for the monotonic-bearing instant of the
// last observed stream activity (so the watchdog's idle window, measured via
// time.Since, excludes host sleep), written by the stdout reader and read by the
// watchdog.
type heartbeat struct {
	mu   sync.Mutex
	last time.Time
}

func (h *heartbeat) beat(t time.Time) {
	h.mu.Lock()
	h.last = t
	h.mu.Unlock()
}

func (h *heartbeat) at() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// heartbeatReader wraps the docker stdout reader so every read that yields bytes
// records a heartbeat. A read returning no bytes (EOF / empty) does not — a dead
// stream only ever blocks or returns 0/EOF, so it produces no heartbeats and the
// idle watchdog can reap it.
type heartbeatReader struct {
	r    io.Reader
	beat func()
}

func (h heartbeatReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if n > 0 {
		h.beat()
	}
	return n, err
}

// watchReason reports the limit the session has crossed, with a human reason for
// the kill log, or "" if neither limit is breached yet. Both limits are measured
// against MONOTONIC elapsed durations the caller passes in, which freeze while the
// host sleeps — so time the host spent asleep is excluded from both (BEH-608):
//
//   - activeElapsed is monotonic time since start; bounded by hardCap. hardCap <= 0 disables it.
//   - idleElapsed   is monotonic time since the last stream activity (the
//     heartbeat: a dead stream stops producing output); bounded by idle. idle <= 0 disables it.
//
// Excluding sleep means a session that was streaming right up until the host slept
// is NOT killed for the sleep: on wake the watchdog's poll ticker resumes and the
// monotonic clock picks up where it froze. The no-indefinite-hang guarantee
// BEH-386 secured still holds — it comes from the *polling* ticker re-evaluating
// after wake (the original bug was a one-shot time.AfterFunc that never fired
// again), not from charging slept time. A genuinely dead stream is still reaped,
// within `idle` of wake rather than mid-sleep. This reverses the earlier
// wall-clock cap (BEH-386/538): charging sleep reaped active, near-complete
// sessions whose host merely slept, burning the whole cap re-deriving the same
// work across re-launches.
//
// When both are breached, the limit whose deadline came *first* (on the active-
// time axis) is reported, not the cap unconditionally — naming the cap for a
// session that went idle long before it hides that the stream was the true cause
// (the BEH-538 truthfulness property). lastActivityAt is the active-axis instant
// of the last beat (start = 0): activeElapsed - idleElapsed.
func watchReason(activeElapsed, idleElapsed, hardCap, idle time.Duration) string {
	return watchLimit(activeElapsed, idleElapsed, hardCap, idle).reason
}

// watchVerdict is watchLimit's decision: the human reason for the kill log (empty
// when neither limit is breached) plus whether the CAP — not the idle window — is
// the limit that fired. The watchdog surfaces capHit as Outcome.CapKilled so a
// cap-kill's 137 is not mistaken for a bare-retryable OOM and re-run from scratch
// (BEH-668). An idle-window kill leaves capHit false (it stays retryable — a dead
// stream is the host/API wedging, the ExitOOMKill class).
type watchVerdict struct {
	reason string
	capHit bool
}

// watchLimit is watchReason's classifying core: it reports the limit crossed AND
// which one it was. The tie-break is unchanged — when both are crossed, the limit
// whose deadline elapsed first (on the active-time axis) is reported, and capHit
// tracks that same choice so the flag never disagrees with the reason string.
func watchLimit(activeElapsed, idleElapsed, hardCap, idle time.Duration) watchVerdict {
	capCrossed := hardCap > 0 && activeElapsed >= hardCap
	idleCrossed := idle > 0 && idleElapsed >= idle

	capReason := fmt.Sprintf("session cap %s hit", hardCap)
	idleReason := fmt.Sprintf("no stream activity for %s (stream appears dead)", idle)

	lastActivityAt := activeElapsed - idleElapsed

	switch {
	case capCrossed && idleCrossed:
		// Both past — name the one whose deadline elapsed earlier (the true cause).
		if lastActivityAt+idle < hardCap {
			return watchVerdict{reason: idleReason}
		}
		return watchVerdict{reason: capReason, capHit: true}
	case capCrossed:
		return watchVerdict{reason: capReason, capHit: true}
	case idleCrossed:
		return watchVerdict{reason: idleReason}
	default:
		return watchVerdict{}
	}
}

// retryWindows is a concurrency-safe tally of the active (monotonic) time the CLI
// spent in api_retry backoff (#489): waiting out a failed API request, during a
// network outage say, rather than running the session. The stdout pump opens a
// window on each api_retry event and closes it on the next turn
// (stream.APIRetryEdge); the watchdog reads the tally and leaves it out of the
// time it charges the cap. now is the clock, time.Now in Run, so the windows are
// monotonic and exclude host sleep the way the cap does. A nil *retryWindows
// tallies nothing.
type retryWindows struct {
	mu       sync.Mutex
	now      func() time.Time
	openedAt time.Time // zero while no window is open
	spent    time.Duration
}

func newRetryWindows(now func() time.Time) *retryWindows {
	return &retryWindows{now: now}
}

// observe moves the window by one stream line's edge, at the time it was read.
func (w *retryWindows) observe(edge stream.RetryEdge) {
	if w == nil || edge == stream.RetryNone {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	switch {
	case edge == stream.RetryOpen && w.openedAt.IsZero():
		w.openedAt = now
	case edge == stream.RetryClose && !w.openedAt.IsZero():
		w.spent += now.Sub(w.openedAt)
		w.openedAt = time.Time{}
	}
}

// elapsed is the total active time spent in retry windows so far, an open window
// counted up to now.
func (w *retryWindows) elapsed() time.Duration {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.spent
	if !w.openedAt.IsZero() {
		d += w.now().Sub(w.openedAt)
	}
	return d
}

// chargedElapsed is the active time the cap is charged: activeElapsed less the
// time spent in api_retry backoff (#489). The discount is bounded by hardCap, so a
// CLI that retries forever, its api_retry events keeping the heartbeat alive, is
// still reaped as a cap hit, at twice the cap of active time at most. It returns
// the charged time and the discount taken.
func chargedElapsed(activeElapsed, retryElapsed, hardCap time.Duration) (time.Duration, time.Duration) {
	discount := min(retryElapsed, activeElapsed)
	if hardCap > 0 {
		discount = min(discount, hardCap)
	}
	return activeElapsed - discount, discount
}

// watchTick is one watchdog poll's decision: watchLimit over the active time less
// the api_retry discount, plus the discount, for the kill log. The idle window is
// not discounted, so a stream that dies inside a retry window is still reaped
// within idle of its last line.
func watchTick(activeElapsed, idleElapsed time.Duration, retry *retryWindows, hardCap, idle time.Duration) (watchVerdict, time.Duration) {
	charged, discount := chargedElapsed(activeElapsed, retry.elapsed(), hardCap)
	return watchLimit(charged, idleElapsed, hardCap, idle), discount
}

// retryNote names the api_retry backoff left out of the cap, as context for the
// kill log and the session summary. It is "" below sleepNoteThreshold.
func retryNote(discount time.Duration) string {
	if discount < sleepNoteThreshold {
		return ""
	}
	return fmt.Sprintf(" (~%s of API retry backoff not counted toward the cap)", discount.Round(time.Minute))
}

// sleepNoteThreshold is the smallest wall-vs-monotonic gap worth reporting. Without
// a host sleep the two elapsed measurements track within scheduling jitter (well
// under a second), so a gap this large can only be the host having slept.
const sleepNoteThreshold = 1 * time.Minute

// sleepNote names any host sleep that occurred during a session that was then
// killed, as context for the kill log. The cap and idle window are measured on the
// monotonic clock, so slept time is excluded and never the cause of a kill
// (BEH-608) — but the gap between wall-elapsed and monotonic (active) elapsed at
// kill time is exactly the time slept, so surfacing it confirms the sleep was
// discounted: a 30 min active cap reached after 66 min of wall time reads as
// "host also slept ~36m — not counted", not a broken timer. Returns "" when the
// gap is negligible (the host was awake the whole time).
func sleepNote(wallElapsed, monoElapsed time.Duration) string {
	slept := wallElapsed - monoElapsed
	if slept < sleepNoteThreshold {
		return ""
	}
	return fmt.Sprintf(" (host also slept ~%s — not counted toward the cap)", slept.Round(time.Minute))
}

// sessionSummary formats the truthful end-of-session accounting line the operator
// reads next to claude's own wall-clock `session success (Ns)`. It reports the
// ACTIVE (monotonic) elapsed the cap actually bounds — the SAME clock the watchdog
// measures, and so the only number comparable to the launch label's `cap N min`
// (BEH-688). claude's `duration_ms` is total wall-clock (model/API latency plus any
// host sleep), which routinely reads a multiple of the cap without the cap ever
// being blown — the reported-vs-cap mismatch that read as an unenforced cap. A
// sleepNote is appended when the host slept, so an inflated claude duration is
// visibly explained as excluded sleep, not an overrun. A disabled cap (<=0) has
// nothing to compare against, so the cap clause is omitted. retryDiscount is the
// api_retry backoff the cap was not charged (#489): the line reports the active
// time less it, and names it.
func sessionSummary(activeElapsed, retryDiscount, wallElapsed, hardCap time.Duration) string {
	note := sleepNote(wallElapsed, activeElapsed) + retryNote(retryDiscount)
	active := (activeElapsed - retryDiscount).Round(time.Second)
	if hardCap > 0 {
		return fmt.Sprintf("session active %s of %s cap%s", active, hardCap, note)
	}
	return fmt.Sprintf("session active %s%s", active, note)
}

// Run launches the sandboxed session described by dockerArgs (everything after
// `docker`), teeing the transcript and narrating progress. It returns the
// container's exit code (1 on any launch failure) plus whether a usage-policy
// refusal was seen. On a docker-cannot-start exit (125) it surfaces docker's own
// reason on the console — otherwise the operator sees a bare exit code (BEH-316).
func Run(dockerArgs []string, opts Options) Outcome {
	cmd := exec.Command("docker", dockerArgs...) // allow-unbounded-exec: main docker run, bounded by the timer-based kill below
	// Launch docker in its own process group so a Ctrl-C delivered to the harness's
	// foreground process group (e.g. the long-running cmd/loop daemon) is NOT
	// forwarded to this child and on to the container. The loop's signal handler
	// instead flips a stop flag and lets the in-flight session finish; the running
	// container is only killed on the explicit double-Ctrl-C hard abort. Without
	// Setpgid the terminal would SIGINT the whole group, severing the session
	// mid-ticket and defeating the graceful between-ticket stop.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		opts.Log.Event("session ✗ failed to pipe docker stdout: " + err.Error())
		return Outcome{ExitCode: 1}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		opts.Log.Event("session ✗ failed to pipe docker stderr: " + err.Error())
		return Outcome{ExitCode: 1}
	}

	if err := cmd.Start(); err != nil {
		opts.Log.Event("session ✗ failed to launch docker: " + err.Error())
		return Outcome{ExitCode: 1}
	}

	// Monotonic watchdog: enforce the hard cap and the idle heartbeat against the
	// monotonic clock (which freezes during host sleep, so slept time is excluded —
	// BEH-608) and kill the container out from under a session that overruns its
	// active time or whose stream has gone dead while awake. The heartbeat is tapped
	// off the stdout reader — every read that yields bytes is a sign of life — and
	// carries a monotonic reading so the idle window also excludes sleep. The wall
	// clock (start) is kept only to quantify any concurrent sleep for the kill log.
	start := realNow()      // wall clock; sleep diagnostic only
	monoStart := time.Now() // keeps its monotonic reading; freezes during host sleep
	hb := &heartbeat{}
	hb.beat(time.Now()) // monotonic-bearing, so time.Since(hb.at()) excludes sleep
	tappedStdout := heartbeatReader{r: stdout, beat: func() { hb.beat(time.Now()) }}
	// retry tallies the api_retry backoff the cap is not charged (#489), on the
	// same monotonic clock.
	retry := newRetryWindows(time.Now)

	// capKilled records a watchdog cap-kill so the Outcome can flag it. It exits 137
	// like an OOM, so without this flag the retry loop would re-run the from-scratch
	// prompt and clobber a full session's worktree (BEH-668). Atomic: the watchdog
	// goroutine stores it, Run loads it after the streams close.
	var capKilled atomic.Bool
	watchdogDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(watchdogPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watchdogDone:
				return
			case <-ticker.C:
				activeElapsed := time.Since(monoStart) // monotonic: excludes host sleep
				idleElapsed := time.Since(hb.at())     // monotonic: excludes host sleep
				if v, discount := watchTick(activeElapsed, idleElapsed, retry, opts.Timeout, opts.IdleTimeout); v.reason != "" {
					// Flag a cap-kill before the SIGKILL, so the 137 it produces is read as
					// terminal, not a bare-retryable OOM (BEH-668). An idle-window kill is
					// left unflagged — a dead stream stays the retryable host/API-wedge class.
					if v.capHit {
						capKilled.Store(true)
					}
					note := sleepNote(realNow().Sub(start), activeElapsed) + retryNote(discount)
					opts.Log.Event("session ✗ " + v.reason + note + " — killing " + opts.ContainerName)
					_ = exec.Command("docker", "kill", opts.ContainerName).Run() // allow-unbounded-exec: docker kill from the watchdog itself
					return
				}
			}
		}
	}()
	defer close(watchdogDone)

	flags, tail := pumpStreams(tappedStdout, stderr, opts, os.Stdout, retry)

	exitCode := waitExitCode(cmd.Wait())

	// Exit 125 means docker couldn't start the container at all (daemon down,
	// image missing, bad flag). The reason is teed only to a log file, so
	// echo the real cause to the console (BEH-316).
	dockerReason := ""
	if exitCode == sandbox.ExitCannotStart {
		dockerReason = sandbox.DockerErrorReason(strings.Join(tail, "\n"))
		hint := dockerReason
		if hint == "" {
			hint = "see " + opts.stderrFile() + " for docker's error"
		}
		opts.Log.Event("session ✗ docker could not start the container (exit 125): " + hint)
	}

	// Emit the truthful active-time accounting (BEH-688): the monotonic elapsed the
	// cap actually bounds — comparable to the launch label's `cap N min active` —
	// with any host sleep named so an inflated claude `duration_ms` reads as excluded
	// sleep, not a blown cap. Skipped on a docker-cannot-start (125): nothing ran.
	if exitCode != sandbox.ExitCannotStart {
		activeElapsed := time.Since(monoStart)
		_, discount := chargedElapsed(activeElapsed, retry.elapsed(), opts.Timeout)
		opts.Log.Event(sessionSummary(activeElapsed, discount, realNow().Sub(start), opts.Timeout))
	}

	return Outcome{ExitCode: exitCode, CapKilled: capKilled.Load(), UsagePolicyRefusal: flags.usagePolicyRefusal, SpendingCapAbort: flags.spendingCapAbort, SpendingCapResetTime: flags.spendingCapResetTime, ReviewVerdictEmitted: flags.reviewVerdictEmitted, ReviewBlocked: flags.reviewBlocked, ReviewQuotedBlocked: flags.reviewQuotedBlocked, ReviewDisposition: flags.reviewDisposition, TurnZeroNoOp: flags.turnZeroNoOp, NoRealTurns: flags.noRealTurns, APITransportError: flags.apiTransportError, LostBackground: flags.lostBackground, DockerReason: dockerReason, StderrTail: strings.Join(tail, "\n")}
}

// stderrFile is the file the container's stderr is teed to.
func (o Options) stderrFile() string {
	if o.StderrFile != "" {
		return o.StderrFile
	}
	return o.TranscriptFile
}

// pumpStreams drains the container's stdout and stderr side by side until both
// close: stdout to the transcript, stderr to its stderrFile. retry tallies the
// stdout's api_retry windows; nil tallies none.
func pumpStreams(stdout, stderr io.Reader, opts Options, echo io.Writer, retry *retryWindows) (streamFlags, []string) {
	var (
		wg    sync.WaitGroup
		tail  []string
		flags streamFlags
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		flags = pumpStdout(stdout, opts.TranscriptFile, opts.Verbose, opts.Log, echo, retry)
	}()
	go func() {
		defer wg.Done()
		tail = pumpStderr(stderr, opts.stderrFile(), opts.Log, stderrTailLines)
	}()
	wg.Wait()
	return flags, tail
}

// pumpStdout scans claude's stream-json stdout: it tees every line raw to the
// transcript, then either echoes the raw line (verbose) or surfaces the concise
// narration for narratable lines. A malformed line is teed but skipped for
// narration so one bad chunk can't kill the run. It returns the retryable
// pre-work aborts the stream carried — the terminal usage-policy refusal
// (BEH-389) and the spending-cap abort (BEH-494) — checked on every line
// regardless of --verbose so a retryable abort is never missed. Each line also
// moves retry's api_retry window (#489), at the time it is read.
func pumpStdout(r io.Reader, transcriptFile string, verbose bool, log Logger, echo io.Writer, retry *retryWindows) streamFlags {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var (
		flags streamFlags
		tasks stream.BackgroundTasks
	)
	for sc.Scan() {
		line := sc.Text()
		log.TeeLine(transcriptFile, line)
		retry.observe(stream.APIRetryEdge(line))
		tasks.Observe(line)
		if stream.IsUsagePolicyRefusal(line) {
			flags.usagePolicyRefusal = true
		}
		if stream.IsSpendingCapAbort(line) {
			flags.spendingCapAbort = true
			// Resolve the exact reset time the message named against detection-time now,
			// so the loop can back off until the cap clears rather than a fixed guess
			// (BEH-708). The first cap line wins — every cap line in the same window names
			// the same reset — and a message with no parseable time leaves it zero.
			if flags.spendingCapResetTime.IsZero() {
				if reset, ok := stream.SpendingCapResetTime(line, realNow()); ok {
					flags.spendingCapResetTime = reset
				}
			}
		}
		if stream.IsReviewVerdict(line) {
			flags.reviewVerdictEmitted = true
		}
		if stream.IsReviewBlocked(line) {
			flags.reviewBlocked = true
		}
		if stream.ReviewQuotesBlocked(line) {
			flags.reviewQuotedBlocked = true
		}
		if d, ok := stream.ReviewDisposition(line); ok {
			flags.reviewDisposition = d
		}
		if stream.IsTurnZeroNoOp(line) {
			flags.turnZeroNoOp = true
		}
		if stream.IsNoRealTurns(line) {
			flags.noRealTurns = true
		}
		if stream.IsAPITransportError(line) {
			flags.apiTransportError = true
		}
		if verbose {
			fmt.Fprintln(echo, line)
			continue
		}
		if msg, kind, ok := stream.NarrateRecord(line); ok {
			// Mirror to the global stream with the structured kind (tool-use vs
			// session-result) so the viewer counts activity / sees the session end
			// without re-parsing the prose (ADR-0005). The ticket/stage are left to the
			// viewer's carried-forward state — the session doesn't know them, and the
			// preceding stage-start record already set them.
			log.Structured(loopstream.Record{Kind: kind, Message: msg})
		}
	}
	flags.lostBackground = tasks.LostAtEnd()
	return flags
}

// pumpStderr tees every stderr line (forensic only) and returns a bounded tail of
// the last non-empty lines, so a launch failure can be explained on the console.
func pumpStderr(r io.Reader, transcriptFile string, log Logger, tailLines int) []string {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var tail []string
	for sc.Scan() {
		line := sc.Text()
		log.TeeLine(transcriptFile, line)
		if t := strings.TrimSpace(line); t != "" {
			tail = append(tail, t)
			if len(tail) > tailLines {
				tail = tail[len(tail)-tailLines:]
			}
		}
	}
	return tail
}
