package fix

import (
	"reflect"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/ci"
	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/sandbox"
	"github.com/danoleary/agent-harness/internal/session"
)

// branchImageFailed is #507's worktree command: the branch modified the sandbox
// Dockerfile, its image failed to build, so the Runner launched nothing and
// answered exit 125 with the build's error.
var branchImageFailed = session.Outcome{
	ExitCode:     sandbox.ExitCannotStart,
	ImageFailed:  true,
	DockerReason: "branch modifies the sandbox Dockerfile (.agent-harness/Dockerfile) and its image herd-agent-harness:branch-3c1f0a9e2b7d could not be prepared, so its prep and gates cannot run in the image they would ship: sandbox image \"herd-agent-harness:branch-3c1f0a9e2b7d\" missing and the build failed (exit status 1)",
	StderrTail:   "branch modifies the sandbox Dockerfile (.agent-harness/Dockerfile) and its image herd-agent-harness:branch-3c1f0a9e2b7d could not be prepared",
}

// dockerCouldNotStart is a gate whose container docker never started: the image
// the gate names is not on the host.
var dockerCouldNotStart = session.Outcome{
	ExitCode:     sandbox.ExitCannotStart,
	DockerReason: "Unable to find image 'herd-agent-harness:branch-3c1f0a9e2b7d' locally",
	StderrTail:   "docker: Error response from daemon: pull access denied for herd-agent-harness, repository does not exist",
}

// gateScriptGone is #509's gate: main removed the gate and deleted its script, so
// the shell could not find the command it was handed.
var gateScriptGone = session.Outcome{
	ExitCode:   127,
	StderrTail: "bash: line 1: scripts/check-storybook.sh: No such file or directory",
}

// #507, replayed: the CI-fix session committed a fix, and the host gate over it
// exited 125 because the container never started. That is no verdict on the fix:
// the watch is told the gate could not start, not that a test failed, the gate is
// not re-run for an infra signature, and the fix stays committed on the branch.
func TestACIFixWhoseGateCouldNotStartIsRefusedAsInfraNotATestFailure(t *testing.T) {
	for name, out := range map[string]session.Outcome{"branch image failed": branchImageFailed, "docker could not start": dockerCouldNotStart, "command not found": gateScriptGone} {
		t.Run(name, func(t *testing.T) {
			e, repo := gatedCIEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
				repo.Commit(h.Worktree(), "web/package.json", "{\"packageManager\": \"pnpm@10.4.1\"}\n", "pin pnpm 10 for the CI image")
			})
			h := e.Host.(*hostio.Fake)
			h.ShellFn = func(int, hostio.ShellRun) session.Outcome { return out }
			g := e.GatedCI(Target{Slug: "proj-1"})

			err := g.Fix(ci.FixInput{Logs: "ERR_PNPM_BAD_PM_VERSION", LogAvailable: true})

			if err == nil || g.Accepted != 0 {
				t.Fatalf("err = %v, Accepted = %d; a gate that never ran authorises no push", err, g.Accepted)
			}
			for _, want := range []string{"could not", "not a test failure", "stays committed"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want it to say %q", err, want)
				}
			}
			if strings.Contains(err.Error(), " is red ") {
				t.Errorf("err = %q reads as a red gate", err)
			}
			if runs := gateRuns(h); !reflect.DeepEqual(runs, []string{"gate-cifix1-check"}) {
				t.Errorf("gate runs = %v, want the one run that could not start, no re-run", runs)
			}
			if log := runLog(t, e); strings.Contains(log, "test failure (#312)") {
				t.Errorf("run.jsonl classifies the gate as a test failure:\n%s", log)
			}
			if got := repo.Subject(h.Worktree()); got != "pin pnpm 10 for the CI image" {
				t.Errorf("HEAD is %q, want the session's fix kept", got)
			}
		})
	}
}

// A gate that never ran is environmental: its red says nothing of the tree, so a
// base gated with it records no red base (#509), and it is named for what it is.
func TestAGateThatNeverRanIsEnvironmentalAndSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		out  session.Outcome
		want string
	}{
		"exit 125":       {dockerCouldNotStart, "could not start"},
		"no image":       {branchImageFailed, "branch sandbox image"},
		"exit 127":       {gateScriptGone, "gate command not found"},
		"exit 126":       {session.Outcome{ExitCode: 126, StderrTail: "bash: line 1: ./check.sh: Permission denied"}, "could not be executed"},
		"a red gate":     {session.Outcome{ExitCode: 1, StderrTail: "FAIL TestThing"}, ""},
		"a red via make": {session.Outcome{ExitCode: 2, StderrTail: "make: *** [check] Error 1"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := gatedCIEnv(t, func(*gittest.Repo, *hostio.Fake) {})
			e.Host.(*hostio.Fake).ShellFn = func(int, hostio.ShellRun) session.Outcome { return tc.out }

			res := e.Gates("gate")

			if res.Green() {
				t.Fatal("a non-zero gate is not green")
			}
			if got := res.NeverRan(); got != (tc.want != "") {
				t.Errorf("NeverRan() = %v, want %v", got, tc.want != "")
			}
			if got := res.Environmental(); got != (tc.want != "") {
				t.Errorf("Environmental() = %v, want %v", got, tc.want != "")
			}
			if tc.want != "" && !strings.Contains(res.Infra, tc.want) {
				t.Errorf("Infra = %q, want it to say %q", res.Infra, tc.want)
			}
		})
	}
}

// #509: a re-gate whose gate command is gone is held as infra, as a gate killed
// twice is (#472): nothing is pushed, but the branch is not blamed, and the base
// is not gated to confirm a red it cannot show.
func TestAReGateWhoseCommandIsGoneIsInfraNotTheBranchsRed(t *testing.T) {
	e, h := redBaseEnv(t, func(hostio.ShellRun) session.Outcome { return gateScriptGone })

	res := e.ResolveConflict(Conflict{Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if res.OK || !res.Resolved || res.BaseRed != nil {
		t.Fatalf("want a resolved conflict held over a gate that never ran, got %+v", res)
	}
	if !strings.Contains(res.Reason, "gate command not found") || !strings.Contains(res.Reason, "not a test failure") {
		t.Errorf("Reason = %q, want the missing command named as infra", res.Reason)
	}
	for _, s := range h.Shells {
		if strings.HasPrefix(s.Label, "basegate") {
			t.Errorf("gated the base over a gate that never ran (%s)", s.Label)
		}
	}
}

// consumerConfig is a config.toml whose gates are gates, each a name whose
// command is `make <name>`.
func consumerConfig(gates ...string) string {
	s := "image = \"consumer:latest\"\nbranch_prefix = \"feat\"\n\n[tracker]\nkind = \"github\"\nrepo = \"acme/consumer\"\nready_label = \"ready\"\nblocked_label = \"blocked\"\n"
	for _, g := range gates {
		s += "\n[[gates]]\nname = \"" + g + "\"\ncommand = \"make " + g + "\"\n"
	}
	return s
}

// #509, replayed: the run loaded its gates — check and storybook — before the
// pre-push rebase moved the branch onto a main that removed the storybook gate
// and deleted its script. The re-gate runs the list origin/main has now, so the
// removed gate never runs and cannot exit 127 against the push.
func TestAReGateAfterARebaseRunsTheGatesOriginMainHasNow(t *testing.T) {
	e, repo := conflictEnv(t, func(repo *gittest.Repo, h *hostio.Fake) { repo.Resolve(h.Worktree()) })
	repo.Merge(".agent-harness/config.toml", consumerConfig("check", "storybook"), "declare the gates")
	e.Cfg.ProjectPath = repo.Dir
	e.Cfg.Gates = []config.Gate{{Name: "check", Command: "make check"}, {Name: "storybook", Command: "scripts/check-storybook.sh"}}
	repo.Merge(".agent-harness/config.toml", consumerConfig("check"), "retire the storybook gate")
	repo.Conflict("proj-1")
	if err := e.Host.FetchMain(); err != nil {
		t.Fatal(err)
	}
	h := e.Host.(*hostio.Fake)
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if strings.HasSuffix(s.Label, "-storybook") {
			return gateScriptGone
		}
		return session.Outcome{}
	}

	res := e.ResolveConflict(Conflict{Regate: func(e Env) GateResult { return e.Gates("gate") }})

	if !res.OK {
		t.Fatalf("a re-gate green on origin/main's gates is clear to push, got %+v", res)
	}
	if runs := gateRuns(h); !reflect.DeepEqual(runs, []string{"gate-check"}) {
		t.Errorf("gate runs = %v, want origin/main's list: check alone", runs)
	}
	if log := runLog(t, e); !strings.Contains(log, `\"storybook\"`) || !strings.Contains(log, "no longer declares") {
		t.Errorf("run.jsonl does not say the storybook gate was dropped:\n%s", log)
	}
}

// #507: a branch whose own sandbox image failed to build stops at provisioning,
// before any session, so no session runs in the checkout image to be gated in an
// image that does not exist.
func TestProvisionStopsWhenTheBranchImageFailedToBuild(t *testing.T) {
	e, _ := conflictEnv(t, func(*gittest.Repo, *hostio.Fake) {})
	e.Cfg.PostCreate = "pnpm install --frozen-lockfile --offline"
	e.Host.(*hostio.Fake).ShellFn = func(int, hostio.ShellRun) session.Outcome { return branchImageFailed }

	if p := e.Provision(); p.OK {
		t.Fatalf("Provision() = %+v, want a stop", p)
	}
	if log := runLog(t, e); !strings.Contains(log, "branch sandbox image build failed") || !strings.Contains(log, "herd-agent-harness:branch-3c1f0a9e2b7d") {
		t.Errorf("run.jsonl does not name the failed branch image build:\n%s", log)
	}
}

// A post_create that ran and failed still only warns, but Provision reports its
// exit, for the session's prompt to say the dependencies are not installed.
func TestProvisionReportsAFailedPostCreate(t *testing.T) {
	e, _ := conflictEnv(t, func(*gittest.Repo, *hostio.Fake) {})
	e.Cfg.PostCreate = "pnpm install --frozen-lockfile --offline"
	e.Host.(*hostio.Fake).ShellFn = func(int, hostio.ShellRun) session.Outcome {
		return session.Outcome{ExitCode: 1, StderrTail: "ERR_PNPM_NO_OFFLINE_META  Failed to resolve pnpm@10.4.1 in package mirror"}
	}

	p := e.Provision()

	if !p.OK || p.Failed != 1 {
		t.Errorf("Provision() = %+v, want OK with post_create's exit 1", p)
	}
}

// The failed post_create reaches the fix session's prompt.
func TestACIFixSessionIsToldPostCreateFailed(t *testing.T) {
	for _, failed := range []int{0, 1} {
		e, _ := conflictEnv(t, func(*gittest.Repo, *hostio.Fake) {})
		e.Cfg.PostCreate = "pnpm install --frozen-lockfile --offline"
		h := e.Host.(*hostio.Fake)

		if err := e.CI(Target{Slug: "proj-1", PostCreateFailed: failed})(ci.FixInput{Logs: "FAIL", LogAvailable: true}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(h.Agents[0].Prompt, "dependencies are not installed"); got != (failed != 0) {
			t.Errorf("post_create exit %d: prompt says the dependencies are not installed = %v", failed, got)
		}
	}
}

// #509: a CI fix's merge gate gates the fix merged with origin/main, whose config
// is the merge's, so it runs origin/main's gates: a gate main removed is not run
// over the merge, where its script is gone.
func TestACIFixsMergeGateRunsTheGatesOriginMainHasNow(t *testing.T) {
	e, repo := gatedCIEnv(t, func(repo *gittest.Repo, h *hostio.Fake) {
		repo.Commit(h.Worktree(), "fix.go", "package fix\n", "fix the flake")
	})
	e.Cfg.ProjectPath = repo.Dir
	e.Cfg.Gates = []config.Gate{{Name: "check", Command: "make check"}, {Name: "storybook", Command: "scripts/check-storybook.sh"}}
	repo.Merge(".agent-harness/config.toml", consumerConfig("check"), "retire the storybook gate")
	h := e.Host.(*hostio.Fake)
	h.ShellFn = func(_ int, s hostio.ShellRun) session.Outcome {
		if s.Label == "gate-cifix1-merge-storybook" {
			return gateScriptGone
		}
		return session.Outcome{}
	}

	if err := e.GatedCI(Target{Slug: "proj-1"}).Fix(ci.FixInput{Logs: "FAIL TestFlaky", LogAvailable: true}); err != nil {
		t.Fatalf("a fix green on the branch and on origin/main's gates merged is accepted, got %v", err)
	}
	if runs := gateRuns(h); !reflect.DeepEqual(runs, []string{"gate-cifix1-check", "gate-cifix1-storybook", "gate-cifix1-merge-check"}) {
		t.Errorf("gate runs = %v, want the run's gates on the branch, origin/main's merged", runs)
	}
}
