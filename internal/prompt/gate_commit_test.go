package prompt

import (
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
// result, read in an earlier turn.
func TestEveryCommittingStageSaysACommitWaitsForItsGate(t *testing.T) {
	bodies := map[Stage]string{Implement: "implement", Review: "review"}
	cases := []struct {
		name string
		st   Stage
		c    Context
	}{
		{"implement fresh", Implement, Context{Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, Resume: Fresh}},
		{"implement resumed branch", Implement, Context{Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, Resume: ResumedBranch}},
		{"implement after refusal", Implement, Context{Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, Resume: AfterRefusal}},
		{"review", Review, Context{Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree}},
		{"ci fix", CIFix, Context{Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, CILogs: sampleCILogs}},
		{"security fix", SecurityFix, securityFixContext()},
		{"rebase fix", RebaseFix, Context{Ticket: sample, Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree}},
		{"merge fix", RebaseFix, Context{Ticket: sample, Slug: "gh-494", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, Merge: true}},
	}
	for _, tc := range cases {
		c := tc.c
		if b, ok := bodies[tc.st]; ok {
			c.Body = exampleBody(t, b)
		}
		p := For(tc.st, c)
		for _, want := range []string{
			"never send the gate and that commit as parallel tool calls in the same turn",
			"the commit lands even when the gate goes red",
			"read its result, and commit in a later turn",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing %q", tc.name, want)
			}
		}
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
