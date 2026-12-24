package stages

import (
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// The #502 incident: a child ticket of an umbrella told its sessions to follow
// sections of the umbrella's planned ADR, cited by the next free number, while
// origin/main's highest ADR sat one below it.
const incident502Body = "Implement the lease split as ADR-0085 §Decision 2 and §Decision 3 lay it out, keeping the vocabulary ADR-0084 set."

// mainWithADRsTo0084 lands ADRs up to 0084 on origin/main, as it stood.
func mainWithADRsTo0084(t *testing.T, merge func(map[string]string, string)) {
	t.Helper()
	merge(map[string]string{
		"docs/adr/0083-a-cleared-branch-the-network-kept-from-origin-only-lands-on-the-next-run.md": "# 0083\n",
		"docs/adr/0084-a-ci-fix-gate-killed-twice-is-inconclusive-and-ci-judges-it.md":              "# 0084\n",
	}, "Record the ADRs (#534)")
}

// The run still dispatches — option (b) of #502 — but the run log warns, and both
// the implementation and the review session are told the ADR is missing, that the
// ticket's acceptance criteria are the only spec, and to name the gap in the
// handoff. An ADR origin/main has is not named.
func TestImplementationAndReviewNameACitedADRMissingFromOriginMain(t *testing.T) {
	h, repo := fresh(t, "#502")
	h.Trk.Ticket = ticket.Ticket{Identifier: "#502", Title: "Split the lease", Description: incident502Body}
	h.AgentFn = commitsHandoff(h, repo)
	mainWithADRsTo0084(t, repo.MergeFiles)
	log := stageLog(t, "#502")

	res := Implementation(h, stageCfg(), log, Args{Identifier: "#502"})
	if !res.OK || len(h.Agents) != 1 {
		t.Fatalf("a missing ADR must never skip the dispatch, got %+v with runs %v", res, labels(h.Agents))
	}
	h.AgentFn = func(int, hostio.AgentRun) session.Outcome { return session.Outcome{} }
	Review(h, stageCfg(), log, Args{Identifier: "#502"})
	if len(h.Agents) < 2 {
		t.Fatalf("review launched no session: %v", labels(h.Agents))
	}

	if got := narration(t, log); !strings.Contains(got, "⚠ #502 cites ADR-0085, which is not on origin/main") || strings.Contains(got, "ADR-0084, which") {
		t.Errorf("run log does not warn about ADR-0085 alone:\n%s", got)
	}
	for i, p := range []string{h.Agents[0].Prompt, h.Agents[1].Prompt} {
		if !strings.Contains(p, "ADR-0085, which is not on `origin/main`") || !strings.Contains(p, "the only spec") {
			t.Errorf("session %d (%s): prompt does not name the missing ADR-0085:\n%s", i, h.Agents[i].Label, p)
		}
		if strings.Contains(p, "`docs/adr/0084-*.md`") {
			t.Errorf("session %d: names ADR-0084, which origin/main has", i)
		}
	}
}

// Once the ADR lands, the ticket's citation says nothing.
func TestImplementationIsQuietWhenEveryCitedADRIsOnOriginMain(t *testing.T) {
	h, repo := fresh(t, "#502")
	h.Trk.Ticket = ticket.Ticket{Identifier: "#502", Title: "Split the lease", Description: "Follow ADR-0084."}
	h.AgentFn = commitsHandoff(h, repo)
	mainWithADRsTo0084(t, repo.MergeFiles)
	log := stageLog(t, "#502")

	Implementation(h, stageCfg(), log, Args{Identifier: "#502"})

	if got := narration(t, log); strings.Contains(got, "not on origin/main") {
		t.Errorf("an ADR on origin/main raised the advisory:\n%s", got)
	}
	if p := h.Agents[0].Prompt; strings.Contains(p, "not on `origin/main`") {
		t.Errorf("an ADR on origin/main reached the prompt:\n%s", p)
	}
}
