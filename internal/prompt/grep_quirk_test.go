package prompt

import (
	"strings"
	"testing"
)

// #505: in the sandbox the Bash tool's `grep` is a shell function that re-execs
// the bundled CLI as ugrep. A session ran `grep -aoE ".{0,200}<literal>.{0,300}"`
// to see the bytes around a match in a binary and got `ugrep: error: error at
// position N ... exceeds complexity limits`; `LC_ALL=C` did not help, and it lost
// three calls before it switched to a Python one-liner. GNU grep at /usr/bin/grep
// accepts the pattern, but a shell function wins over PATH, so the image cannot
// fix it: every Stage's envelope names the limit and the ways round it.
func TestEveryStageSaysGrepIsUgrepWithABoundedRepeatLimit(t *testing.T) {
	bodies := map[Stage]string{Implement: "implement", Review: "review", Retrospective: "retro"}
	for _, st := range []Stage{Implement, Review, Retrospective, CIFix, RebaseFix, SecurityFix, Triage} {
		c := Context{Slug: "gh-505", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, CILogs: sampleCILogs}
		if b, ok := bodies[st]; ok {
			c.Body = exampleBody(t, b)
		}
		p := For(st, c)
		for _, want := range []string{
			"`grep` is ugrep",
			"`.{0,200}`",
			"exceeds complexity limits",
			"`LC_ALL=C` does not help",
			"`grep -P`",
			"`command grep`",
			"Python byte search",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("stage %d prompt missing %q", st, want)
			}
		}
	}
}
