package fix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/session"
)

// unitChangedGate is herd's changed-scope unit gate: it runs only the tests the
// diff against origin/main reaches.
var unitChangedGate = config.Gate{Name: "unit", Command: "pnpm test:unit --changed origin/main"}

// dataTestRed is #523's red: the PR changed a data file an existing test, outside
// the resolved file's area, reads.
var dataTestRed = session.Outcome{ExitCode: 1, StderrTail: "FAIL src/catalog/catalog.test.ts > reads the seed data"}

func headRuns(h *hostio.Fake) []hostio.ShellRun {
	var out []hostio.ShellRun
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, headGateStep) {
			out = append(out, s)
		}
	}
	return out
}

// #523, replayed: pr-doctor merged origin/main into a human's PR and the
// session resolved the one file git stopped on. The changed-scope unit gate went
// red over the merge, and the red-base check was inconclusive, since that gate
// selects nothing on origin/main alone. Before, the branch took the blame,
// nothing was pushed and every later run re-gated the same saved merge into the
// same red. Now the harness gates the PR's pre-merge head alone on that gate,
// finds it red there too, and clears the resolution to push with a verdict that
// names the gate: the PR was red before the merge, and the resolution is not at
// fault.
func TestARedReGateThePRHeadFailsTooBeforeTheMergeIsPushed(t *testing.T) {
	e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
		if run.Command == unitChangedGate.Command {
			return dataTestRed
		}
		return session.Outcome{}
	})
	e.Cfg.Gates = []config.Gate{{Name: "build", Command: "make build"}, unitChangedGate}
	wt := h.Worktree()
	head, _ := wt.HeadSHA()

	res := e.ResolveConflict(Conflict{Target: Target{}, Strategy: Merge, Head: head, Regate: func(e Env) GateResult { return e.ResolutionGates("gate") }})

	if !res.OK || !res.Resolved {
		t.Fatalf("a resolution red only where the PR head is red too must be clear to push, got %+v", res)
	}
	if res.HeadRed == nil || res.HeadRed.SHA != head || res.HeadRed.Gate.FailedGate != "unit" {
		t.Fatalf("HeadRed = %+v, want the PR head %s red on gate %q", res.HeadRed, head, "unit")
	}
	if runs := baseRuns(h); len(runs) != 0 {
		t.Errorf("gated origin/main with a diff-scoped gate that selects nothing there: %+v", runs)
	}
	runs := headRuns(h)
	if len(runs) != 1 || runs[0].Label != headGateStep+"-unit" || runs[0].Command != unitChangedGate.Command {
		t.Fatalf("want one run of the failed gate alone, as configured, over the PR head; got %+v", runs)
	}
	if runs[0].WorktreePath == wt.Path() {
		t.Errorf("the PR head was gated over the resolved branch, want the pre-merge head alone")
	}
	got := runLog(t, e)
	if !strings.Contains(got, "PR head red before merge, resolution not at fault") || !strings.Contains(got, `gate \"unit\"`) {
		t.Errorf("run.jsonl must give the verdict and name the gate; got %s", got)
	}
}

// A PR head that passes the gate the merge fails leaves the red the
// resolution's: nothing is pushed.
func TestARedReGateThePRHeadPassesStaysTheResolutions(t *testing.T) {
	e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, "gate-") {
			return dataTestRed
		}
		return session.Outcome{}
	})
	e.Cfg.Gates = []config.Gate{unitChangedGate}
	head, _ := h.Worktree().HeadSHA()

	res := e.ResolveConflict(Conflict{Strategy: Merge, Head: head, Regate: func(e Env) GateResult { return e.ResolutionGates("gate") }})

	if res.OK || res.HeadRed != nil || !res.Resolved {
		t.Fatalf("want the resolution's own red re-gate, got %+v", res)
	}
	if len(headRuns(h)) != 1 {
		t.Errorf("the PR head was not gated: %+v", h.Shells)
	}
}

// A PR head whose gate run failed for its environment says nothing of the head:
// the red stays the resolution's.
func TestAnEnvironmentalRedOnThePRHeadIsNoVerdict(t *testing.T) {
	e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, headGateStep) {
			return session.Outcome{ExitCode: 127, StderrTail: "bash: pnpm: command not found"}
		}
		return dataTestRed
	})
	e.Cfg.Gates = []config.Gate{unitChangedGate}
	head, _ := h.Worktree().HeadSHA()

	res := e.ResolveConflict(Conflict{Strategy: Merge, Head: head, Regate: func(e Env) GateResult { return e.ResolutionGates("gate") }})

	if res.OK || res.HeadRed != nil {
		t.Fatalf("an environmental red on the head proves nothing, got %+v", res)
	}
}

// A conflict with no pre-merge head to compare, as the review stage's own
// rebase has, gates nothing more than before.
func TestARedReGateWithNoHeadGatesNoHead(t *testing.T) {
	e, h := redBaseEnv(t, func(hostio.ShellRun) session.Outcome { return dataTestRed })
	e.Cfg.Gates = []config.Gate{unitChangedGate}

	res := e.ResolveConflict(Conflict{Regate: func(e Env) GateResult { return e.ResolutionGates("gate") }})

	if res.OK || res.HeadRed != nil {
		t.Fatalf("want the branch's own red re-gate, got %+v", res)
	}
	if runs := headRuns(h); len(runs) != 0 {
		t.Errorf("gated a head no caller named: %+v", runs)
	}
}

// A diff-scoped gate with a base_command runs it over the PR head with {paths}
// the resolved branch's diff against origin/main: the targets the red re-gate
// selected, so the head is compared on the same tests.
func TestARedDiffScopedGateRunsItsBaseCommandOverThePRHead(t *testing.T) {
	e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, "basegate") {
			return session.Outcome{}
		}
		return dataTestRed
	})
	g := unitChangedGate
	g.BaseCommand = "pnpm test:unit --files {paths}"
	e.Cfg.Gates = []config.Gate{g}
	wt := h.Worktree()
	head, _ := wt.HeadSHA()
	var paths []string

	res := e.ResolveConflict(Conflict{Strategy: Merge, Head: head, Regate: func(e Env) GateResult {
		paths, _ = wt.DiffPaths()
		return e.ResolutionGates("gate")
	}})

	if !res.OK || res.HeadRed == nil {
		t.Fatalf("want the PR head red on the same targets, got %+v", res)
	}
	runs := headRuns(h)
	if want := "pnpm test:unit --files " + shellQuote(paths); len(runs) != 1 || runs[0].Command != want {
		t.Errorf("head runs = %+v, want one running %q", runs, want)
	}
}

// RedHead answers for a red re-gate of a saved resolution too, which a later
// run re-gates with no session.
func TestRedHeadComparesARedGateWithThePRHead(t *testing.T) {
	e, h := redBaseEnv(t, func(hostio.ShellRun) session.Outcome { return dataTestRed })
	e.Cfg.Gates = []config.Gate{unitChangedGate}
	head, _ := h.Worktree().HeadSHA()

	got := e.RedHead(GateResult{Outcome: dataTestRed, FailedGate: "unit"}, head)

	if got == nil || got.SHA != head {
		t.Fatalf("RedHead = %+v, want the head %s red", got, head)
	}
	if e.RedHead(GateResult{Outcome: dataTestRed, FailedGate: "unit"}, "") != nil {
		t.Error("RedHead with no head must answer nil")
	}
}

// A resolution that left the worktree dirty is held whatever the PR head says,
// so its head is not gated: that run would cost a provision and a Gate for a
// verdict nothing reads.
func TestARedReGateOverADirtyWorktreeGatesNoHead(t *testing.T) {
	e, h := redBaseEnv(t, func(hostio.ShellRun) session.Outcome { return dataTestRed })
	e.Cfg.Gates = []config.Gate{unitChangedGate}
	wt := h.Worktree()
	head, _ := wt.HeadSHA()

	res := e.ResolveConflict(Conflict{Strategy: Merge, Head: head, Regate: func(e Env) GateResult {
		if err := os.WriteFile(filepath.Join(wt.Path(), "stray.txt"), []byte("left behind\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return e.ResolutionGates("gate")
	}})

	if res.OK || res.HeadRed != nil {
		t.Fatalf("a dirty resolution must not be cleared to push, got %+v", res)
	}
	if runs := headRuns(h); len(runs) != 0 {
		t.Errorf("gated the PR head for a resolution its dirty tree holds anyway: %+v", runs)
	}
}
