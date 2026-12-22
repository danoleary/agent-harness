// Package stream turns claude's stream-json output lines into concise console
// narration.
package stream

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/danoleary/agent-harness/internal/loopstream"
)

type event struct {
	Type       string   `json:"type"`
	Subtype    string   `json:"subtype"`
	IsError    bool     `json:"is_error"`
	Result     string   `json:"result"`
	NumTurns   int      `json:"num_turns"`
	DurationMS *float64 `json:"duration_ms"`
	// TotalCostUSD is the billed cost of the session. A pointer so an absent field
	// (nil) is distinguishable from an explicit 0 — only the latter is the
	// no-real-turns signal (BEH-691).
	TotalCostUSD *float64 `json:"total_cost_usd"`
	// Error is the top-level error class the CLI stamps on a synthetic assistant
	// turn it injected in place of a model response ("rate_limit" for a usage-window
	// abort, #407).
	Error string `json:"error"`
	// IsAPIErrorMessage marks an assistant turn the CLI built from a failed API
	// request rather than a model response, and APIError its typed kind when the
	// CLI has one ("no_response", "tls_untrusted_ca", …). TerminalReason is why the
	// CLI's query loop ended, on the result event: "api_error" after such a turn
	// (#486).
	IsAPIErrorMessage bool   `json:"is_api_error_message"`
	APIError          string `json:"api_error"`
	TerminalReason    string `json:"terminal_reason"`
	// RateLimitInfo is a rate_limit_event's payload: Status is "allowed",
	// "allowed_warning" or "rejected", and ResetsAt the Unix epoch the window clears.
	// IsUsingOverage is the CLI's "rejected, but overage is allowed" — the window is
	// spent and the session carries on billing overage.
	RateLimitInfo struct {
		Status         string `json:"status"`
		ResetsAt       int64  `json:"resetsAt"`
		IsUsingOverage bool   `json:"isUsingOverage"`
	} `json:"rate_limit_info"`
	Message struct {
		// Model is the model that produced the turn. A spending-cap abort ships a
		// "<synthetic>" turn the API injects rather than a real model response.
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

// usagePolicyRefusalMarker is the stable core of Claude Code's usage-policy
// refusal message. Matched as a substring so the surrounding remediation text
// (which varies — it suggests a model to switch to) doesn't have to be exact.
const usagePolicyRefusalMarker = "unable to respond to this request, which appears to violate our Usage Policy"

// IsUsagePolicyRefusal reports whether a stream-json line is the terminal
// usage-policy refusal *result* event (BEH-389): an `is_error` result whose
// `result` text is the classifier's "unable to respond … violate our Usage
// Policy" message. This is a known intermittent false-positive that
// disproportionately strikes long agentic sessions; the harness treats it as
// retryable rather than a real failure. Only the terminal result event counts —
// the same text appearing in an earlier assistant turn is not a refusal — and a
// malformed line is never a refusal (it just returns false).
func IsUsagePolicyRefusal(line string) bool {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return false
	}
	return e.Type == "result" && e.IsError && strings.Contains(e.Result, usagePolicyRefusalMarker)
}

// spendingCapAbortMarkers are the stable cores of the CLI's usage-cap abort
// wording, older and newer: "Spending cap reached resets 8:20am" and "You've hit
// your session limit · resets 3am (UTC)" (#407). Matched as substrings so the
// trailing reset time (which varies) doesn't have to be exact. They are the
// fallback: the stream's structured rate-limit signals are matched first, so a
// third wording still reads as a cap abort.
var spendingCapAbortMarkers = []string{"Spending cap reached", "hit your session limit"}

// syntheticModel is the model id the API stamps on a turn it injected itself
// rather than a real model response. A spending-cap abort ships its notice as a
// `model:"<synthetic>"` assistant turn.
const syntheticModel = "<synthetic>"

// rateLimitError is the top-level error a synthetic assistant turn carries when the
// account's usage window rejected the request (#407).
const rateLimitError = "rate_limit"

// rateLimitRejected is the rate_limit_event status of a request the usage window
// refused. "allowed_warning" is not it: a healthy session near its limit carries
// that one. Nor is a rejected event with isUsingOverage set: the CLI stamps that on
// a session that carries on under overage.
const rateLimitRejected = "rejected"

// IsSpendingCapAbort reports whether a stream-json line is a spending-cap abort
// (BEH-494): a `rate_limit_event` whose status is rejected (and not running on
// overage), a `model:"<synthetic>"`
// assistant turn with error "rate_limit" (#407), or — by the message wording — the
// `is_error` result or synthetic turn carrying the cap text (BEH-568). The
// structured signals come first because the prose changes with the CLI's version:
// a wording the markers miss turned the retry-after-reset class into BEH-691's
// zero-real-turns "needs a human" (#407). The cap can strike at session start and
// ship no terminal result event, so keying off the result alone risks mislabelling
// it "never ran". The session is killed before doing any real work, so — like a
// usage-policy refusal — the harness treats it as a distinct, retry-after-reset
// class. The synthetic gate keeps a real assistant turn that merely quotes the cap
// text from counting; a malformed line is never a cap abort (it just returns false).
func IsSpendingCapAbort(line string) bool {
	_, ok := capAbort(line)
	return ok
}

// capSignal is what a cap-abort line says: its message text (empty for a
// rate_limit_event) and the epoch the window resets at (0 when the line names none).
type capSignal struct {
	text     string
	resetsAt int64
}

// capAbort reads a stream-json line as a spending-cap abort — the shapes
// IsSpendingCapAbort recognises — and ok=false when it is not one. It is the single
// source of truth for "is this a cap abort, and what did it say", so
// IsSpendingCapAbort and SpendingCapResetTime can't drift apart.
func capAbort(line string) (capSignal, bool) {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return capSignal{}, false
	}
	switch e.Type {
	case "rate_limit_event":
		if e.RateLimitInfo.Status == rateLimitRejected && !e.RateLimitInfo.IsUsingOverage {
			return capSignal{resetsAt: e.RateLimitInfo.ResetsAt}, true
		}
	case "result":
		if e.IsError && hasCapMarker(e.Result) {
			return capSignal{text: e.Result}, true
		}
	case "assistant":
		if e.Message.Model != syntheticModel {
			break
		}
		var text string
		for _, block := range e.Message.Content {
			if block.Type == "text" {
				text = block.Text
				if hasCapMarker(text) {
					return capSignal{text: text}, true
				}
			}
		}
		if e.Error == rateLimitError {
			return capSignal{text: text}, true
		}
	}
	return capSignal{}, false
}

// hasCapMarker reports whether text carries one of the cap-abort wordings.
func hasCapMarker(text string) bool {
	for _, m := range spendingCapAbortMarkers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// capResetRe matches the reset clock-time the cap message carries ("resets 8:40am",
// "resets 11:05 PM"). The minutes are optional so a bare "resets 8am" still parses;
// the meridiem is required (an unqualified hour is too ambiguous to trust).
var capResetRe = regexp.MustCompile(`(?i)resets\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)`)

// SpendingCapResetTime extracts the reset time from a spending-cap abort line. A
// rejected rate_limit_event names it exactly, as a Unix epoch, and that wins (#407),
// returned in now's location. Otherwise it parses the clock-time the message text
// names and resolves it to the next occurrence of that wall-clock time strictly
// after now, in now's location (BEH-708). The abort message names the exact reset ("Spending cap
// reached resets 8:40am"), which the harness historically discarded — parsing it lets
// the cap backoff wait until the cap actually clears instead of a fixed guess. ok=false
// when the line is not a cap abort or carries no reset time, in which case the
// caller keeps its fixed fallback backoff. For the text, the timezone is assumed to be now's location
// (the message carries none); the caller applies a margin and a sanity ceiling so a
// timezone-skewed or wrapped-to-tomorrow resolution degrades to the fixed backoff rather
// than an absurd wait.
func SpendingCapResetTime(line string, now time.Time) (time.Time, bool) {
	sig, ok := capAbort(line)
	if !ok {
		return time.Time{}, false
	}
	if sig.resetsAt > 0 {
		return time.Unix(sig.resetsAt, 0).In(now.Location()), true
	}
	m := capResetRe.FindStringSubmatch(sig.text)
	if m == nil {
		return time.Time{}, false
	}
	hour, err := strconv.Atoi(m[1])
	if err != nil || hour < 1 || hour > 12 {
		return time.Time{}, false
	}
	minute := 0
	if m[2] != "" {
		if minute, err = strconv.Atoi(m[2]); err != nil || minute > 59 {
			return time.Time{}, false
		}
	}
	// 12-hour → 24-hour: 12am is midnight (00:00), 12pm is noon (12:00).
	switch strings.ToLower(m[3]) {
	case "am":
		if hour == 12 {
			hour = 0
		}
	case "pm":
		if hour != 12 {
			hour += 12
		}
	}
	reset := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !reset.After(now) {
		reset = reset.Add(24 * time.Hour) // the named time already passed today → next occurrence
	}
	return reset, true
}

// IsNoRealTurns reports whether a stream-json line is a terminal result event that
// billed $0 (BEH-691) — the model was never invoked, so the session did zero real
// work. This is the deterministic-crash fingerprint of a prompt-expansion no-op: a
// mis-expanded `!`-backtick slash command runs a stray host command that errors, and
// the whole session degenerates to a zero-turn no-op — no model call, $0 cost, yet it
// exits cleanly (see prompt.defang). Such a crash is deterministic, so re-launching
// the identical prompt fails identically; the harness reads this flag to fail fast
// rather than spend BEH-543's environmental-crash retry on it. Only an explicit
// total_cost_usd of 0 counts: a result event lacking the field (nil) is not a signal,
// and a genuine OOM/launch crash is SIGKILLed before it can emit a clean $0 result, so
// it never trips this and stays on the retryable path. A malformed line is never a match.
func IsNoRealTurns(line string) bool {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return false
	}
	return e.Type == "result" && e.TotalCostUSD != nil && *e.TotalCostUSD == 0
}

// reviewVerdictMarker is the stable lead of the /review-worktree report (step 5 of
// the skill: "## Review: <branch> …"). The qualitative seven-lens review ends in
// this report, so its presence in an assistant turn is the signal that the review
// actually ran — keyed off the header prefix so the variable branch/intent/diff
// stats that follow don't have to match.
const reviewVerdictMarker = "## Review:"

// IsReviewVerdict reports whether a stream-json line is the /review-worktree
// session emitting its verdict — an assistant turn carrying a text block led by
// the "## Review:" report header (BEH-525). The harness uses this to tell whether
// the qualitative review completed: a session OOM-killed mid-gate (exit 137) emits
// no report, so the harness must not let a green host-side gate re-run masquerade
// as a full review. Only an assistant text block counts (the agent's own output,
// not a result event or tool call); a malformed line is never a verdict.
func IsReviewVerdict(line string) bool {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return false
	}
	if e.Type != "assistant" {
		return false
	}
	for _, block := range e.Message.Content {
		if block.Type == "text" && strings.Contains(block.Text, reviewVerdictMarker) {
			return true
		}
	}
	return false
}

// reviewBlockedValue is the disposition the /review-worktree report carries when
// it could NOT autonomously resolve a Blocker/Important finding and a human
// decision is required (BEH-580). The autonomous pipeline has no approver, so the
// reviewer self-resolves what it can (applies a safe fix, or accepts-and-documents
// a deliberate change) and emits "Disposition: clear"; only a genuinely unresolved
// finding emits "Disposition: blocked".
const reviewBlockedValue = "blocked"

// IsReviewBlocked reports whether a stream-json line is a /review-worktree verdict
// declaring a blocked disposition (BEH-580): an assistant text block carrying the
// "## Review:" report header AND a Disposition line whose value is "blocked". That
// pairing means the review ran and found a Blocker/Important finding it could not
// autonomously resolve — so the harness must fail the push closed and keep the
// worktree rather than open a PR with the finding unaddressed (the BEH-439 leak).
// The header is required so a "Disposition: blocked" mentioned outside a review
// report can't trip it; a malformed line is never blocked. It reads the same
// per-line parse ReviewDisposition does, so markdown emphasis can't hide a blocked
// verdict from one parser and not the other (#304), and only the TERMINAL
// Disposition line — the one ReviewDisposition returns — counts: a finding that
// quotes the blocked form while describing the format can't hold back a clear
// verdict (#308). ReviewQuotesBlocked reports that case so it can be logged.
func IsReviewBlocked(line string) bool {
	ds := verdictDispositions(line)
	return len(ds) > 0 && ds[len(ds)-1].value == reviewBlockedValue
}

// ReviewQuotesBlocked reports whether a /review-worktree verdict carries a
// blocked Disposition line above a terminal one that is not blocked — a report
// whose findings quote the blocked form, or one that contradicts itself (#308).
// IsReviewBlocked reads it by its terminal line; this lets the caller say so in
// the run log, so an operator can tell a quoted block from a real one.
func ReviewQuotesBlocked(line string) bool {
	ds := verdictDispositions(line)
	if len(ds) == 0 || ds[len(ds)-1].value == reviewBlockedValue {
		return false
	}
	for _, d := range ds[:len(ds)-1] {
		if d.value == reviewBlockedValue {
			return true
		}
	}
	return false
}

// reviewDispositionLabel leads the verdict's terminal disposition line —
// "Disposition: clear — <reason>" or "Disposition: blocked — <reason>".
const reviewDispositionLabel = "Disposition"

// ReviewDisposition returns the Disposition line of a /review-worktree verdict —
// an assistant text block carrying the "## Review:" header — with its reason
// verbatim (#44). The harness records it so a re-run's review over the same
// commits is told what the prior review concluded instead of re-deriving it. The
// line comes back normalized to the plain "Disposition: <value> — <reason>" form
// whatever markdown the reviewer wrapped it in (#304). The last such line in the
// block wins; ok is false for any other line.
func ReviewDisposition(line string) (string, bool) {
	ds := verdictDispositions(line)
	if len(ds) == 0 {
		return "", false
	}
	return ds[len(ds)-1].line, true
}

// disposition is one parsed Disposition line of a review verdict: value is the
// lower-cased first word after the label ("clear", "blocked"), line the whole
// line in its plain form.
type disposition struct {
	value string
	line  string
}

// verdictDispositions returns every Disposition line in the stream-json line's
// "## Review:" text blocks, in order; none for any other line.
func verdictDispositions(line string) []disposition {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil || e.Type != "assistant" {
		return nil
	}
	var ds []disposition
	for _, block := range e.Message.Content {
		if block.Type != "text" || !strings.Contains(block.Text, reviewVerdictMarker) {
			continue
		}
		for _, l := range strings.Split(block.Text, "\n") {
			if d, ok := parseDisposition(l); ok {
				ds = append(ds, d)
			}
		}
	}
	return ds
}

// markdownEmphasis are the characters a reviewer may wrap a report label or value
// in: bold/italic stars and underscores, and code backticks.
const markdownEmphasis = "*_`"

// parseDisposition reads one report line as a Disposition line, looking through
// leading list, quote or heading markers and the markdown emphasis around the label
// and its value, so "**Disposition:** blocked — x", "__Disposition:__ clear",
// "- Disposition: clear", "### Disposition: blocked" and the plain form all parse
// (#304).
func parseDisposition(l string) (disposition, bool) {
	l = strings.TrimLeft(strings.TrimSpace(l), " \t-+>#"+markdownEmphasis)
	if len(l) < len(reviewDispositionLabel) || !strings.EqualFold(l[:len(reviewDispositionLabel)], reviewDispositionLabel) {
		return disposition{}, false
	}
	rest := strings.TrimLeft(l[len(reviewDispositionLabel):], markdownEmphasis)
	if !strings.HasPrefix(rest, ":") {
		return disposition{}, false
	}
	rest = strings.TrimLeft(rest[1:], " \t"+markdownEmphasis)
	end := strings.IndexFunc(rest, func(r rune) bool { return !unicode.IsLetter(r) })
	if end < 0 {
		end = len(rest)
	}
	value := strings.ToLower(rest[:end])
	reason := strings.TrimLeft(rest[end:], markdownEmphasis)
	return disposition{value: value, line: strings.TrimSpace(reviewDispositionLabel + ": " + value + reason)}, true
}

// turnZeroNoOpMaxTurns is the num_turns ceiling below which a subtype="success",
// non-error result that produced NO final output text is read as a degenerate
// turn-0 no-op (BEH-709) rather than a real success. The crash the pinned CLI
// ships when its `!`+backtick inline-bash directive errors reports exactly
// num_turns=3 with an empty result; a session that did any real work reports both
// a non-empty final result and many more turns, so this window cannot catch one.
const turnZeroNoOpMaxTurns = 3

// isTurnZeroNoOp reports whether a result event is the pinned CLI's turn-0 no-op:
// a subtype="success", non-error terminal result that produced NO final output
// text (an empty `result`) in a handful of turns. The `!`+backtick directive in
// the prompt runs host-of-sandbox, errors, and the session degenerates to a
// zero-work run that still exits 0 with is_error=false — so keying off is_error /
// exit code alone reads it as success and masks the crash (BEH-709). Requiring a
// POSITIVE num_turns <= turnZeroNoOpMaxTurns keeps a minimal result event that
// simply omits num_turns (num_turns=0) from being mislabelled: only a reported,
// genuinely low turn count paired with an empty result is the crash signature.
func isTurnZeroNoOp(e event) bool {
	return e.Type == "result" && e.Subtype == "success" && !e.IsError &&
		strings.TrimSpace(e.Result) == "" &&
		e.NumTurns >= 1 && e.NumTurns <= turnZeroNoOpMaxTurns
}

// IsTurnZeroNoOp reports whether a stream-json line is the pinned CLI's turn-0
// no-op result (BEH-709), so the session layer can surface it onto its Outcome the
// way it does a usage-policy refusal or spending-cap abort. It is the terminal
// masked-success shape: a subtype="success", non-error result that produced no
// output in a handful of turns because the prompt's `!`+backtick directive errored
// host-of-sandbox and the session degenerated to zero real work while still
// exiting 0. A malformed line is never a no-op (it just returns false).
func IsTurnZeroNoOp(line string) bool {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return false
	}
	return isTurnZeroNoOp(e)
}

// Narrate turns one line of claude's `--output-format stream-json` into a concise
// console narration string, returning ok=false to skip it. The full raw stream
// is teed to the per-run jsonl regardless; this is only the human-friendly
// summary shown when the harness is not running --verbose. Never panics — a
// malformed line is simply skipped so a single bad chunk can't kill the run. It is
// a thin wrapper over NarrateRecord that drops the structured kind, so existing
// console-only callers are unaffected.
func Narrate(line string) (string, bool) {
	msg, _, ok := NarrateRecord(line)
	return msg, ok
}

// NarrateRecord is Narrate plus the structured loopstream.Kind for the line, so a
// caller mirroring narration into the global event stream (ADR-0005) can classify
// it without re-parsing the prose: a tool_use turn is KindToolUse, a terminal
// result is KindSessionResult. ok=false (and an empty kind) for an
// uninteresting/malformed line, exactly as Narrate.
func NarrateRecord(line string) (string, loopstream.Kind, bool) {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return "", "", false
	}

	if e.Type == "result" {
		mark := "✓"
		if e.IsError {
			mark = "✗"
		}
		secs := ""
		if e.DurationMS != nil {
			secs = fmt.Sprintf(" (%ds)", int(math.Round(*e.DurationMS/1000)))
		}
		subtype := e.Subtype
		if subtype == "" {
			subtype = "ended"
		}
		// An is_error result that still carries subtype "success" (the cap/limit
		// aborts ship exactly this shape — BEH-495) would narrate the
		// contradictory "✗ session success". Coerce the word so it agrees with the
		// ✗ mark.
		if e.IsError && subtype == "success" {
			subtype = "error"
		}
		// A non-error "success" result that produced no output in <=3 turns is the
		// turn-0 no-op (BEH-709), not a real success. Surface it with the ✗ mark and a
		// distinct word so it is never read as the harness's success signal — the
		// stage's own ground-truth check (e.g. an absent findings dropbox) then routes
		// it to the retry/never-ran class instead of a masked "✓ session success".
		if isTurnZeroNoOp(e) {
			mark = "✗"
			subtype = "no-op (turn-0 crash — no output)"
		}
		return fmt.Sprintf("%s session %s%s", mark, subtype, secs), loopstream.KindSessionResult, true
	}

	if e.Type == "assistant" {
		for _, block := range e.Message.Content {
			if block.Type == "tool_use" && block.Name != "" {
				return "⚒ " + block.Name, loopstream.KindToolUse, true
			}
		}
	}

	return "", "", false
}

// transportErrorClasses are the API-error classes the pinned CLI stamps on a turn
// for a request the API host never answered, or answered with a 5xx: a connection
// error (DNS, refused, reset, no route) and a timeout are "server_error", a 529
// is "overloaded" (#486). Every other class — a rejected credential, billing, the
// usage window, a bad request — fails the same way on a re-launch.
var transportErrorClasses = map[string]bool{"server_error": true, "overloaded": true}

// transportAPIErrors are the typed kinds a transport-class turn may carry and
// still be transient: none, or "no_response" (the API held the stream past the
// CLI's deadline). A "tls_untrusted_ca" or "gateway_content_type" server_error is
// the host's proxy or CA setup, which a re-launch meets again.
var transportAPIErrors = map[string]bool{"": true, "no_response": true}

// transportErrorMarkers are the CLI's wordings for a request that never reached
// the API, or that the API failed server-side. They are the fallback for a result
// event, which carries the error's text but not its class.
var transportErrorMarkers = []string{
	"Can't reach the API server",
	"Unable to connect to API. Check your internet",
	"Unable to connect to API (",
	"Connection dropped (",
	"Connection to the API was lost (",
	"Request timed out. Check your internet connection",
	"Connection refused",
	"No internet route",
	"This is a server-side issue",
}

// apiErrorTerminal is the result event's terminal_reason after the CLI ended the
// session on an API-error turn.
const apiErrorTerminal = "api_error"

// IsAPITransportError reports whether a stream-json line says the session ended
// because the API was unreachable or failing, not because of anything the session
// did (#486): an `is_api_error_message` assistant turn of a transport class, or
// the result event with terminal_reason "api_error" whose text is one of the
// CLI's connection-failure wordings. The CLI has already spent its own api_retry
// budget by then. That is infrastructure, which the caller can wait out and
// re-launch over, not a failed session. Every other API error, a spending cap
// included (its own class, IsSpendingCapAbort), is not one; nor is a malformed
// line.
func IsAPITransportError(line string) bool {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return false
	}
	switch e.Type {
	case "assistant":
		return e.IsAPIErrorMessage && transportErrorClasses[e.Error] && transportAPIErrors[e.APIError]
	case "result":
		if e.TerminalReason != apiErrorTerminal || hasCapMarker(e.Result) {
			return false
		}
		for _, m := range transportErrorMarkers {
			if strings.Contains(e.Result, m) {
				return true
			}
		}
	}
	return false
}

// RetryEdge is how one stream-json line moves an api_retry window (#489).
type RetryEdge int

const (
	// RetryNone leaves the window as it is.
	RetryNone RetryEdge = iota
	// RetryOpen opens the window, or keeps an open one open.
	RetryOpen
	// RetryClose closes an open window.
	RetryClose
)

// APIRetryEdge reports how a stream-json line moves the api_retry window: the
// span of active time the CLI spends waiting out a failed API request rather
// than running the session (#489). A system event of subtype api_retry opens it.
// The pinned CLI emits one before each retry, whatever the failure: a connection
// error (error_status null), a 5xx, a 529 or a 429 rate limit. The next turn the
// CLI hands on closes it: an assistant turn (its synthetic API-error turn
// included, which ends the retrying), a user turn or the result. Every other
// event (init, model_fallback, a rate_limit_event, …) and a malformed line leave
// it as it is.
func APIRetryEdge(line string) RetryEdge {
	var e event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return RetryNone
	}
	switch e.Type {
	case "system":
		if e.Subtype == "api_retry" {
			return RetryOpen
		}
	case "assistant", "user", "result":
		return RetryClose
	}
	return RetryNone
}
