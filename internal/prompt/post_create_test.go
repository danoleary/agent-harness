package prompt

import (
	"strings"
	"testing"
)

// #507: the host's post_create failed in the worktree, and the CI-fix session
// found no installed dependencies and an offline install that could not work.
// Every fix envelope says so before the session reads its job, naming the
// command and its exit; with post_create green, none mentions it.
func TestFixPromptsSayPostCreateFailed(t *testing.T) {
	for name, stage := range map[string]Stage{"ci fix": CIFix, "rebase": RebaseFix, "security": SecurityFix} {
		t.Run(name, func(t *testing.T) {
			ctx := Context{Ticket: sample, Slug: "pr-12", BranchPrefix: "feat", WorktreePath: sampleWorktree, Branch: "feat/gh-7", CILogs: "FAIL", CILogAvailable: true, PostCreate: "pnpm install --frozen-lockfile --offline"}

			if p := For(stage, ctx); strings.Contains(p, "NOT PROVISIONED") {
				t.Errorf("a prompt over a provisioned worktree must not say otherwise:\n%s", p)
			}
			ctx.PostCreateFailed = 1
			p := For(stage, ctx)
			for _, want := range []string{"NOT PROVISIONED", "`pnpm install --frozen-lockfile --offline`", "exited 1", "dependencies are not installed", "package manager's version"} {
				if !strings.Contains(p, want) {
					t.Errorf("prompt missing %q:\n%s", want, p)
				}
			}
			if job := strings.Index(p, "Your job"); job >= 0 && strings.Index(p, "NOT PROVISIONED") > job {
				t.Error("the note must come before the session reads its job")
			}
		})
	}
}
