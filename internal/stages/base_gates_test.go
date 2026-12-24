package stages

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danoleary/agent-harness/internal/basegate"
	"github.com/danoleary/agent-harness/internal/config"
	"github.com/danoleary/agent-harness/internal/findings"
	"github.com/danoleary/agent-harness/internal/gittest"
	"github.com/danoleary/agent-harness/internal/hostio"
	"github.com/danoleary/agent-harness/internal/lease"
	"github.com/danoleary/agent-harness/internal/runlog"
	"github.com/danoleary/agent-harness/internal/session"
	"github.com/danoleary/agent-harness/internal/ticket"
)

// baseGateLabel is the container the base check runs the stageCfg "check" Gate in,
// and baseConfirmLabel the one its re-run over a red base runs it in (#189).
const (
	baseGateLabel    = baseGateStep + "-check"
	baseConfirmLabel = baseConfirmStep + "-check"
)

func gateRuns(h *hostio.Fake, label string) int {
	n := 0
	for _, s := range h.Shells {
		if s.Label == label {
			n++
		}
	}
	return n
}

// sharedCfg is stageCfg over a project path the hosts in one test share, so they
// read one another's base verdicts the way loop instances of one Consumer do.
func sharedCfg(t *testing.T) config.Config {
	cfg := stageCfg()
	cfg.ProjectPath = t.TempDir()
	return cfg
}

// redOnBase scripts every base-gate run red and every other shell run green: the
// state of #125, where main itself no longer passes a configured Gate.
func redOnBase(h *hostio.Fake) {
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, baseGateStep) {
			return session.Outcome{ExitCode: 1, StderrTail: "main_test.go:12: undefined: oldHelper"}
		}
		return session.Outcome{}
	}
}

// #125, replayed: two tickets are dispatched off the same base, whose test file no
// longer compiles after two concurrently merged PRs. Before, both sessions found
// the red Gate mid-session and each repaired it in its own branch, so the second
// PR to land conflicted with base. Now neither session launches: the first run
// gates the untouched base, holds its ticket and files one finding for it; the
// second reads that verdict for the same base SHA without gating again.
func TestImplementationHoldsEveryTicketOnARedBase(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)

	before := time.Now()
	first := hostio.NewFake(repo.Checkout(), ticket.Slug("#115"))
	redOnBase(first)
	firstRes := Implementation(first, cfg, stageLog(t, "#115"), Args{Identifier: "#115", Lease: lease.Held(first.Trk, "#115")})

	second := hostio.NewFake(repo.Checkout(), ticket.Slug("#116"))
	redOnBase(second)
	secondRes := Implementation(second, cfg, stageLog(t, "#116"), Args{Identifier: "#116", Lease: lease.Held(second.Trk, "#116")})

	for _, run := range []struct {
		key string
		h   *hostio.Fake
		res Result
	}{{"#115", first, firstRes}, {"#116", second, secondRes}} {
		if run.res.OK || run.res.Disposition != BaseRed {
			t.Errorf("%s: a red base must hold the ticket with the BaseRed disposition, got %+v", run.key, run.res)
		}
		if len(run.h.Agents) != 0 {
			t.Errorf("%s: no session may launch over a red base, got %v", run.key, labels(run.h.Agents))
		}
		if got := run.h.Trk.Released; len(got) != 1 || got[0] != run.key {
			t.Errorf("%s: released = %v, want the held ticket back in Todo", run.key, got)
		}
		if run.h.Worktree().Exists() || run.h.Worktree().BranchExists() {
			t.Errorf("%s: the empty worktree and branch must go, so the next attempt is cut from the new base", run.key)
		}
	}
	// The loop idles on the held base until main moves or the verdict expires
	// (#190), so both holds name the base and the first verdict's expiry: the
	// second read it, it did not restart the clock.
	base := repo.OnOrigin("main")
	if firstRes.HeldBase != base || secondRes.HeldBase != base {
		t.Errorf("held bases = %q / %q, want origin/main %q", firstRes.HeldBase, secondRes.HeldBase, base)
	}
	if until := firstRes.HeldUntil; until.Before(before.Add(basegate.RedRecheck)) || until.After(time.Now().Add(basegate.RedRecheck)) {
		t.Errorf("held until %v, want basegate.RedRecheck past the verdict", until)
	}
	if !secondRes.HeldUntil.Equal(firstRes.HeldUntil) {
		t.Errorf("second hold until %v, want the recorded verdict's expiry %v", secondRes.HeldUntil, firstRes.HeldUntil)
	}
	if got := gateRuns(first, baseGateLabel); got != 1 {
		t.Errorf("first run gated the base %d times, want once", got)
	}
	if got := gateRuns(first, baseConfirmLabel); got != 1 {
		t.Errorf("first run re-ran the red base gate %d times, want once to confirm it (#189)", got)
	}
	if got := gateRuns(second, baseGateLabel) + gateRuns(second, baseConfirmLabel); got != 0 {
		t.Errorf("second run gated the same base %d times, want 0 — the verdict is keyed by base SHA and shared", got)
	}
	if len(first.Filed) != 1 || len(second.Filed) != 0 {
		t.Errorf("filed = %v / %v, want one finding for the red base, from the run that gated it", first.Filed, second.Filed)
	}
}

// A green base is gated once, and every later ticket cut from it goes straight to
// its session.
func TestImplementationGatesAGreenBaseOnce(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)

	for i, key := range []string{"PROJ-10", "PROJ-11"} {
		h := hostio.NewFake(repo.Checkout(), ticket.Slug(key))
		h.AgentFn = commitsHandoff(h, repo)
		res := Implementation(h, cfg, stageLog(t, key), Args{Identifier: key})
		if !res.OK {
			t.Fatalf("%s: a green base must dispatch, got %+v", key, res)
		}
		want := 1
		if i > 0 {
			want = 0
		}
		if got := gateRuns(h, baseGateLabel); got != want {
			t.Errorf("%s: gated the base %d times, want %d", key, got, want)
		}
		if len(h.Agents) != 1 {
			t.Errorf("%s: agent runs = %v, want the /tdd session", key, labels(h.Agents))
		}
	}
}

// The hold lasts only as long as the base it was recorded for: once main moves
// (a repair merges), the next ticket gates the new base and dispatches.
func TestImplementationDispatchesOnceMainMovesPastARedBase(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)

	held := hostio.NewFake(repo.Checkout(), ticket.Slug("PROJ-20"))
	redOnBase(held)
	if res := Implementation(held, cfg, stageLog(t, "PROJ-20"), Args{Identifier: "PROJ-20"}); res.Disposition != BaseRed {
		t.Fatalf("want the ticket held on the red base, got %+v", res)
	}

	repo.Merge("main_test.go", "package main\n", "Repair the test file main no longer compiles")

	h := hostio.NewFake(repo.Checkout(), ticket.Slug("PROJ-20"))
	h.AgentFn = commitsHandoff(h, repo)
	res := Implementation(h, cfg, stageLog(t, "PROJ-20"), Args{Identifier: "PROJ-20"})
	if !res.OK {
		t.Fatalf("a repaired main must dispatch the held ticket, got %+v", res)
	}
	if got := gateRuns(h, baseGateLabel); got != 1 {
		t.Errorf("gated the new base %d times, want once", got)
	}
}

// #278, replayed: a base-repair ticket (it carries the base-gates-red finding key)
// waited in the queue while another PR turned main green. Before, the stage did
// not gate the base for it, so the implementation and review sessions each spent
// their first turns finding out by hand that the base was already green. Now the
// stage gates the base anyway, and on a green one still launches the session, but
// tells it the base gates pass at that SHA, so it only adds what the ticket asks
// for beyond the repair.
func TestImplementationTellsABaseRepairSessionTheBaseIsGreen(t *testing.T) {
	h, repo := fresh(t, "#278")
	h.Trk.Ticket.Description = "main fails its gates.\n\n" + findings.KeyMarker(basegate.FindingKey)
	h.AgentFn = commitsHandoff(h, repo)
	log := stageLog(t, "#278")

	res := Implementation(h, sharedCfg(t), log, Args{Identifier: "#278"})

	if !res.OK || res.Disposition == BaseRed {
		t.Fatalf("a base-repair ticket on a green base must dispatch, got %+v", res)
	}
	if got := gateRuns(h, baseGateLabel); got != 1 {
		t.Errorf("gated the base %d times, want once", got)
	}
	if len(h.Agents) != 1 {
		t.Fatalf("agent runs = %v, want the /tdd session", labels(h.Agents))
	}
	base := repo.OnOrigin("main")
	if p := h.Agents[0].Prompt; !strings.Contains(p, "base gates are green at `"+base+"`") {
		t.Errorf("the session's envelope must say the base gates are green at %s; got:\n%s", base, p)
	}
	if said := narration(t, log); !strings.Contains(said, "already green") {
		t.Errorf("run.jsonl should say the base the ticket repairs is already green; got %s", said)
	}
}

// A base-repair ticket on a base that is still red is the work that turns main
// green, so it is gated but not held: its session launches as before, with no
// green-base line, and no second base-gates-red finding is filed for it.
func TestImplementationDispatchesABaseRepairOnARedBase(t *testing.T) {
	h, repo := fresh(t, "PROJ-31")
	h.Trk.Ticket.Description = "main fails its gates.\n\n" + findings.KeyMarker(basegate.FindingKey)
	redOnBase(h)
	h.AgentFn = commitsHandoff(h, repo)

	log := stageLog(t, "PROJ-31")
	res := Implementation(h, sharedCfg(t), log, Args{Identifier: "PROJ-31"})

	if !res.OK || res.Disposition == BaseRed {
		t.Fatalf("a base-repair ticket on a red base must dispatch, got %+v", res)
	}
	if got := gateRuns(h, baseGateLabel); got != 1 {
		t.Errorf("gated the base %d times, want once", got)
	}
	if len(h.Agents) != 1 {
		t.Fatalf("agent runs = %v, want the /tdd session", labels(h.Agents))
	}
	if p := h.Agents[0].Prompt; strings.Contains(p, "base gates are green") {
		t.Errorf("a red base must not be called green in the envelope; got:\n%s", p)
	}
	dropbox, _ := os.ReadFile(filepath.Join(runlog.FindingsDir(log.Dir, implementationSession), "out.json"))
	if strings.Contains(string(dropbox), basegate.FindingKey) {
		t.Errorf("findings dropbox = %s, want no %s finding: the repair ticket is the red base's finding", dropbox, basegate.FindingKey)
	}
}

// The ways past the hold: --force, and a resumed branch that already carries
// commits (its base is not untouched).
func TestImplementationSkipsTheBaseCheck(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *hostio.Fake, repo *gittest.Repo, args *Args)
	}{
		{"force", func(_ *hostio.Fake, _ *gittest.Repo, args *Args) { args.Force = true }},
		{"resumed branch", func(h *hostio.Fake, repo *gittest.Repo, _ *Args) {
			repo.Handoff(ticket.Slug("PROJ-30"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, repo := fresh(t, "PROJ-30")
			redOnBase(h)
			h.AgentFn = commitsHandoff(h, repo)
			args := Args{Identifier: "PROJ-30"}
			tc.setup(h, repo, &args)

			res := Implementation(h, sharedCfg(t), stageLog(t, "PROJ-30"), args)

			if res.Disposition == BaseRed || len(h.Agents) != 1 {
				t.Errorf("want the session launched without a base check, got %+v, agents %v", res, labels(h.Agents))
			}
			if got := gateRuns(h, baseGateLabel); got != 0 {
				t.Errorf("gated the base %d times, want 0", got)
			}
		})
	}
}

// #176: a red base gate's narration carries its step log's tail and path, not just
// the stderr tail, which for a guard that reports on stdout is only make's summary.
func TestImplementationRedBaseNarratesTheStepLogTailAndPath(t *testing.T) {
	repo := gittest.New(t)
	h := hostio.NewFake(repo.Checkout(), ticket.Slug("PROJ-30"))
	log := stageLog(t, "PROJ-30")
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, baseGateStep) {
			_ = os.WriteFile(filepath.Join(log.Dir, run.Label+".log"), []byte("check-exec: raw exec.Command(\"gh\") in internal/ci/watch.go:88\n"), 0o644)
			return session.Outcome{ExitCode: 2, StderrTail: "make: *** [Makefile:30: check-exec] Error 1"}
		}
		return session.Outcome{}
	}

	if res := Implementation(h, sharedCfg(t), log, Args{Identifier: "PROJ-30"}); res.Disposition != BaseRed {
		t.Fatalf("want the ticket held on the red base, got %+v", res)
	}

	said := narration(t, log)
	for _, want := range []string{
		`raw exec.Command(\"gh\") in internal/ci/watch.go:88`,
		"make: *** [Makefile:30: check-exec] Error 1",
		filepath.Join(log.Dir, baseConfirmLabel+".log"),
	} {
		if !strings.Contains(said, want) {
			t.Errorf("run.jsonl should carry %q; got %s", want, said)
		}
	}
	if len(h.Filed) != 1 {
		t.Fatalf("filed = %v, want the red-base finding", h.Filed)
	}
}

// #189, replayed: a flaky gate step went red once on an untouched, green base.
// Before, that one red run was the base's verdict: the ticket was held, a
// base-gates-red finding was filed, and every ticket on the base waited out
// basegate.RedRecheck until the same SHA was gated again and passed. Now the red is
// re-run once before it counts; the re-run passes, so the base is recorded green,
// the ticket dispatches, nothing is filed, and the next ticket trusts the green.
func TestImplementationDispatchesWhenARedBaseGateFlakes(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)

	h := hostio.NewFake(repo.Checkout(), ticket.Slug("#187"))
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		if run.Label == baseGateLabel {
			return session.Outcome{ExitCode: 2, StderrTail: "--- FAIL: TestSlotWaitNarration (0.21s)"}
		}
		return session.Outcome{}
	}
	h.AgentFn = commitsHandoff(h, repo)
	log := stageLog(t, "#187")
	res := Implementation(h, cfg, log, Args{Identifier: "#187"})

	if !res.OK || res.Disposition == BaseRed {
		t.Fatalf("a base gate that passes its re-run must dispatch, got %+v", res)
	}
	if len(h.Agents) != 1 {
		t.Errorf("agent runs = %v, want the /tdd session", labels(h.Agents))
	}
	if got := gateRuns(h, baseConfirmLabel); got != 1 {
		t.Errorf("re-ran the red base gate %d times, want once", got)
	}
	// The session files its own dropbox after it runs; a flake must add nothing to it.
	dropbox, _ := os.ReadFile(filepath.Join(runlog.FindingsDir(log.Dir, implementationSession), "out.json"))
	if strings.Contains(string(dropbox), basegate.FindingKey) {
		t.Errorf("findings dropbox = %s, want no %s finding for a flake", dropbox, basegate.FindingKey)
	}
	if said := narration(t, log); !strings.Contains(said, "flaked") {
		t.Errorf("run.jsonl should say the base gate flaked; got %s", said)
	}

	next := hostio.NewFake(repo.Checkout(), ticket.Slug("#188"))
	redOnBase(next)
	next.AgentFn = commitsHandoff(next, repo)
	if res := Implementation(next, cfg, stageLog(t, "#188"), Args{Identifier: "#188"}); !res.OK {
		t.Fatalf("the next ticket must trust the base's green verdict, got %+v", res)
	}
	if got := gateRuns(next, baseGateLabel) + gateRuns(next, baseConfirmLabel); got != 0 {
		t.Errorf("next ticket gated the base %d times, want 0 — the flake's re-run recorded it green", got)
	}
}

// A re-run that fails environmentally confirms nothing: the base records no
// verdict, the ticket dispatches, and the next ticket gates the base afresh.
func TestImplementationDispatchesWhenARedBaseGateReRunFailsEnvironmentally(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)

	h := hostio.NewFake(repo.Checkout(), ticket.Slug("PROJ-40"))
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		switch run.Label {
		case baseGateLabel:
			return session.Outcome{ExitCode: 1}
		case baseConfirmLabel:
			return session.Outcome{ExitCode: 137}
		}
		return session.Outcome{}
	}
	h.AgentFn = commitsHandoff(h, repo)
	if res := Implementation(h, cfg, stageLog(t, "PROJ-40"), Args{Identifier: "PROJ-40"}); !res.OK || res.Disposition == BaseRed {
		t.Fatalf("an unconfirmed red must dispatch, got %+v", res)
	}

	if recorded, _ := os.ReadDir(config.BaseVerdictsDir(cfg.ProjectPath)); len(recorded) != 0 {
		t.Errorf("recorded %d base verdicts, want none for an unconfirmed red", len(recorded))
	}
}

// corepackStreamRed is the #470 base gate's log: Corepack's download of the pnpm
// the project pins ended short on its HTTP/2 stream, undici's error went
// unhandled, and the gate exited 1 before the project's tool ran.
const corepackStreamRed = `! Corepack is about to download https://registry.npmjs.org/pnpm/-/pnpm-10.18.3.tgz
node:events:497
      throw er; // Unhandled 'error' event
      ^

ResponseContentLengthMismatchError: Response body length does not match content-length header
    at ClientHttp2Stream.<anonymous> (/usr/local/lib/node_modules/corepack/dist/lib/corepack.cjs:6304:19)
    at endReadableNT (node:internal/streams/readable:1698:12)
Emitted 'error' event on BodyReadable instance at:
    at emitErrorNT (node:internal/streams/destroy:170:8) {
  code: 'UND_ERR_RES_CONTENT_LENGTH_MISMATCH'
}

Node.js v26.0.0
`

// #470, replayed: one base gate's Corepack download of pnpm died mid-stream on a
// green base. Before, the gate was logged red as a test failure, the whole gate
// set was re-run, and the base was recorded as flaked. Now the download failure
// re-runs just that gate, whose green is the base's: no confirming re-run of the
// gates, no flake, no test failure.
func TestImplementationRerunsOnlyTheGateWhoseCorepackDownloadFailed(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)
	h := hostio.NewFake(repo.Checkout(), ticket.Slug("#470"))
	log := stageLog(t, "#470")
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		if run.Label == baseGateLabel {
			_ = os.WriteFile(filepath.Join(log.Dir, run.Label+".log"), []byte(corepackStreamRed), 0o644)
			return session.Outcome{ExitCode: 1}
		}
		return session.Outcome{}
	}
	h.AgentFn = commitsHandoff(h, repo)

	if res := Implementation(h, cfg, log, Args{Identifier: "#470"}); !res.OK || res.Disposition == BaseRed {
		t.Fatalf("a green base whose download failed once must dispatch, got %+v", res)
	}
	if got := gateRuns(h, baseGateLabel+"-rerun"); got != 1 {
		t.Errorf("re-ran the gate %d times, want once", got)
	}
	if got := gateRuns(h, baseConfirmLabel); got != 0 {
		t.Errorf("re-ran the whole gate set %d times, want none", got)
	}
	said := narration(t, log)
	for _, not := range []string{"flaked", "test failure"} {
		if strings.Contains(said, not) {
			t.Errorf("run.jsonl should not say %q; got %s", not, said)
		}
	}
	if !strings.Contains(said, "passes its gates") {
		t.Errorf("run.jsonl should record the base green; got %s", said)
	}
}

// A base whose Corepack download fails on every run was never gated: the ticket
// dispatches and no verdict is recorded, so a green base is not held as red.
func TestImplementationDispatchesWhenTheBaseCannotBootstrapItsPackageManager(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)
	h := hostio.NewFake(repo.Checkout(), ticket.Slug("#471"))
	log := stageLog(t, "#471")
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		if strings.HasPrefix(run.Label, baseGateStep) {
			_ = os.WriteFile(filepath.Join(log.Dir, run.Label+".log"), []byte(corepackStreamRed), 0o644)
			return session.Outcome{ExitCode: 1}
		}
		return session.Outcome{}
	}
	h.AgentFn = commitsHandoff(h, repo)

	if res := Implementation(h, cfg, log, Args{Identifier: "#471"}); !res.OK || res.Disposition == BaseRed {
		t.Fatalf("a base that was never gated must dispatch, got %+v", res)
	}
	if got := gateRuns(h, baseConfirmLabel); got != 0 {
		t.Errorf("re-ran the whole gate set %d times, want none: a download failure says nothing about the base", got)
	}
	if recorded, _ := os.ReadDir(config.BaseVerdictsDir(cfg.ProjectPath)); len(recorded) != 0 {
		t.Errorf("recorded %d base verdicts, want none for a base never gated", len(recorded))
	}
	if len(h.Filed) != 0 {
		t.Errorf("filed = %v, want nothing", h.Filed)
	}
}

// #509: a base gate whose command is gone (exit 127) or whose container docker
// never started (exit 125) never ran: it is not re-run to confirm a red base, no
// verdict is recorded, nothing is filed, and the ticket dispatches.
func TestImplementationDispatchesOverABaseGateThatNeverRan(t *testing.T) {
	for name, out := range map[string]session.Outcome{
		"command not found":      {ExitCode: 127, StderrTail: "bash: line 1: scripts/check-storybook.sh: No such file or directory"},
		"docker could not start": {ExitCode: 125, DockerReason: "Unable to find image 'proj:latest' locally"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			cfg := sharedCfg(t)
			h := hostio.NewFake(repo.Checkout(), ticket.Slug("#509"))
			log := stageLog(t, "#509")
			h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
				if strings.HasPrefix(run.Label, baseGateStep) {
					return out
				}
				return session.Outcome{}
			}
			h.AgentFn = commitsHandoff(h, repo)

			if res := Implementation(h, cfg, log, Args{Identifier: "#509"}); !res.OK || res.Disposition == BaseRed {
				t.Fatalf("a base gate that never ran must dispatch, got %+v", res)
			}
			if got := gateRuns(h, baseConfirmLabel); got != 0 {
				t.Errorf("re-ran the gate set %d times to confirm a red base, want none", got)
			}
			if recorded, _ := os.ReadDir(config.BaseVerdictsDir(cfg.ProjectPath)); len(recorded) != 0 {
				t.Errorf("recorded %d base verdicts, want none for a base never gated", len(recorded))
			}
			if len(h.Filed) != 0 {
				t.Errorf("filed = %v, want nothing", h.Filed)
			}
			if said := narration(t, log); strings.Contains(said, "): test failure") || !strings.Contains(said, "— that says nothing about the base; dispatching (#509)") {
				t.Errorf("run.jsonl should say the gate never ran, not a test failure; got %s", said)
			}
		})
	}
}

// herdGates is #497's Consumer: a lint gate that checks the whole tree, and
// unit and Storybook gates that run only what the diff against origin/main
// reaches.
func herdGates() []config.Gate {
	return []config.Gate{
		{Name: "lint", Command: "pnpm lint"},
		{Name: "test-unit", Command: "pnpm test-gate --changed origin/main"},
		{Name: "test-storybook", Command: "pnpm storybook-gate --changed origin/main"},
	}
}

// changedScopeOnBase is #497's shell: a gate run with `--changed origin/main`
// over the untouched base, where that diff is empty, prints that nothing reaches
// the diff and exits 0. storyRed is the story main is red in; a run whose
// command names it fails.
func changedScopeOnBase(log *runlog.Logger, storyRed string) func(int, hostio.ShellRun) session.Outcome {
	return func(_ int, run hostio.ShellRun) session.Outcome {
		if strings.Contains(run.Command, "--changed origin/main") {
			_ = os.WriteFile(filepath.Join(log.Dir, run.Label+".log"), []byte("no test reaches the diff; 0 tests ran\n"), 0o644)
			return session.Outcome{}
		}
		if storyRed != "" && strings.Contains(run.Command, storyRed) {
			return session.Outcome{ExitCode: 1, StderrTail: "FAIL " + storyRed}
		}
		return session.Outcome{}
	}
}

// #497, replayed: the base gate ran herd's two changed-scope gates over the
// untouched base, where the diff against origin/main is empty. Each ran 0
// tests, exited 0 and was recorded as a pass, and the run said "base passes its
// gates" though neither checked anything. Now, with no base_command to run them
// over, they are not run on the base: the log says each was skipped as vacuous
// on base, and the green line names them as unchecked.
func TestTheBaseGateSkipsAChangedScopeGateAsVacuousOnBase(t *testing.T) {
	h, repo := fresh(t, "#497")
	h.AgentFn = commitsHandoff(h, repo)
	cfg := sharedCfg(t)
	cfg.Gates = herdGates()
	log := stageLog(t, "#497")
	h.ShellFn = changedScopeOnBase(log, "")

	res := Implementation(h, cfg, log, Args{Identifier: "#497"})

	if !res.OK {
		t.Fatalf("a base whose whole-tree gate passes must dispatch, got %+v", res)
	}
	if got := gateRuns(h, baseGateStep+"-lint"); got != 1 {
		t.Errorf("gated lint on the base %d times, want once", got)
	}
	for _, g := range []string{"test-unit", "test-storybook"} {
		if got := gateRuns(h, baseGateStep+"-"+g); got != 0 {
			t.Errorf("ran changed-scope gate %q on the base %d times, want 0: it selects nothing there", g, got)
		}
	}
	said := narration(t, log)
	for _, want := range []string{
		`base gate \"test-unit\" skipped: vacuous on base`,
		`base gate \"test-storybook\" skipped: vacuous on base`,
		"passes its gates it could check — not checked on it: test-unit, test-storybook",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("run.jsonl must say %q; got %s", want, said)
		}
	}
}

// The other fix #497 asks for: a changed-scope gate with a base_command runs it
// on the base over the paths main changed since the last base the loop gated
// green, so its diff covers the commits that landed since. The first base has
// none to diff from, so the gate is vacuous there; then a PR lands that breaks
// a story, and the next base runs that story, finds it red and holds the ticket.
func TestTheBaseGateRunsABaseCommandOverWhatMainChangedSinceTheLastGreenBase(t *testing.T) {
	repo := gittest.New(t)
	cfg := sharedCfg(t)
	cfg.Gates = herdGates()
	cfg.Gates[2].BaseCommand = "pnpm storybook-gate --files {paths}"

	first := hostio.NewFake(repo.Checkout(), ticket.Slug("#497"))
	first.AgentFn = commitsHandoff(first, repo)
	firstLog := stageLog(t, "#497")
	first.ShellFn = changedScopeOnBase(firstLog, "web/Board.stories.tsx")
	if res := Implementation(first, cfg, firstLog, Args{Identifier: "#497"}); !res.OK {
		t.Fatalf("the first base must dispatch, got %+v", res)
	}
	if got := gateRuns(first, baseGateStep+"-test-storybook"); got != 0 {
		t.Errorf("ran the storybook gate on the first base %d times, want 0: no earlier green base to diff from", got)
	}
	if said := narration(t, firstLog); !strings.Contains(said, `base gate \"test-storybook\" skipped: vacuous on base`) {
		t.Errorf("run.jsonl must call the storybook gate vacuous on the first base; got %s", said)
	}

	repo.Merge("web/Board.stories.tsx", "export default {}\n", "Break a story")

	second := hostio.NewFake(repo.Checkout(), ticket.Slug("#498"))
	second.AgentFn = commitsHandoff(second, repo)
	secondLog := stageLog(t, "#498")
	second.ShellFn = changedScopeOnBase(secondLog, "web/Board.stories.tsx")
	res := Implementation(second, cfg, secondLog, Args{Identifier: "#498"})

	if res.OK || res.Disposition != BaseRed {
		t.Fatalf("a main red in a story must hold the ticket at the base gate, got %+v", res)
	}
	var story string
	for _, s := range second.Shells {
		if s.Label == baseGateStep+"-test-storybook" {
			story = s.Command
		}
	}
	if want := "pnpm storybook-gate --files 'web/Board.stories.tsx'"; story != want {
		t.Errorf("base storybook command = %q, want %q", story, want)
	}
	if got := gateRuns(second, baseGateStep+"-test-unit"); got != 0 {
		t.Errorf("ran the unit gate, which has no base_command, on the base %d times, want 0", got)
	}
}

// A gate can be changed-scope behind a wrapper the harness cannot see through
// (`make test-changed`). When its base run passes but its log says it ran zero
// tests, the run says that gate was vacuous on the base, not that it passed.
func TestTheBaseGateCallsAGateThatRanNoTestsVacuous(t *testing.T) {
	h, repo := fresh(t, "#497")
	h.AgentFn = commitsHandoff(h, repo)
	cfg := sharedCfg(t)
	cfg.Gates = []config.Gate{{Name: "lint", Command: "pnpm lint"}, {Name: "unit", Command: "make test-changed"}}
	log := stageLog(t, "#497")
	h.ShellFn = func(_ int, run hostio.ShellRun) session.Outcome {
		if strings.Contains(run.Command, "test-changed") {
			_ = os.WriteFile(filepath.Join(log.Dir, run.Label+".log"), []byte("Ran 0 tests in 0.000s\n\nOK\n"), 0o644)
		}
		return session.Outcome{}
	}

	if res := Implementation(h, cfg, log, Args{Identifier: "#497"}); !res.OK {
		t.Fatalf("want the ticket dispatched, got %+v", res)
	}
	said := narration(t, log)
	for _, want := range []string{
		`base gate \"unit\" ran no tests on the base: vacuous on base, not passed`,
		"not checked on it: unit",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("run.jsonl must say %q; got %s", want, said)
		}
	}
}
