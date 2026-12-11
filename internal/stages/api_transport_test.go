package stages

import (
	"errors"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/session"
)

// lostTheAPI is the #486 review session: it amends the handoff with its fix,
// commits it, and then the host loses DNS, so the CLI exits 1 on an API
// transport error before the verdict. A later review session reaches the verdict.
func lostTheAPI(h *hostio.Fake, repo *gittest.Repo) func(int, hostio.AgentRun) session.Outcome {
	calls := 0
	return func(int, hostio.AgentRun) session.Outcome {
		if calls++; calls > 1 {
			return session.Outcome{ReviewVerdictEmitted: true}
		}
		wt := h.Worktree()
		repo.Commit(wt, "review-fix.txt", "the review's fix\n", "wip")
		repo.Git(wt.Path(), "reset", "-q", "--soft", "HEAD~1")
		repo.Git(wt.Path(), "commit", "-q", "--amend", "--no-edit")
		return session.Outcome{ExitCode: 1, APITransportError: true}
	}
}

// #486: a review the API transport cut short is infrastructure, not a failed
// review. The stage waits for the API host to resolve and spends its second
// attempt, which reaches the verdict, and the branch ships.
func TestReviewWaitsOutAnAPITransportErrorAndRelaunches(t *testing.T) {
	h, repo := handedOff(t, "#486")
	h.AgentFn = lostTheAPI(h, repo)
	log := stageLog(t, "#486")

	res := Review(h, stageCfg(), log, Args{Identifier: "#486"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("the second attempt reached its verdict over green gates, so it ships; got %+v", res)
	}
	if got := labels(h.Agents); len(got) != 2 || got[1] != reviewSession+"-retry2" {
		t.Fatalf("agent runs = %v, want the review re-launched as attempt 2/2", got)
	}
	if !called(h, "await-api") {
		t.Errorf("calls = %v, want the stage to wait for the API host before re-launching", h.Calls)
	}
}

// The #486 incident, replayed: implementation hands off, review amends the
// handoff and then loses the API, and the API host still does not resolve after
// the wait. Nothing ships and no second session launches into the dead network.
// The next dispatch must start at review, not spend a new implementation
// session on the finished branch.
func TestAReviewThatLostTheAPIResumesAtReviewOnTheNextDispatch(t *testing.T) {
	h, repo := fresh(t, "#486")
	log := stageLog(t, "#486")
	h.AgentFn = commitsHandoff(h, repo)
	if res := Implementation(h, stageCfg(), log, Args{Identifier: "#486"}); !res.OK {
		t.Fatalf("implementation: want a verified handoff, got %+v", res)
	}
	h.AgentFn = lostTheAPI(h, repo)
	h.APIErr = errors.New("lookup api.anthropic.com: no such host")
	sessions := len(h.Agents)

	res := Review(h, stageCfg(), log, Args{Identifier: "#486"})

	if res.OK || res.Disposition == Shipped {
		t.Fatalf("a review that never reached its verdict ships nothing, got %+v", res)
	}
	if got := labels(h.Agents[sessions:]); len(got) != 1 {
		t.Errorf("review runs = %v, want no re-launch while the API host does not resolve", got)
	}
	got := narration(t, log)
	for _, want := range []string{"API", "review pending"} {
		if !strings.Contains(got, want) {
			t.Errorf("run log must say %q; run.jsonl = %s", want, got)
		}
	}

	h.AgentFn = noSession(t)
	sessions = len(h.Agents)
	if res := Implementation(h, stageCfg(), log, Args{Identifier: "#486"}); !res.OK {
		t.Errorf("the next dispatch starts at review: want OK, got %+v", res)
	}
	if len(h.Agents) != sessions {
		t.Errorf("agent runs = %v, want no implementation session on the re-dispatch", labels(h.Agents[sessions:]))
	}
}
