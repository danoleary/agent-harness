package stages

import (
	"errors"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ship"
)

// The #490 incident's remote errors: the pre-rebase fetch and the push both timed
// out connecting to the git remote on port 443.
var (
	connectTimeout = errors.New("git push --force-with-lease origin feat/gh-490: fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443 after 75003 ms: Couldn't connect to server")
	fetchTimeout   = errors.New("git fetch origin main: fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443 after 75001 ms: Couldn't connect to server")
)

// reviewsWithAFix is a review session that commits a fix of its own over the
// handoff and reaches a clear verdict.
func reviewsWithAFix(h *hostio.Fake, repo *gittest.Repo) func(int, hostio.AgentRun) session.Outcome {
	return func(int, hostio.AgentRun) session.Outcome {
		repo.Commit(h.Worktree(), "review-fix.txt", "the review's fix\n", "Tighten the handoff's error message (#490)")
		return session.Outcome{ReviewVerdictEmitted: true, ReviewDisposition: "Disposition: clear — no findings left"}
	}
}

// noStage fails the test on any session launch.
func noStage(t *testing.T, why string) func(int, hostio.AgentRun) session.Outcome {
	return func(_ int, run hostio.AgentRun) session.Outcome {
		t.Errorf("%s: launched %q", why, run.Label)
		return session.Outcome{}
	}
}

// hostGateRuns counts the host Gate re-runs among the host's shell containers.
func hostGateRuns(h *hostio.Fake) int {
	n := 0
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, gateStep) {
			n++
		}
	}
	return n
}

// firstRunLosesTheRemote is run 1 of #490: implementation hands off, the review
// commits a fix and clears the branch over green host Gates, and then the fetch
// and the push cannot reach the remote. The daemon's committed-fix recovery that
// follows the no-PR run cannot reach it either.
func firstRunLosesTheRemote(t *testing.T, h *hostio.Fake, repo *gittest.Repo, log *runlog.Logger, key string, pushErr error) {
	t.Helper()
	h.AgentFn = commitsHandoff(h, repo)
	if res := Implementation(h, stageCfg(), log, Args{Identifier: key}); !res.OK {
		t.Fatalf("implementation: want a verified handoff, got %+v", res)
	}
	h.AgentFn = reviewsWithAFix(h, repo)
	h.FetchErr, h.ForcePushErr = fetchTimeout, pushErr
	if res := Review(h, stageCfg(), log, Args{Identifier: key}); res.OK || res.Disposition == Shipped {
		t.Fatalf("a push that cannot reach the remote ships nothing, got %+v", res)
	}
	h.OpenPRThere = false
	// The daemon's recovery runs on a later second than the review, and its replay
	// re-picks every commit with the clock's committer date: pin a later one, or the
	// rewritten tip only shows when the two straddle a second (#536).
	t.Setenv("GIT_COMMITTER_DATE", "2030-01-01T00:00:00Z")
	if rec := ship.Recover(h, log, key, LastPushGate(log.Dir)); rec.Shipped {
		t.Fatalf("the recovery cannot reach the remote either, got %+v", rec)
	}
}

// The #490 incident, replayed: every session and the host Gates passed and only
// the push failed, on a network error. Once the remote is back, the next run
// launches no implementation session, no review session and no Gate re-run: it
// rebases, pushes and opens the PR.
func TestAPushTheNetworkFailedAfterAClearReviewOnlyLandsOnTheNextRun(t *testing.T) {
	h, repo := fresh(t, "#490")
	log := stageLog(t, "#490")
	firstRunLosesTheRemote(t, h, repo, log, "#490", connectTimeout)
	if g := LastPushGate(log.Dir); g == nil || !g.ShipPending {
		t.Fatalf("LastPushGate = %+v, want the cleared tip recorded as ship pending", g)
	}

	h.FetchErr, h.ForcePushErr = nil, nil
	h.AgentFn = noStage(t, "a branch the review cleared and only the network kept from origin")
	sessions, gates := len(h.Agents), hostGateRuns(h)

	if res := Implementation(h, stageCfg(), log, Args{Identifier: "#490"}); !res.OK {
		t.Fatalf("implementation: want the stage skipped as OK, got %+v", res)
	}
	res := Review(h, stageCfg(), log, Args{Identifier: "#490"})

	if !res.OK || res.Disposition != Shipped {
		t.Fatalf("the cleared branch lands on the next run, got %+v", res)
	}
	if len(h.Agents) != sessions {
		t.Errorf("agent runs = %v, want none on the re-run", labels(h.Agents[sessions:]))
	}
	if n := hostGateRuns(h) - gates; n != 0 {
		t.Errorf("%d host Gate re-runs on the re-run, want none over the tip the review's Gates already passed", n)
	}
	if repo.OnOrigin(h.Worktree().Branch()) == "" || !called(h, "create-pr PROJ-1: a ticket") {
		t.Errorf("calls = %v, want the branch pushed and its PR opened", h.Calls)
	}
	got := narration(t, log)
	for _, want := range []string{"ship pending", "#490"} {
		if !strings.Contains(got, want) {
			t.Errorf("run log must say %q; run.jsonl = %s", want, got)
		}
	}
	if g := LastPushGate(log.Dir); g == nil || g.ShipPending {
		t.Errorf("LastPushGate = %+v, want a landed branch no longer ship pending", g)
	}
}

// `gh pr create` that cannot reach GitHub after the push went out leaves the same
// state: the next run lands it without a session.
func TestAPRTheNetworkFailedToOpenOnlyLandsOnTheNextRun(t *testing.T) {
	h, repo := fresh(t, "#490")
	log := stageLog(t, "#490")
	h.AgentFn = commitsHandoff(h, repo)
	if res := Implementation(h, stageCfg(), log, Args{Identifier: "#490"}); !res.OK {
		t.Fatalf("implementation: want a verified handoff, got %+v", res)
	}
	h.AgentFn = reviewsWithAFix(h, repo)
	h.CreatePRErr = errors.New("exit status 1: error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com")
	if res := Review(h, stageCfg(), log, Args{Identifier: "#490"}); res.Disposition == Shipped {
		t.Fatalf("no PR opened, so nothing shipped, got %+v", res)
	}

	h.CreatePRErr = nil
	h.AgentFn = noStage(t, "a pushed branch whose PR the network kept from opening")
	sessions := len(h.Agents)
	if res := Implementation(h, stageCfg(), log, Args{Identifier: "#490"}); !res.OK {
		t.Fatalf("implementation: want the stage skipped as OK, got %+v", res)
	}
	if res := Review(h, stageCfg(), log, Args{Identifier: "#490"}); res.Disposition != Shipped {
		t.Fatalf("the PR opens on the next run, got %+v", res)
	}
	if len(h.Agents) != sessions {
		t.Errorf("agent runs = %v, want none on the re-run", labels(h.Agents[sessions:]))
	}
}

// Only the network is waited out. A push the remote answered and refused, or a
// branch that moved after the clear review, gets the whole pipeline as before.
func TestShipPendingHoldsOnlyForANetworkFailureOverTheClearedTip(t *testing.T) {
	cases := []struct {
		name    string
		pushErr error
		after   func(h *hostio.Fake, repo *gittest.Repo)
	}{
		{"the remote refused the push", errors.New("git push: ! [rejected] feat/gh-490 -> feat/gh-490 (stale info)\nerror: failed to push some refs"), nil},
		{"a commit landed after the clear review", connectTimeout, func(h *hostio.Fake, repo *gittest.Repo) {
			repo.Commit(h.Worktree(), "human.txt", "a human's edit\n", "Adjust the copy")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, repo := fresh(t, "#490")
			log := stageLog(t, "#490")
			firstRunLosesTheRemote(t, h, repo, log, "#490", tc.pushErr)
			if tc.after != nil {
				tc.after(h, repo)
			}
			h.FetchErr, h.ForcePushErr = nil, nil
			h.AgentFn = func(int, hostio.AgentRun) session.Outcome { return session.Outcome{} }
			sessions := len(h.Agents)

			Implementation(h, stageCfg(), log, Args{Identifier: "#490"})

			if len(h.Agents) == sessions {
				t.Errorf("want an implementation session on the re-run, got none")
			}
		})
	}
}
