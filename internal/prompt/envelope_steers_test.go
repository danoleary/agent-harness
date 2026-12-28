package prompt

import (
	"fmt"
	"strings"
	"testing"
)

// #528: #494 added gateBeforeCommitSteer and wired it into the builders it found
// by grep. It missed the conflict-resolution builders (rebase and merge), and its
// test listed the stages by hand, so it missed the same ones and passed. Every
// builder now takes its shared steers from envelopeSteers, and this one table
// names every builder: a Stage missing from it fails here, so a new builder has
// to say whether it commits, and a new steer reaches it through the helper.
func TestEveryPromptBuilderCarriesTheEnvelopeSteers(t *testing.T) {
	bodies := map[Stage]string{Implement: "implement", Review: "review", Retrospective: "retro"}
	base := Context{Ticket: sample, Slug: "gh-528", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, CILogs: sampleCILogs}
	with := func(f func(*Context)) Context {
		c := base
		f(&c)
		return c
	}
	cases := []struct {
		name    string
		st      Stage
		c       Context
		commits bool
	}{
		{"implement fresh", Implement, with(func(c *Context) { c.Resume = Fresh }), true},
		{"implement resumed branch", Implement, with(func(c *Context) { c.Resume = ResumedBranch }), true},
		{"implement after refusal", Implement, with(func(c *Context) { c.Resume = AfterRefusal }), true},
		{"review", Review, base, true},
		{"ci fix", CIFix, base, true},
		{"security fix", SecurityFix, securityFixContext(), true},
		{"conflict resolution rebase", RebaseFix, base, true},
		{"conflict resolution merge", RebaseFix, with(func(c *Context) { c.Merge = true }), true},
		{"retrospective", Retrospective, base, false},
		{"triage", Triage, base, false},
	}

	covered := map[Stage]bool{}
	for _, tc := range cases {
		covered[tc.st] = true
	}
	for st := Stage(0); isStage(st); st++ {
		if !covered[st] {
			t.Errorf("stage %d has no row in this table: add each of its builders, saying whether it commits", st)
		}
	}

	for _, tc := range cases {
		c := tc.c
		if b, ok := bodies[tc.st]; ok {
			c.Body = exampleBody(t, b)
		}
		p := For(tc.st, c)
		for i, s := range sharedSteers {
			if !strings.Contains(p, s) {
				t.Errorf("%s prompt is missing shared steer %d (%.60q…)", tc.name, i, s)
			}
		}
		for i, s := range commitSteers {
			if got := strings.Contains(p, s); got != tc.commits {
				t.Errorf("%s prompt carries commit steer %d (%.60q…) = %v, want %v", tc.name, i, s, got, tc.commits)
			}
		}
	}
}

// isStage reports whether For knows st, by its unknown-stage panic.
func isStage(st Stage) (known bool) {
	defer func() {
		if r := recover(); r != nil {
			known = !strings.Contains(fmt.Sprint(r), "unknown stage")
		}
	}()
	For(st, Context{})
	return true
}
