package prompt

import (
	"slices"
	"strings"
	"testing"
)

// #494: twice in one implementation session the agent sent `pnpm run typecheck`
// and the slice's `git add && git commit` as two tool calls in one turn. They ran
// at the same time, the type check went red both times, and the commit had
// already landed: two "fix the previous commit" commits followed, and a red commit
// sat in the history for a bisect to stop on. The base system prompt says to batch
// independent calls, and a commit looks independent of the check it waits on.
// Every Stage that hands off a commit now says the commit waits for its gate's
// result, read in an earlier turn: gateBeforeCommitSteer is a commit steer, and
// TestEveryPromptBuilderCarriesTheEnvelopeSteers holds every committing builder
// to it (#528).
func TestGateBeforeCommitSteerSaysACommitWaitsForItsGate(t *testing.T) {
	for _, want := range []string{
		"never send the gate and that commit as parallel tool calls in the same turn",
		"the commit lands even when the gate goes red",
		"read its result, and commit in a later turn",
	} {
		if !strings.Contains(gateBeforeCommitSteer, want) {
			t.Errorf("gateBeforeCommitSteer missing %q", want)
		}
	}
	if !slices.Contains(commitSteers, gateBeforeCommitSteer) {
		t.Error("gateBeforeCommitSteer is not in commitSteers, so no committing Stage carries it")
	}
}

// The steer is trusted envelope prose, appended un-defanged like bashQuirkSteer,
// so it must carry no live `!`+backtick directive (BEH-709). It is also the
// harness's public API on every Consumer (ADR-0009), so it names no one
// Consumer's toolchain (BEH-641).
func TestGateBeforeCommitSteerIsCleanEnvelopeProse(t *testing.T) {
	if strings.Contains(gateBeforeCommitSteer, bangBacktick) {
		t.Errorf("gateBeforeCommitSteer contains a live %q directive opener", bangBacktick)
	}
	for _, tool := range []string{"pnpm", "make check", "go test", "tsc"} {
		if strings.Contains(gateBeforeCommitSteer, tool) {
			t.Errorf("gateBeforeCommitSteer names a Consumer toolchain command %q", tool)
		}
	}
}
