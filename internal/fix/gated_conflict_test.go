package fix

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/ci"
	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/session"
)

// #508, replayed: the PR is a dependency bump that edits the manifest, the
// lockfile and a config file. While the CI-fix session ran, origin/main moved
// and changed all three, so the PR head from before the fix already conflicts
// with it. The fix touched one other file, which merges cleanly. The fix is not
// the cause, so it is gated on the branch, pushed on its own, and the watch is
// told CI cannot judge it until the next run resolves the conflict. It is not
// gated merged, which cannot be built, and not dropped.
func TestACIFixOverAPRHeadThatAlreadyConflictsIsPushedOnItsOwn(t *testing.T) {
	bumped := map[string]string{"package.json": "main's deps\n", "pnpm-lock.yaml": "main's lock\n", "tsconfig.json": "main's config\n"}
	e, repo := gatedCIEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
		repo.MergeFiles(bumped, "main bumps the same dependencies")
		repo.Commit(h.Worktree(), "src/routes.ts", "export const routes = [];\n", "fix the red check")
	})
	h := e.Host.(*hostio.Fake)
	for file := range bumped {
		repo.Commit(h.Worktree(), file, "the PR's bump\n", "the PR bumps "+file)
	}
	g := e.GatedCI(Target{Slug: "proj-1"})

	err := g.Fix(ci.FixInput{Logs: "FAIL src/routes.test.ts", LogAvailable: true})
	if !errors.Is(err, ci.ErrPushUnwatched) {
		t.Fatalf("err = %v, want the fix pushed unwatched (ci.ErrPushUnwatched)", err)
	}
	if g.Accepted != 1 {
		t.Errorf("Accepted = %d, want the fix accepted for the push", g.Accepted)
	}
	if runs := gateRuns(h); !reflect.DeepEqual(runs, []string{"gate-cifix1-check"}) {
		t.Errorf("gate runs = %v, want the branch gate alone: the merge cannot be built", runs)
	}
	log := runLog(t, e)
	for _, want := range []string{"already conflicts with origin/main", "package.json, pnpm-lock.yaml, tsconfig.json", "none of them a file auto-fix 1 touched"} {
		if !strings.Contains(log, want) {
			t.Errorf("the run log does not say %q:\n%s", want, log)
		}
	}
}

// A conflict the fix's own commits cause is found before any gate runs, and the
// refusal says the conflict is in a file the fix touched.
func TestACIFixThatCausesAConflictIsRefusedBeforeTheGates(t *testing.T) {
	e, _ := gatedCIEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
		repo.Merge("src/routes.ts", "main's routes\n", "main changes the routes")
		repo.Commit(h.Worktree(), "src/routes.ts", "the fix's routes\n", "fix the red check")
	})
	h := e.Host.(*hostio.Fake)
	g := e.GatedCI(Target{Slug: "proj-1"})

	err := g.Fix(ci.FixInput{Logs: "FAIL src/routes.test.ts", LogAvailable: true})
	if err == nil || errors.Is(err, ci.ErrPushUnwatched) {
		t.Fatalf("err = %v, want the fix refused", err)
	}
	if !strings.Contains(err.Error(), "src/routes.ts") || !strings.Contains(err.Error(), "files auto-fix 1 touched: src/routes.ts") || !strings.Contains(err.Error(), "not pushing") {
		t.Errorf("err = %q, want the conflict named as in a file the fix touched", err)
	}
	if runs := gateRuns(h); len(runs) != 0 {
		t.Errorf("gate runs = %v, want none over a fix whose merge conflicts", runs)
	}
	if g.Accepted != 0 {
		t.Errorf("Accepted = %d, want nothing pushed", g.Accepted)
	}
}

// A PR head that already conflicts, under a session that changed no code, has
// nothing to push: an empty re-trigger commit starts no CI on a conflicting PR.
func TestACIFixThatChangedNothingOverAConflictingPRHeadPushesNothing(t *testing.T) {
	e, _ := gatedCIEnv(t, func(repo *gittest.Repo, _ *hostio.Fake) { repo.Conflict("proj-1") })
	h := e.Host.(*hostio.Fake)
	g := e.GatedCI(Target{Slug: "proj-1"})

	err := g.Fix(ci.FixInput{Logs: "FAIL TestFlaky", LogAvailable: true})
	if err == nil || errors.Is(err, ci.ErrPushUnwatched) {
		t.Fatalf("err = %v, want nothing pushed", err)
	}
	if !strings.Contains(err.Error(), "already conflicts with origin/main in proj-1.txt") {
		t.Errorf("err = %q, want the base conflict named", err)
	}
	if runs := gateRuns(h); len(runs) != 0 || g.Accepted != 0 {
		t.Errorf("gate runs = %v, Accepted = %d; want neither", runs, g.Accepted)
	}
}

// #518, replayed: the session committed its fix, started a long verification
// command, and its active-time cap ran out inside it (exit 137). The committed
// fix is gated as a finished session's would be, and accepted when the gates
// pass: the session's exit code is not the verdict.
func TestACIFixCommittedBeforeTheSessionWasCapKilledIsGatedAndPushed(t *testing.T) {
	e, _ := gatedCIEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
		repo.Commit(h.Worktree(), "src/routes.ts", "export const routes = [];\n", "fix the red check")
	})
	h := e.Host.(*hostio.Fake)
	inner := h.AgentFn
	h.AgentFn = func(call int, run hostio.AgentRun) session.Outcome {
		inner(call, run)
		return session.Outcome{ExitCode: sandbox.ExitOOMKill, CapKilled: true}
	}
	g := e.GatedCI(Target{Slug: "proj-1"})

	if err := g.Fix(ci.FixInput{Logs: "FAIL src/routes.test.ts", LogAvailable: true}); err != nil {
		t.Fatalf("a committed fix from a cap-killed session is gated and accepted, got %v", err)
	}
	if g.Accepted != 1 {
		t.Errorf("Accepted = %d, want the fix accepted for the push", g.Accepted)
	}
	if runs := gateRuns(h); !reflect.DeepEqual(runs, []string{"gate-cifix1-check"}) {
		t.Errorf("gate runs = %v, want the branch gate", runs)
	}
	if log := runLog(t, e); !strings.Contains(log, "hit its cap after committing") {
		t.Errorf("the run log does not say the cap-killed session's commits are gated:\n%s", log)
	}
}

// A session that exited non-zero is still a failure when it committed nothing,
// or left uncommitted work beside its commits: there is nothing whole to gate.
func TestACIFixSessionThatExitedNonZeroWithNothingWholeCommittedFails(t *testing.T) {
	for name, act := range map[string]func(*gittest.Repo, *hostio.Fake){
		"nothing committed": func(*gittest.Repo, *hostio.Fake) {},
		"left dirty": func(repo *gittest.Repo, h *hostio.Fake) {
			repo.Commit(h.Worktree(), "src/routes.ts", "export const routes = [];\n", "fix the red check")
			repo.Dirty(h.Worktree())
		},
	} {
		e, _ := gatedCIEnv(t, act)
		h := e.Host.(*hostio.Fake)
		inner := h.AgentFn
		h.AgentFn = func(call int, run hostio.AgentRun) session.Outcome {
			inner(call, run)
			return session.Outcome{ExitCode: 1}
		}
		g := e.GatedCI(Target{Slug: "proj-1"})

		err := g.Fix(ci.FixInput{Logs: "FAIL src/routes.test.ts", LogAvailable: true})
		if err == nil || !strings.Contains(err.Error(), "exited 1") {
			t.Errorf("%s: err = %v, want the session's exit as the failure", name, err)
		}
		if runs := gateRuns(h); len(runs) != 0 || g.Accepted != 0 {
			t.Errorf("%s: gate runs = %v, Accepted = %d; want neither", name, runs, g.Accepted)
		}
	}
}
