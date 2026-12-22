package stages

import (
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/session"
)

// #496: the implementation and review sessions are handed the list command of a
// gate that sets one, so a session can see the test files the host's run of the
// gate will select and run them too, not only the tests of the modules it changed.
func TestImplementationAndReviewSessionsAreHandedAGatesListCommand(t *testing.T) {
	cfg := stageCfg()
	cfg.Gates = []config.Gate{{Name: "unit", Command: "pnpm test:unit:changed", ListCommand: "pnpm test:unit:changed --list"}}
	for name, launch := range map[string]func(t *testing.T) *hostio.Fake{
		"implementation": func(t *testing.T) *hostio.Fake {
			h, repo := fresh(t, "gh-496")
			h.AgentFn = commitsHandoff(h, repo)
			Implementation(h, cfg, stageLog(t, "gh-496"), Args{Identifier: "gh-496", Force: true})
			return h
		},
		"review": func(t *testing.T) *hostio.Fake {
			h, _ := handedOff(t, "gh-496")
			Review(h, cfg, stageLog(t, "gh-496"), Args{Identifier: "gh-496"})
			return h
		},
		"scoped review of a conflict resolution": func(t *testing.T) *hostio.Fake {
			h, repo := handedOff(t, "gh-496")
			repo.Merge("api_test.go", "Run()\n", "a sibling's test of Run")
			repo.Conflict("gh-496")
			resolvesBeyondTheConflict(h, repo, session.Outcome{ReviewVerdictEmitted: true})
			Review(h, cfg, stageLog(t, "gh-496"), Args{Identifier: "gh-496"})
			if got := labels(h.Agents); len(got) != 3 || got[2] != "review-resolution" {
				t.Fatalf("agent runs = %v, want a scoped review after the conflict resolution", got)
			}
			h.Agents = h.Agents[2:]
			return h
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := launch(t)
			if len(h.Agents) == 0 {
				t.Fatal("no session launched")
			}
			if p := h.Agents[0].Prompt; !strings.Contains(p, "`pnpm test:unit:changed --list`") {
				t.Errorf("the %s session is not handed the gate's list command", name)
			}
		})
	}
}
