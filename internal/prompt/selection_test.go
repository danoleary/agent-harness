package prompt

import (
	"fmt"
	"strings"
	"testing"
)

// #496: a diff-scoped unit gate selected a test file in a sibling directory that
// imports the changed module. The session ran only the changed module's tests,
// as the body told it, and the host gate went red after review. A gate that
// sets a list command hands every Implement variant and the Review session that
// command, and the steer to add every file it lists to the narrow test run.
func TestImplementAndReviewNameAGatesSelectionListCommand(t *testing.T) {
	gates := []Gate{
		{Name: "check", Command: "pnpm check"},
		{Name: "unit", Command: "pnpm test:unit:changed", ListCommand: "pnpm test:unit:changed --list"},
	}
	prompts := map[string]string{
		"review": For(Review, Context{Ticket: sample, Slug: "gh-496", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, Body: exampleBody(t, "review"), Gates: gates}),
	}
	for _, resume := range []Resume{Fresh, ResumedBranch, AfterRefusal} {
		prompts[fmt.Sprintf("implement %v", resume)] = For(Implement, Context{Ticket: sample, Slug: "gh-496", BranchPrefix: testPrefix, Body: exampleBody(t, "implement"), Resume: resume, Gates: gates})
	}
	for name, p := range prompts {
		for _, want := range []string{"`unit`", "`pnpm test:unit:changed --list`", "every file it lists", "another directory"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: prompt missing %q", name, want)
			}
		}
		if strings.Contains(p, "`check`") {
			t.Errorf("%s: a gate with no list command must not be named in the selection steer", name)
		}
	}
}

func TestImplementAndReviewOmitTheSelectionSteerWithoutAListCommand(t *testing.T) {
	gates := []Gate{{Name: "unit", Command: "pnpm test:unit:changed"}}
	for name, p := range map[string]string{
		"implement": For(Implement, Context{Ticket: sample, Slug: "gh-496", BranchPrefix: testPrefix, Body: exampleBody(t, "implement"), Gates: gates}),
		"review":    For(Review, Context{Ticket: sample, Slug: "gh-496", BranchPrefix: testPrefix, WorktreePath: sampleWorktree, Body: exampleBody(t, "review"), Gates: gates}),
	} {
		if strings.Contains(p, "every file it lists") {
			t.Errorf("%s: no gate sets a list command, so the prompt must carry no selection steer", name)
		}
	}
}
