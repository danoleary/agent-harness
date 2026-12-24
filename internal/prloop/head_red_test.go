package prloop

import (
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// redOnTheHead is #523's shell: the gate is red over the merge and over the PR's
// pre-merge head alike, and green on origin/main alone.
func redOnTheHead(_ int, s hostio.ShellRun) session.Outcome {
	if strings.HasPrefix(s.Label, "gate-") || strings.HasPrefix(s.Label, "headgate-") {
		return session.Outcome{ExitCode: 1, StderrTail: "FAIL src/catalog/catalog.test.ts > reads the seed data"}
	}
	return session.Outcome{}
}

// #523, replayed: pr-doctor merged origin/main into a human's PR, and the
// resolution's re-gate went red on a test the PR's own change breaks. Before,
// the branch took the blame, nothing was pushed and the merge was saved for the
// next run to re-gate into the same red. Now the PR's pre-merge head is gated
// alone, fails the same gate, and the resolution is pushed, with nothing saved.
func TestFixPushesAResolutionWhoseRedThePRHeadHadBeforeTheMerge(t *testing.T) {
	h, it, repo := prHost(t, humanItem(Conflict))
	h.ShellFn = redOnTheHead
	log := pipelineLog(t)

	Fix(h, pipelineCfg(), log, it, prDoctor())

	if got := calls(h); !strings.Contains(got, "shell headgate-check|") || !strings.Contains(got, "|push|") {
		t.Fatalf("the PR head must be gated and the merge pushed; calls = %v", h.Calls)
	}
	if !onMain(repo, "alice/widget") {
		t.Error("the merge must have reached origin")
	}
	if out := repo.Git(repo.Dir, "for-each-ref", "refs/harness/resolved/"); out != "" {
		t.Errorf("a pushed resolution leaves no saved ref for a re-gate: %s", out)
	}
	if events := readEvents(t, log); !strings.Contains(events, "PR head red before merge, resolution not at fault") {
		t.Errorf("the run log must give the verdict:\n%s", events)
	}
}

// A resolution an earlier run saved over its red re-gate, as every run before
// #523 did, is re-gated by the next run at that head: red there too, it is
// compared with the PR's pre-merge head and pushed, not saved again.
func TestFixPushesASavedResolutionWhoseRedThePRHeadHadBeforeTheMerge(t *testing.T) {
	h, it, repo := prHost(t, humanItem(Conflict))
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(s.Label, "gate-") {
			return session.Outcome{ExitCode: 1}
		}
		return session.Outcome{}
	}
	if res := Fix(h, pipelineCfg(), pipelineLog(t), it, prDoctor()); res.OK {
		t.Fatalf("a red re-gate over a green head pushes nothing, got %+v", res)
	}
	if out := repo.Git(repo.Dir, "for-each-ref", "refs/harness/resolved/"); out == "" {
		t.Fatal("the first run must save its resolution")
	}

	retry := hostio.NewFake(repo.Checkout(), ticket.Slug(Key(it.PR.Number)))
	retry.Branch = it.PR.HeadBranch
	retry.ShellFn = redOnTheHead
	log := pipelineLog(t)
	Fix(retry, pipelineCfg(), log, it, prDoctor())

	for _, l := range agentLabels(retry) {
		if l == "rebasefix" {
			t.Fatalf("a saved resolution needs no session, got %v", agentLabels(retry))
		}
	}
	if got := calls(retry); !strings.Contains(got, "shell headgate-check|") || !strings.Contains(got, "|push|") {
		t.Fatalf("the saved resolution must be compared with the PR head and pushed; calls = %v", retry.Calls)
	}
	if events := readEvents(t, log); !strings.Contains(events, "PR head red before merge, resolution not at fault") {
		t.Errorf("the run log must give the verdict:\n%s", events)
	}
}
