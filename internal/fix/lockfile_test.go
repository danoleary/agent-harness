package fix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/session"
)

// frozenInstall is the Consumer's post_create in #514's incident: a pnpm
// workspace installed from its lockfile, frozen.
const frozenInstall = "pnpm install --frozen-lockfile"

// lockfileConflictEnv is #514's incident: a dependency-upgrade branch that bumps
// a package in package.json and pnpm-lock.yaml, against an origin/main that
// changed both too, so the replay stops on the lockfile. The session resolves it
// (here keeping the branch's side), and every shell run answers shell.
func lockfileConflictEnv(t *testing.T, shell func(hostio.ShellRun) session.Outcome) (Env, *hostio.Fake) {
	t.Helper()
	repo := gittest.New(t)
	wt := repo.Worktree("proj-1")
	if err := wt.Create(); err != nil {
		t.Fatal(err)
	}
	repo.Commit(wt, "package.json", `{"dependencies":{"vitest":"^3.2.4"}}`+"\n", "Bump vitest to 3.2.4")
	repo.Commit(wt, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages:\n  vitest@3.2.4: {}\n", "Regenerate the lockfile for vitest 3.2.4")
	repo.MergeFiles(map[string]string{
		"package.json":   `{"dependencies":{"vitest":"^3.1.0","zod":"^4.0.0"}}` + "\n",
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\npackages:\n  vitest@3.1.0: {}\n  zod@4.0.0: {}\n",
	}, "Add zod")
	h := hostio.NewFake(repo.Checkout(), "proj-1")
	if err := h.FetchMain(); err != nil {
		t.Fatal(err)
	}
	h.AgentFn = func(int, hostio.AgentRun) session.Outcome {
		repo.Resolve(h.Worktree())
		return session.Outcome{}
	}
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome { return shell(run) }
	cfg := config.Config{}
	cfg.PostCreate = frozenInstall
	cfg.GateLockDir = t.TempDir()
	cfg.ProjectPath = t.TempDir()
	cfg.Gates = []config.Gate{{Name: "check", Command: "make check"}}
	return Env{Host: h, Cfg: cfg, Log: testLog(t), Who: "pr-fix"}, h
}

func green(hostio.ShellRun) session.Outcome { return session.Outcome{} }

// #514, replayed: the session resolved a pnpm-lock.yaml conflict with no
// registry to install from, so the worktree's node_modules were whatever an
// offline install left. The harness now re-runs post_create over the resolution
// before any gate, so the gates run on dependencies installed from the lockfile
// that is committed.
func TestAResolvedLockfileIsInstalledBeforeTheGatesRun(t *testing.T) {
	e, h := lockfileConflictEnv(t, green)

	res := e.ResolveConflict(Conflict{Conflicted: []string{"pnpm-lock.yaml"}, Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if !res.OK {
		t.Fatalf("a lockfile that installs as committed, re-gated green, is clear to push, got %+v", res)
	}
	if got, want := shellLabels(h), "prep-resolution,gate-check"; got != want {
		t.Errorf("shell runs = %s, want %s: post_create over the resolution, then the gate", got, want)
	}
	if h.Shells[0].Command != frozenInstall || h.Shells[0].WorktreePath != h.Worktree().Path() {
		t.Errorf("reinstall = %+v, want post_create in the resolved worktree", h.Shells[0])
	}
	if p := h.Agents[0].Prompt; !strings.Contains(p, "re-runs post_create (`"+frozenInstall+"`) host-side over your commit") {
		t.Errorf("the session must be told the harness installs the lockfile it commits; got %s", p)
	}
	if got := runLog(t, e); !strings.Contains(got, "re-running post_create over the resolution, which changed pnpm-lock.yaml") {
		t.Errorf("run.jsonl must say why post_create ran again; got %s", got)
	}
}

// The incident's other half: a lockfile no tool verified. A frozen install that
// refuses it is the verdict, and nothing is gated or pushed.
func TestAResolvedLockfileThatDoesNotInstallIsNotPushed(t *testing.T) {
	e, h := lockfileConflictEnv(t, func(run hostio.ShellRun) session.Outcome {
		if run.Label == "prep-resolution" {
			return session.Outcome{ExitCode: 1, StderrTail: "ERR_PNPM_OUTDATED_LOCKFILE Cannot install with \"frozen-lockfile\" because pnpm-lock.yaml is not up to date with package.json"}
		}
		return session.Outcome{}
	})

	res := e.ResolveConflict(Conflict{Conflicted: []string{"pnpm-lock.yaml"}, Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if res.OK || res.Resolved {
		t.Fatalf("a resolved lockfile post_create cannot install must not be pushed or saved as a resolution, got %+v", res)
	}
	if got := shellLabels(h); got != "prep-resolution" {
		t.Errorf("shell runs = %s, want post_create alone: no gate over a tree whose dependencies did not install", got)
	}
	if !strings.Contains(res.Reason, "pnpm-lock.yaml") {
		t.Errorf("reason %q must name the lockfile", res.Reason)
	}
	if got := runLog(t, e); !strings.Contains(got, "post_create exited 1 over the resolved pnpm-lock.yaml") {
		t.Errorf("run.jsonl must say the resolved lockfile did not install; got %s", got)
	}
}

// A post_create that regenerates rather than verifies rewrites a hand-merged
// lockfile: what it would install is not what was committed, so nothing ships.
func TestAResolvedLockfileThatPostCreateRewritesIsNotPushed(t *testing.T) {
	e, h := lockfileConflictEnv(t, func(run hostio.ShellRun) session.Outcome {
		if run.Label == "prep-resolution" {
			if err := os.WriteFile(filepath.Join(run.WorktreePath, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\npackages:\n  vitest@3.2.4: {}\n  zod@4.0.0: {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return session.Outcome{}
	})

	res := e.ResolveConflict(Conflict{Conflicted: []string{"pnpm-lock.yaml"}, Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if res.OK || res.Resolved {
		t.Fatalf("a lockfile post_create rewrites must not be pushed or saved as a resolution, got %+v", res)
	}
	if got := shellLabels(h); got != "prep-resolution" {
		t.Errorf("shell runs = %s, want post_create alone", got)
	}
	if got := runLog(t, e); !strings.Contains(got, "post_create rewrote the worktree over the resolved pnpm-lock.yaml") {
		t.Errorf("run.jsonl must say post_create rewrote the resolution; got %s", got)
	}
}

// A clean host-side replay that brings origin/main's lockfile change under the
// branch changes the installed tree too, with no session: it is reinstalled.
func TestAHostReplayThatBringsInALockfileChangeIsInstalledBeforeTheGatesRun(t *testing.T) {
	repo := gittest.New(t)
	repo.Handoff("proj-1")
	repo.Merge("pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages:\n  zod@4.0.0: {}\n", "Add zod")
	h := hostio.NewFake(repo.Checkout(), "proj-1")
	if err := h.FetchMain(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{}
	cfg.PostCreate = frozenInstall
	cfg.GateLockDir = t.TempDir()
	cfg.Gates = []config.Gate{{Name: "check", Command: "make check"}}
	e := Env{Host: h, Cfg: cfg, Log: testLog(t), Who: "pr-fix"}

	replay := e.ReplayOnBase(Conflict{Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if !replay.Replayed || !replay.Result.OK {
		t.Fatalf("a clean replay re-gated green is clear to push, got %+v", replay)
	}
	if got, want := shellLabels(h), "prep-resolution,gate-check"; got != want {
		t.Errorf("shell runs = %s, want %s", got, want)
	}
}

// A resolution that changes no lockfile leaves the installed dependencies as
// they are: post_create is not run again.
func TestAResolutionThatChangesNoLockfileIsNotReinstalled(t *testing.T) {
	e, h := redBaseEnv(t, green)
	e.Cfg.PostCreate = frozenInstall

	res := e.ResolveConflict(Conflict{Conflicted: []string{"proj-1.txt"}, Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if !res.OK {
		t.Fatalf("want a green resolution, got %+v", res)
	}
	if got := shellLabels(h); got != "gate-check" {
		t.Errorf("shell runs = %s, want the gate alone", got)
	}
}
