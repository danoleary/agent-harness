// Package ticket holds the Linear ticket shape the harness needs (fetched
// host-side; see ADR-0001).
package ticket

import (
	"regexp"
	"strings"
	"time"
)

// Ticket is a Linear ticket, as the harness needs it.
type Ticket struct {
	// Identifier is the human identifier, e.g. "BEH-362".
	Identifier string
	Title      string
	// Description is the markdown body (includes the acceptance criteria).
	Description string
	// Priority is the priority name, e.g. "Urgent" — for console narration.
	Priority string
	// URL is the ticket's web URL.
	URL string
	// TeamID is the UUID of the ticket's team — findings are filed back into it.
	TeamID string
	// SubIssues are the ticket's child sub-issues (BEH-619). An umbrella/batch
	// ticket defers its real work to these, and the sandbox is isolated from Linear
	// (ADR-0002), so the harness fetches each child host-side and inlines its full
	// spec into the implementation prompt — the sandbox never reaches Linear.
	SubIssues []SubIssue
	// Prerequisites are the still-open, unmerged pull requests the ticket's body
	// names (#82). Selection holds such a ticket in the queue; when one is
	// dispatched anyway, the envelope names each branch so the session reads the
	// design from it instead of assuming the two PRs are disjoint. A later conflict
	// with base, once that PR merges, is the PR loop's to fix (ADR-0063).
	Prerequisites []Prerequisite
	// Labels are the ticket's tracker labels, as selection read them. The overlap
	// check reads its escape label here (#97).
	Labels []string
	// Created is when the ticket was filed, as the tracker reports it; zero when
	// it reports none. The implementation stage lists the commits that landed on
	// main since then and changed a file the ticket names, since one may already
	// be its fix under another number (#335).
	Created time.Time
}

// HasLabel reports whether the ticket carries label (empty never matches).
func (t Ticket) HasLabel(label string) bool {
	if label == "" {
		return false
	}
	for _, l := range t.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// Prerequisite is one open pull request a ticket builds on.
type Prerequisite struct {
	// Identifier is the PR's Key, e.g. "#81".
	Identifier string
	Title      string
	// Branch is the PR's unmerged head branch, e.g. "feat/gh-80".
	Branch string
	URL    string
}

// Slug is the filesystem- and ref-safe name a Key's worktree and branch are keyed
// off: `.claude/worktrees/<slug>` and `<branch_prefix>/<slug>`. A Linear or Jira
// Key lowercases as-is (`BEH-362` → `beh-362`). A GitHub Key is `#30`, and a `#`
// in a path or ref turns the rest of any unquoted shell line into a comment, so
// it becomes `gh-30`. Anything else outside [a-z0-9-] collapses to one hyphen.
func Slug(key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	if strings.HasPrefix(k, "#") {
		k = "gh-" + k[1:]
	}
	var b strings.Builder
	hyphen := false
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			hyphen = false
			continue
		}
		if !hyphen && b.Len() > 0 {
			b.WriteByte('-')
			hyphen = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// extractionVerbs signal that a ticket creates shared code (a new module,
// component, or helper pulled out of existing files).
var extractionVerbs = []string{"extract", "consolidate", "factor out", "pull out", "pull into", "de-duplicate", "deduplicate", "dedupe"}

// rewireVerbs signal that a ticket then adopts that shared code across several
// existing call sites.
var rewireVerbs = []string{"rewire", "call site", "call-site", "callsite", "consume", "consumes", "consuming", "caller", "callers", "adopt"}

// IsLargeRefactor reports whether the ticket describes a multi-file
// "extract-and-rewire" refactor: extract shared code into new modules AND rewire
// several existing call sites to consume it. These are inherently sequential
// (each call site rewired in turn) and routinely overrun a single tdd cap
// mid-surgery, leaving an uncompilable half-rewired checkpoint that must be
// redone from scratch (BEH-441, BEH-688 Symptom 2) — so the harness grants them
// a larger implementation cap.
//
// The signal is the CO-OCCURRENCE of an extraction verb and a rewire/consume
// verb: either alone is common in ordinary tickets ("extract this helper", "the
// dock consumes the hook"), but together they mark the extract-N-then-rewire-N
// shape. Kept deliberately high-precision — a false positive only over-grants a
// cap, but broadening it would slow the common case, so scope stays narrow.
func (t Ticket) IsLargeRefactor() bool {
	text := strings.ToLower(t.Title + "\n" + t.Description)
	return containsAny(text, extractionVerbs) && containsAny(text, rewireVerbs)
}

func containsAny(text string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(text, n) {
			return true
		}
	}
	return false
}

// openQuestionSignals mark a section heading as one a human was meant to settle
// before the ticket was ready for an agent (#90). Matched against the lowercased
// heading with "agent ready" folded to "agent-ready". Narrow on purpose: a heading
// that merely mentions readiness ("Why this is agent-ready") is not one.
var openQuestionSignals = []string{
	"open question", "unresolved question", "for a human",
	"not agent-ready", "not yet agent-ready", "before this is agent-ready",
}

// settledHeading marks an open-questions heading whose questions are answered.
// Word-bounded, so "unresolved" never reads as "resolved".
var settledHeading = regexp.MustCompile(`\b(resolved|answered|decided)\b`)

// pendingHeading marks a settled word that says the opposite: "to be decided",
// "not yet resolved", "still to be answered".
var pendingHeading = regexp.MustCompile(`\b(not|yet|be)\s+(yet\s+)?(resolved|answered|decided)\b`)

// OpenQuestions returns the headings of the ticket body's sections that still
// list questions for a human, in order: "Open questions (for a human before this
// is agent-ready)" in #55, "Not yet agent-ready", "Questions for a human". A
// Markdown heading or a line that is all bold counts as a heading; a heading in a
// fenced block, one marked resolved, and a section whose content is empty or
// "None" do not. The phrase in running prose is not a section, so it never counts.
//
// It is a heuristic for an advisory, never a skip: a ready label is a human's
// call, and the open questions may not block the work.
func (t Ticket) OpenQuestions() []string {
	var found []string
	open, openLevel := "", 0
	var content strings.Builder
	flush := func() {
		if open != "" && !emptySection(content.String()) {
			found = append(found, open)
		}
		open = ""
		content.Reset()
	}
	fence := ""
	for _, line := range strings.Split(t.Description, "\n") {
		trimmed := strings.TrimSpace(line)
		if marker := fenceOpener(trimmed); fence == "" && marker != "" {
			fence = marker
		} else if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			content.WriteString("code\n")
			continue
		}
		heading, level, ok := headingText(line)
		// A deeper heading or a bold label inside an open section ("### Trackers")
		// is part of its content, not the end of it.
		if !ok || open != "" && level > openLevel {
			content.WriteString(line + "\n")
			continue
		}
		flush()
		if isOpenQuestionsHeading(heading) {
			open, openLevel = heading, level
		}
	}
	flush()
	return found
}

// fenceOpener returns the ``` or ~~~ run that opens a fenced block, or "".
func fenceOpener(trimmed string) string {
	for _, f := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, f) {
			return f
		}
	}
	return ""
}

// boldHeadingLevel ranks a wholly bold line below every ATX heading level.
const boldHeadingLevel = 7

// headingText returns a line's heading text and level when the line is an ATX
// heading (`## Open questions`, level 2) or wholly bold (`**Open questions:**`,
// boldHeadingLevel).
func headingText(line string) (string, int, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return "", 0, false
	}
	trimmed = strings.TrimSpace(trimmed)
	if hashes := len(trimmed) - len(strings.TrimLeft(trimmed, "#")); hashes >= 1 && hashes <= 6 {
		rest := trimmed[hashes:]
		if rest == "" || rest[0] != ' ' && rest[0] != '\t' {
			return "", 0, false
		}
		return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), "#")), hashes, true
	}
	for _, m := range []string{"**", "__"} {
		inner := strings.TrimSuffix(trimmed, ":")
		if len(inner) > 2*len(m) && strings.HasPrefix(inner, m) && strings.HasSuffix(inner, m) {
			text := inner[len(m) : len(inner)-len(m)]
			if !strings.Contains(text, m) {
				return strings.TrimSpace(text), boldHeadingLevel, true
			}
		}
	}
	return "", 0, false
}

func isOpenQuestionsHeading(heading string) bool {
	h := strings.ReplaceAll(strings.ToLower(heading), "agent ready", "agent-ready")
	return containsAny(h, openQuestionSignals) && (!settledHeading.MatchString(h) || pendingHeading.MatchString(h))
}

// emptySection reports whether a section's content says nothing is open.
func emptySection(content string) bool {
	switch strings.Trim(strings.ToLower(content), " \t\n-*_.:;!()") {
	case "", "none", "n/a", "no", "nothing":
		return true
	}
	return false
}

// adrFile matches a numbered ADR filename, with any leading path: the
// `docs/adr/0039-<slug>.md` #197 named.
var adrFile = regexp.MustCompile("(?:[\\w.-]+/)*adr/[0-9]{4}-[^\\s`()\\[\\]'\"]+?\\.md")

// ADRFiles returns each numbered ADR filename the ticket's title or body names,
// once, in order. A ticket that asks for a new ADR by filename fixes its number
// when it is written, and by the time it runs a sibling may have taken it (#228):
// ADR-0034 leaves the number to the next free one on origin/main. An existing ADR
// the ticket links matches too, so the caller can only advise, never rename.
func (t Ticket) ADRFiles() []string {
	var found []string
	seen := map[string]bool{}
	for _, m := range adrFile.FindAllString(t.Title+"\n"+t.Description, -1) {
		if !seen[m] {
			seen[m] = true
			found = append(found, m)
		}
	}
	return found
}

// adrRef matches an ADR cited by number, `ADR-0034`, capturing the number.
var adrRef = regexp.MustCompile(`\bADR-([0-9]{4})\b`)

// ADRRefs returns the number of each ADR the ticket's title or body cites as
// `ADR-NNNN`, once, in order. An umbrella ticket often cites an ADR that is only
// planned, or sits on an unmerged branch, and the sandbox cannot read it (#502):
// the caller checks each against origin/main. A bare filename is ADRFiles' to
// report, not a citation.
func (t Ticket) ADRRefs() []string {
	var found []string
	seen := map[string]bool{}
	for _, m := range adrRef.FindAllStringSubmatch(t.Title+"\n"+t.Description, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			found = append(found, m[1])
		}
	}
	return found
}

// SubIssue is a child of an umbrella/batch ticket, carrying the title + body the
// implementation prompt inlines so a sandboxed session can implement it without
// reaching Linear (BEH-619).
type SubIssue struct {
	Identifier  string
	Title       string
	Description string
	// Done is set when the tracker reports the child completed: merged or
	// resolved, not canceled (#498). The prompt marks a done child as such, and
	// an umbrella whose every child is done is not dispatched.
	Done bool
}

// ChildrenDone reports whether t is an umbrella whose every sub-issue the
// tracker reports done (#498). Its work has all landed under the children's own
// numbers, so a session would only confirm that and stop. False for a ticket
// with no sub-issues.
func (t Ticket) ChildrenDone() bool {
	if len(t.SubIssues) == 0 {
		return false
	}
	for _, s := range t.SubIssues {
		if !s.Done {
			return false
		}
	}
	return true
}
