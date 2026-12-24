package fix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/basegate"
	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/prompt"
	"github.com/danoleary/agent-harness/internal/session"
)

// conflictEnv is an Env over a real worktree carrying a handoff, whose gates are
// green and whose conflict-resolution session does resolve.
func conflictEnv(t *testing.T, resolve func(*gittest.Repo, *hostio.Fake)) (Env, *gittest.Repo) {
	t.Helper()
	repo := gittest.New(t)
	repo.Handoff("proj-1")
	h := hostio.NewFake(repo.Checkout(), "proj-1")
	h.AgentFn = func(int, hostio.AgentRun) session.Outcome {
		resolve(repo, h)
		return session.Outcome{}
	}
	log := testLog(t)
	cfg := config.Config{}
	cfg.GateLockDir = t.TempDir()
	return Env{Host: h, Cfg: cfg, Log: log, Who: "review"}, repo
}

func runLog(t *testing.T, e Env) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.Log.Dir, "run.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// #164, replayed: the resolution session ran the same replay against the same
// origin/main the branch was cut from. Both commits applied and the tree matched
// the reviewed tip byte for byte. Nothing was resolved, so the log must not say a
// conflict was.
func TestAResolutionWhoseReplayWasCleanIsNotLoggedAsAResolvedConflict(t *testing.T) {
	e, _ := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
		wt := h.Worktree()
		tip, _ := wt.HeadSHA()
		repo.Git(wt.Path(), "reset", "-q", "--hard", "origin/main")
		repo.Git(wt.Path(), "cherry-pick", "origin/main.."+tip)
	})

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return GateResult{} }})

	if !res.OK {
		t.Fatalf("a branch on origin/main with a green re-gate is clear to push, got %+v", res)
	}
	got := runLog(t, e)
	if !strings.Contains(got, "replay was clean in the sandbox — no conflict to resolve") {
		t.Errorf("run.jsonl must say the replay was clean; got %s", got)
	}
	if strings.Contains(got, "conflict resolved") {
		t.Errorf("run.jsonl must not claim a conflict was resolved; got %s", got)
	}
}

// A session that resolved a real conflict is still logged as having done so.
func TestAResolvedConflictIsLoggedAsResolved(t *testing.T) {
	e, repo := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) { repo.Resolve(h.Worktree()) })
	repo.Conflict("proj-1")
	if err := e.Host.FetchMain(); err != nil {
		t.Fatal(err)
	}

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return GateResult{} }})

	if !res.OK {
		t.Fatalf("a resolved, re-gated conflict is clear to push, got %+v", res)
	}
	if got := runLog(t, e); !strings.Contains(got, "conflict resolved") || strings.Contains(got, "no conflict to resolve") {
		t.Errorf("run.jsonl must say the conflict was resolved; got %s", got)
	}
}

// redBaseEnv is conflictEnv over a Consumer with one Gate, "check", whose
// resolution session resolves a real conflict, and whose shell runs answer
// shell: the re-gate over the resolved branch and any gate over the base.
func redBaseEnv(t *testing.T, shell func(hostio.ShellRun) session.Outcome) (Env, *hostio.Fake) {
	t.Helper()
	e, repo := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) { repo.Resolve(h.Worktree()) })
	e.Cfg.ProjectPath = t.TempDir()
	e.Cfg.Gates = []config.Gate{{Name: "check", Command: "make check"}}
	e.Who = "pr-fix"
	repo.Conflict("proj-1")
	if err := e.Host.FetchMain(); err != nil {
		t.Fatal(err)
	}
	h := e.Host.(*hostio.Fake)
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome { return shell(run) }
	return e, h
}

// mainDoesNotBuild is #250's shell: origin/main does not compile by itself (two
// PRs merged without seeing each other's change, so an interface gained a method
// one implementation lacks), so `make check` exits 2 over the resolved branch and
// over the base alike.
func mainDoesNotBuild(hostio.ShellRun) session.Outcome {
	return session.Outcome{ExitCode: 2, StderrTail: "internal/fake/fake.go:14:9: *Fake does not implement Port (missing method Close)"}
}

// #250, replayed: the session rebased the branch onto origin/main and resolved it
// cleanly, but origin/main does not build by itself, so the full re-gate went
// red on the base's compile error. Before, the run blamed the branch. Now the
// harness gates origin/main alone, finds it red on the same gate, and reports a
// red base: one confirmed, recorded verdict for that SHA, and nothing pushed.
func TestARedReGateOverARedBaseIsTheBasesNotTheBranchs(t *testing.T) {
	e, h := redBaseEnv(t, mainDoesNotBuild)
	wt := h.Worktree()
	base, err := wt.RefSHA("origin/main")
	if err != nil {
		t.Fatal(err)
	}

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return e.Gates("gate") }})

	if res.OK {
		t.Fatalf("a red re-gate must not authorise a push, got %+v", res)
	}
	if res.BaseRed == nil {
		t.Fatalf("a re-gate red on a gate origin/main fails too must report a red base, got %+v", res)
	}
	if res.BaseRed.SHA != base || res.BaseRed.Verdict.Gate != "check" || !res.BaseRed.Recorded {
		t.Errorf("BaseRed = %+v, want origin/main %s red on %q, recorded by this run", res.BaseRed, base, "check")
	}
	// The base is gated alone, in a worktree of its own, and its red is confirmed
	// by a re-run before it counts (#189).
	var onBase []string
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, "basegate") {
			onBase = append(onBase, s.Label)
			if s.WorktreePath == wt.Path() {
				t.Errorf("gate %s ran over the resolved branch, want origin/main alone", s.Label)
			}
		}
	}
	if want := []string{"basegate-check", "basegate-confirm-check"}; strings.Join(onBase, ",") != strings.Join(want, ",") {
		t.Errorf("base gate runs = %v, want %v", onBase, want)
	}
	if v, ok := basegate.For(e.Cfg).Read(base); !ok || v.Gate != "check" {
		t.Errorf("recorded verdict for %s = %+v, %v; want red on %q, shared with the ticket loop", base, v, ok, "check")
	}
	got := runLog(t, e)
	if !strings.Contains(got, "base is red, not the branch") {
		t.Errorf("run.jsonl must say the base is red, not the branch; got %s", got)
	}
	if strings.Contains(got, "post-resolution gate re-run failed") {
		t.Errorf("run.jsonl must not blame the branch; got %s", got)
	}
}

// A base the verdict record already holds red on the same gate is not gated
// again: the record answers for that SHA.
func TestARedReGateReadsARecordedRedBase(t *testing.T) {
	e, h := redBaseEnv(t, mainDoesNotBuild)
	base, _ := h.Worktree().RefSHA("origin/main")
	if _, err := basegate.For(e.Cfg).Write(base, basegate.Verdict{Gate: "check"}); err != nil {
		t.Fatal(err)
	}

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return e.Gates("gate") }})

	if res.BaseRed == nil || res.BaseRed.Recorded {
		t.Fatalf("want a red base read from the record, got %+v", res)
	}
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, "basegate") {
			t.Errorf("gated the recorded base again (%s)", s.Label)
		}
	}
}

// The branch is still to blame when the base passes the gate the re-gate failed,
// or fails a different one.
func TestARedReGateOverAGreenBaseIsTheBranchs(t *testing.T) {
	for name, baseGate := range map[string]string{"green base": "", "base red elsewhere": "lint"} {
		t.Run(name, func(t *testing.T) {
			e, h := redBaseEnv(t, mainDoesNotBuild)
			base, _ := h.Worktree().RefSHA("origin/main")
			if _, err := basegate.For(e.Cfg).Write(base, basegate.Verdict{Gate: baseGate}); err != nil {
				t.Fatal(err)
			}

			res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return e.Gates("gate") }})

			if res.OK || res.BaseRed != nil || !res.Resolved {
				t.Fatalf("want a resolved conflict whose own re-gate is red, got %+v", res)
			}
			if got := runLog(t, e); !strings.Contains(got, "post-resolution gate re-run failed") {
				t.Errorf("run.jsonl must blame the branch; got %s", got)
			}
		})
	}
}

// #472: a re-gate over a resolved branch that the kernel killed on its run and its
// re-run is not the branch's red. Nothing is pushed, but the reason says the gate
// was killed twice, and origin/main is not gated to blame it either: a base gated
// under the same memory pressure would be killed too.
func TestAReGateKilledTwiceIsInfraNotTheBranchsRed(t *testing.T) {
	e, h := redBaseEnv(t, func(hostio.ShellRun) session.Outcome {
		return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
	})

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return e.Gates("gate") }})

	if res.OK || !res.Resolved || res.BaseRed != nil {
		t.Fatalf("want a resolved conflict held over an infra re-gate, got %+v", res)
	}
	if !strings.Contains(res.Reason, "killed twice (likely OOM)") {
		t.Errorf("Reason = %q, want the double kill named", res.Reason)
	}
	if got := runLog(t, e); strings.Contains(got, "post-resolution gate re-run failed") || strings.Contains(got, "): test failure") {
		t.Errorf("run.jsonl must not read as a real red:\n%s", got)
	}
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, "basegate") {
			t.Errorf("gated the base over an infra red (%s)", s.Label)
		}
	}
}

// A base gated alone that passes is recorded green, and the branch keeps the
// blame for its red re-gate.
func TestARedReGateGatesTheBaseAndFindsItGreen(t *testing.T) {
	e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, "basegate") {
			return session.Outcome{}
		}
		return mainDoesNotBuild(run)
	})
	base, _ := h.Worktree().RefSHA("origin/main")

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return e.Gates("gate") }})

	if res.BaseRed != nil || res.OK {
		t.Fatalf("a green base leaves the red re-gate the branch's, got %+v", res)
	}
	if v, ok := basegate.For(e.Cfg).Read(base); !ok || !v.Green() {
		t.Errorf("recorded verdict = %+v, %v; want green", v, ok)
	}
}

// A base gated alone whose Corepack download fails on its run and its re-run was
// never gated (#470): it records no verdict, is not re-run as a red, and the
// branch keeps the blame for its red re-gate.
func TestARedReGateOverABaseThatCannotBootstrapRecordsNothing(t *testing.T) {
	var e Env
	e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, "basegate") {
			if err := os.WriteFile(filepath.Join(e.Log.Dir, run.Label+".log"), []byte(corepackStreamRed), 0o644); err != nil {
				t.Fatal(err)
			}
			return session.Outcome{ExitCode: 1}
		}
		return mainDoesNotBuild(run)
	})
	base, _ := h.Worktree().RefSHA("origin/main")

	res := e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return e.Gates("gate") }})

	if res.BaseRed != nil || res.OK {
		t.Fatalf("a base never gated leaves the red re-gate the branch's, got %+v", res)
	}
	if v, ok := basegate.For(e.Cfg).Read(base); ok {
		t.Errorf("recorded verdict = %+v, want none for a base never gated", v)
	}
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, "basegate-confirm") {
			t.Errorf("re-ran the gates over the base (%s): a download failure is no red to confirm", s.Label)
		}
	}
}

// overlapsFrom is a resolution session that resolves the conflict and writes
// report, verbatim, as its overlap file; "" writes none.
func overlapsFrom(t *testing.T, report string) (Env, *hostio.Fake) {
	t.Helper()
	e, repo := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
		repo.Resolve(h.Worktree())
		run := h.Agents[len(h.Agents)-1]
		if report == "" {
			return
		}
		if run.FindingsDir == "" {
			t.Fatal("the replay session was given no /findings dropbox to report an overlap in")
		}
		if err := os.WriteFile(filepath.Join(run.FindingsDir, prompt.OverlapsFile), []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	repo.Conflict("proj-1")
	if err := e.Host.FetchMain(); err != nil {
		t.Fatal(err)
	}
	return e, e.Host.(*hostio.Fake)
}

// #255, replayed: while the branch was in flight, main merged a hand-off-to-a-
// human capability (a new port method and a Disposition) in the area where the
// branch had built its own hand-off path. The session resolved the conflict but
// left the branch's parallel path in place, and reported it. The host reads that
// report back, so the PR can say so, and still clears the push.
func TestAResolutionCarriesTheOverlapItsSessionReported(t *testing.T) {
	e, _ := overlapsFrom(t, `[{"file": "internal/hostio/hostio.go", "main_added": "Host.HandToHuman and the NeedsHuman Disposition", "branch_duplicates": "Host.Escalate and its blocked-label breadcrumb"}]`)

	res := e.ResolveConflict(Conflict{Strategy: Rebase, Regate: func(Env) GateResult { return GateResult{} }})

	if !res.OK {
		t.Fatalf("a reported overlap does not hold the push, got %+v", res)
	}
	want := []Overlap{{File: "internal/hostio/hostio.go", MainAdded: "Host.HandToHuman and the NeedsHuman Disposition", BranchDuplicates: "Host.Escalate and its blocked-label breadcrumb"}}
	if len(res.Overlaps) != 1 || res.Overlaps[0] != want[0] {
		t.Errorf("Overlaps = %+v, want %+v", res.Overlaps, want)
	}
	if got := runLog(t, e); !strings.Contains(got, "internal/hostio/hostio.go") || !strings.Contains(got, "#255") {
		t.Errorf("run.jsonl must name the overlapping file; got %s", got)
	}
}

// No file, an empty one or an empty list means no overlap; a file the host
// cannot parse is narrated and carries none. A report a prior resolution left in
// the dropbox is cleared before the session, so it is never carried twice.
func TestAResolutionWithNoUsableOverlapReportCarriesNone(t *testing.T) {
	for name, report := range map[string]string{"no file": "", "empty file": " \n", "empty list": "[]", "malformed": "{not json"} {
		t.Run(name, func(t *testing.T) {
			e, _ := overlapsFrom(t, report)
			stale := filepath.Join(e.Log.FindingsDir("rebasefix"), prompt.OverlapsFile)
			if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
				t.Fatal(err)
			}
			if report == "" {
				if err := os.WriteFile(stale, []byte(`[{"file": "stale.go", "main_added": "x", "branch_duplicates": "y"}]`), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			res := e.ResolveConflict(Conflict{Strategy: Rebase, Regate: func(Env) GateResult { return GateResult{} }})

			if !res.OK || len(res.Overlaps) != 0 {
				t.Fatalf("want a clear push with no overlap, got %+v", res)
			}
			if got := runLog(t, e); (name == "malformed") != strings.Contains(got, "could not read the conflict resolution's overlap report") {
				t.Errorf("only a malformed report is narrated as unreadable; got %s", got)
			}
		})
	}
}

// The merge variant is unchanged (#255): it gets no dropbox to write a report in.
func TestAMergeResolutionMountsNoOverlapDropbox(t *testing.T) {
	e, h := overlapsFrom(t, "")

	e.ResolveConflict(Conflict{Strategy: Merge, Regate: func(Env) GateResult { return GateResult{} }})

	if got := h.Agents[0].FindingsDir; got != "" {
		t.Errorf("merge resolution FindingsDir = %q, want none", got)
	}
}

// #473: the resolution session is told to format the resolved tree, and it can
// only find the formatter through the Consumer's gates, so the prompt it launches
// with must name them as configured.
func TestTheResolutionSessionIsToldTheConsumersGates(t *testing.T) {
	e, repo := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) { repo.Resolve(h.Worktree()) })
	e.Cfg.Gates = []config.Gate{{Name: "test", Command: "dotnet test"}, {Name: "format", Command: "dotnet format --verify-no-changes"}}
	repo.Conflict("proj-1")
	if err := e.Host.FetchMain(); err != nil {
		t.Fatal(err)
	}

	_ = e.ResolveConflict(Conflict{Regate: func(Env) GateResult { return GateResult{} }})

	h := e.Host.(*hostio.Fake)
	if len(h.Agents) != 1 {
		t.Fatalf("want one resolution session, got %d", len(h.Agents))
	}
	if want := "`format`: `dotnet format --verify-no-changes`"; !strings.Contains(h.Agents[0].Prompt, want) {
		t.Errorf("resolution prompt must name the Consumer's format gate %s", want)
	}
}

// #501, replayed: the session resolved the conflict, then ended its turn while
// its test of the resolution ran in the background, and the CLI killed the run
// as the session exited 0. The run log must not say the conflict was resolved:
// it says the resolution is unverified and names the lost run, and the re-gate
// still decides the push.
func TestAResolutionWhoseSessionLostItsTestRunIsLoggedUnverified(t *testing.T) {
	e, repo := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) { repo.Resolve(h.Worktree()) })
	repo.Conflict("proj-1")
	if err := e.Host.FetchMain(); err != nil {
		t.Fatal(err)
	}
	h := e.Host.(*hostio.Fake)
	resolve := h.AgentFn
	h.AgentFn = func(n int, run hostio.AgentRun) session.Outcome {
		out := resolve(n, run)
		out.LostBackground = []string{"go test ./internal/fix/ ./internal/prloop/"}
		return out
	}
	regated := false

	res := e.ResolveConflict(Conflict{Regate: func(e Env) GateResult { regated = true; return GateResult{} }})

	if !res.OK || !regated {
		t.Fatalf("an unverified resolution is still re-gated and, green, cleared to push; got %+v (regated %v)", res, regated)
	}
	got := runLog(t, e)
	if strings.Contains(got, "conflict resolved") {
		t.Errorf("run.jsonl must not claim the conflict was resolved; got %s", got)
	}
	if !strings.Contains(got, "⚠ conflict resolution unverified") || !strings.Contains(got, "go test ./internal/fix/ ./internal/prloop/") {
		t.Errorf("run.jsonl must say the resolution is unverified and name the lost run; got %s", got)
	}
}

// #501: the first host gate over the resolved tree was killed, so the unit gate
// after it never ran, and no run anywhere tested the resolution. A gate killed
// twice still holds the push (#472), but the gates after it run: green, the hold
// stays the kill's; red, the red is the branch's.
func TestAReGateKilledTwiceStillRunsTheGatesAfterIt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unit      session.Outcome
		wantInfra bool
	}{
		{"unit green", session.Outcome{}, true},
		{"unit red", session.Outcome{ExitCode: 1, StderrTail: "--- FAIL: TestResolvedMerge"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, h := redBaseEnv(t, func(run hostio.ShellRun) session.Outcome {
				if strings.HasSuffix(run.Label, "-unit") {
					return tc.unit
				}
				return session.Outcome{ExitCode: 2, StderrTail: "golangci-lint: signal: killed"}
			})
			e.Cfg.Gates = []config.Gate{{Name: "lint", Command: "make lint"}, {Name: "unit", Command: "make test"}}

			res := e.ResolveConflict(Conflict{Regate: func(e Env) GateResult { return e.ResolutionGates("gate") }})

			if res.OK || !res.Resolved {
				t.Fatalf("a re-gate with a gate killed twice holds the push, got %+v", res)
			}
			ran := false
			for _, s := range h.Shells {
				ran = ran || s.Label == "gate-unit"
			}
			if !ran {
				t.Errorf("the unit gate after the killed lint never ran: %+v", h.Shells)
			}
			if infra := strings.Contains(res.Reason, `"lint" was killed twice`); infra != tc.wantInfra {
				t.Errorf("Reason = %q, want the double kill named: %v", res.Reason, tc.wantInfra)
			}
			if !tc.wantInfra && res.Gate.FailedGate != "unit" {
				t.Errorf("FailedGate = %q, want the red unit gate", res.Gate.FailedGate)
			}
		})
	}
}
