package prompt

import (
	"regexp"
	"strings"
	"testing"
)

// BEH-581: the RebaseFix prompt steers the sandboxed session that resolves a genuine
// pre-push content conflict — the branch passed every gate but won't rebase onto
// the origin/main a sibling PR advanced underneath it. It must name the worktree +
// ticket and tell the agent to work in the existing worktree, not create one.
func TestRebaseFixNamesWorktreeAndTicket(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	for _, want := range []string{"BEH-362", sampleWorktree, "feat/beh-362"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if !regexp.MustCompile(`(?i)do not create a new worktree`).MatchString(p) {
		t.Error("prompt should steer the agent to the existing worktree, not a new one")
	}
}

// BEH-675: the worktree this session rebases was created with the Consumer's
// configured branch prefix, not a hardcoded `feat`. A non-`feat` prefix must flow
// into the prompt so it names the real branch instead of a non-existent
// `feat/<slug>`.
func TestRebaseFixNamesBranchWithConfiguredPrefix(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "wip", WorktreePath: sampleWorktree})

	if !strings.Contains(p, "wip/beh-362") {
		t.Error("prompt does not name the branch with the configured prefix (wip/beh-362)")
	}
	if strings.Contains(p, "feat/beh-362") {
		t.Error("prompt still hardcodes feat/beh-362 instead of using the configured prefix")
	}
}

// BEH-618: the core job is to replay onto origin/main, resolve the conflicts,
// continue the replay, and commit — leaving a clean, rebased worktree. It must steer
// the agent AWAY from bare `git rebase`, which false-fails ("local changes would be
// overwritten" / "could not detach HEAD") in a linked worktree even on a clean tree.
// The known-good recipe is `reset --hard origin/main` + `cherry-pick` (continued with
// `cherry-pick --continue`), which the session runs in the same linked worktree.
func TestRebaseFixSteersTheCherryPickReplay(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	if !strings.Contains(p, "git reset --hard origin/main") {
		t.Error("prompt should instruct the agent to move onto the fresh base with `git reset --hard origin/main`")
	}
	if !strings.Contains(p, "git cherry-pick") {
		t.Error("prompt should instruct the agent to replay the feature commits via `git cherry-pick`")
	}
	if !strings.Contains(p, "git cherry-pick --continue") {
		t.Error("prompt should instruct the agent to continue the cherry-pick to completion")
	}
	if !regexp.MustCompile(`(?i)resolve`).MatchString(p) {
		t.Error("prompt should instruct the agent to resolve the conflicts")
	}
	// It must explain WHY not bare `git rebase` so the agent doesn't fall back to it
	// and re-derive the linked-worktree false-fail from scratch (the BEH-618 cost).
	if !regexp.MustCompile(`(?i)linked worktree`).MatchString(p) {
		t.Error("prompt should explain that `git rebase` false-fails in a linked worktree")
	}
	if strings.Contains(p, "git rebase --continue") {
		t.Error("prompt must not steer the agent into a bare `git rebase` (BEH-618: it false-fails in a linked worktree)")
	}
}

// The resolution must preserve BOTH intents — the ticket's change AND the
// incoming changes from main — not blindly take one side.
func TestRebaseFixSteersToPreserveBothIntents(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	if !regexp.MustCompile(`(?i)both`).MatchString(p) {
		t.Error("prompt should tell the agent to preserve both the ticket's and main's intent")
	}
	// The ticket description is injected so the agent knows what intent to preserve.
	if !strings.Contains(p, sample.Description) {
		t.Error("prompt should inject the ticket description as the intent to preserve")
	}
}

// The harness owns all remote I/O (ADR-0002) + all tracker I/O (ADR-0010): the
// session commits the resolution locally and stops — no push, no gh, no tracker,
// no findings. It must NOT abort the rebase as an escape hatch (that would strand
// the branch on its stale base — the very thing this session exists to fix).
func TestRebaseFixForbidsRemoteTrackerAndAbortEscape(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	if !regexp.MustCompile(`(?i)do not push`).MatchString(p) {
		t.Error("prompt must forbid pushing (the harness owns remote I/O)")
	}
	if !regexp.MustCompile(`(?i)do not touch the issue tracker`).MatchString(p) {
		t.Error("prompt must forbid touching the tracker")
	}
	if !regexp.MustCompile(`(?i)findings`).MatchString(p) {
		t.Error("prompt must forbid emitting findings")
	}
	if !regexp.MustCompile(`(?i)do not .*abort`).MatchString(p) {
		t.Error("prompt must forbid `git rebase --abort` — aborting strands the branch on its stale base")
	}
}

// BEH-617: the untracked .worktree-ready sentinel (BEH-549) blocks `git rebase`'s
// checkout phase ("untracked working tree files would be overwritten by checkout").
// The host-side rebase now strips it first, but if a resolution session does still
// run, the prompt must tell the agent to `rm -f .worktree-ready` rather than
// rediscover the abort by hand.
func TestRebaseFixWarnsAboutReadySentinel(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	if !strings.Contains(p, ".worktree-ready") {
		t.Error("prompt should name the .worktree-ready sentinel that can block the rebase checkout")
	}
	if !strings.Contains(p, "rm -f .worktree-ready") {
		t.Error("prompt should tell the agent to remove the sentinel with `rm -f .worktree-ready`")
	}
}

func TestRebaseFixCarriesBashQuirkSteer(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})
	if !strings.Contains(p, bashQuirkSteer) {
		t.Error("prompt missing the shared bash-quirk steer")
	}
}

// BEH-622: a feature commit whose diff is already present identically in
// origin/main makes the replay "now empty", and `git cherry-pick --continue`
// reports "the previous cherry-pick is now empty" — NOT a content conflict. The
// prompt must steer the agent to `git cherry-pick --skip` in that case (dropping
// the redundant commit and continuing), so it doesn't misread the empty state as
// an unresolvable conflict and give up. Distinct from the genuine-conflict steer.
func TestRebaseFixSteersEmptyCommitSkip(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	if !regexp.MustCompile(`(?i)now empty`).MatchString(p) {
		t.Error("prompt should name the \"the previous cherry-pick is now empty\" state that a redundant commit produces")
	}
	if !strings.Contains(p, "git cherry-pick --skip") {
		t.Error("prompt should tell the agent to `git cherry-pick --skip` when a commit is already present in origin/main (not treat it as a conflict)")
	}
}

// #512: the replay skipped both empty handoff commits as redundant, then amended
// the one content commit with the resumed session's "no new change" message. An
// initially-empty commit is a handoff and is kept (`--allow-empty`), the now-empty
// skip is for a commit main made redundant only, and every replayed commit keeps
// its own message.
func TestRebaseFixKeepsEmptyHandoffCommitsAndTheirMessages(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	for _, want := range []string{
		"git cherry-pick --allow-empty origin/main.._premerge",
		"An empty commit on the branch whose message is a handoff",
		"is NOT redundant",
		"Every replayed commit keeps its own message",
		"never reword a commit with another commit's message",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("replay prompt lacks %q", want)
		}
	}
}

// ADR-0019: the PR loop fixes a branch it did not name — a human's opt-in branch
// carries no harness prefix — so an explicit Branch replaces `<prefix>/<slug>` in
// both fix prompts.
func TestFixPromptsNameAnExplicitBranch(t *testing.T) {
	ctx := Context{Ticket: sample, Slug: "pr-12", BranchPrefix: "feat", Branch: "alice/widget", WorktreePath: sampleWorktree}
	for name, p := range map[string]string{"RebaseFix": For(RebaseFix, ctx), "CIFix": For(CIFix, ctx)} {
		if !strings.Contains(p, "`alice/widget`") {
			t.Errorf("%s does not name the explicit branch alice/widget", name)
		}
		if strings.Contains(p, "feat/pr-12") {
			t.Errorf("%s still derives feat/pr-12 when a branch was named", name)
		}
	}
}

// ADR-0019: on a branch a human opted in, the conflict is resolved by merging
// origin/main into the branch, never by rewriting its history — the harness pushes
// the result without force.
func TestRebaseFixMergeVariantKeepsHistory(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "pr-12", Branch: "alice/widget", WorktreePath: sampleWorktree, Merge: true})

	if !strings.Contains(p, "git merge --no-ff origin/main") {
		t.Error("merge variant must tell the agent to merge origin/main into the branch")
	}
	if strings.Contains(p, "git reset --hard origin/main") || strings.Contains(p, "cherry-pick --allow-empty origin/main..") {
		t.Error("merge variant must not carry the replay recipe that rewrites history")
	}
	if !regexp.MustCompile(`(?i)must NOT be rewritten`).MatchString(p) {
		t.Error("merge variant must forbid rewriting the human's history")
	}
}

// A loop's fix step may supply a Project body (ADR-0019, ADR-0009). It leads
// every fix prompt and the envelope follows it whole; with no body each prompt is
// the envelope alone, as before.
func TestFixPromptsLeadWithALoopsFixBody(t *testing.T) {
	for _, stage := range []Stage{RebaseFix, CIFix} {
		for _, merge := range []bool{false, true} {
			base := Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree, Merge: merge}
			withBody := base
			withBody.Body = "Run `make lint` on {{.Slug}} before you commit."

			bare, led := For(stage, base), For(stage, withBody)

			if !strings.HasPrefix(led, "Run `make lint` on beh-362 before you commit.\n\n---\n\n") {
				t.Errorf("%v merge=%v: the body must lead, rendered:\n%.200s", stage, merge, led)
			}
			if !strings.HasSuffix(led, bare) {
				t.Errorf("%v merge=%v: the whole envelope must follow the body", stage, merge)
			}
		}
	}
}

// #288: a conflict-resolution session that ran the project's full gate before it
// stopped paid that gate twice in a row, because the harness re-gates the same HEAD
// host-side as soon as the session exits. Both variants must say to check only the
// touched packages and leave the full gate to the host.
func TestRebaseFixLeavesTheFullGateToTheHost(t *testing.T) {
	const want = "After resolving, compile and run the tests of the packages you touched, format the resolved tree, and stop there. Do NOT run the project's full gate command: the harness runs it host-side on the resulting HEAD right after you stop and blocks the push if it is red, so running it here only pays the same gate twice."
	for _, merge := range []bool{false, true} {
		p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree, Merge: merge})
		if !strings.Contains(p, want) {
			t.Errorf("merge=%v: prompt must leave the full gate to the host; missing:\n%s", merge, want)
		}
	}
}

// #253: two sessions on the same red origin/main did opposite things — one left
// the base breakage alone and said nothing, the other repaired it in a package the
// branch never touched and folded that into an unrelated feature commit. Both
// variants must say to check origin/main on its own, leave a red base alone and
// report BASE RED with what failed, fixing only what the branch broke.
func TestRebaseFixLeavesARedBaseAloneAndReportsIt(t *testing.T) {
	for _, merge := range []bool{false, true} {
		p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree, Merge: merge})
		for _, want := range []string{
			"git worktree add --detach",
			"the one exception to not creating a new worktree",
			"Do NOT fix the base breakage",
			"`BASE RED`",
			"failing package or test",
			"Fix only what this branch's own changes broke",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("merge=%v: prompt must carry the red-base rule; missing %q", merge, want)
			}
		}
	}
}

// #255: textual conflicts are not the only overlap a replay can surface. main may
// have gained, in the files the branch touches, the very mechanism the branch
// built for itself (an interface method, a Disposition, a helper). The replay
// variant asks the session to list what main added since the old base there,
// switch the branch to main's version when that is small and mechanical, and
// report the rest in the overlap file the host reads. The merge variant is
// unchanged.
func TestRebaseFixReconcilesWhatMainAddedUnderneathTheBranch(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	for _, want := range []string{
		"git diff --name-only origin/main HEAD",
		"git diff _premerge...origin/main --",
		"interface methods",
		"small and mechanical",
		"/findings/" + OverlapsFile,
		`"file"`, `"main_added"`, `"branch_duplicates"`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("replay prompt lacks %q", want)
		}
	}
	if strings.Index(p, "/findings/"+OverlapsFile) > strings.Index(p, "git branch -D _premerge") {
		t.Error("the overlap step must come before the marker it diffs against is dropped")
	}

	m := For(RebaseFix, Context{Ticket: sample, Slug: "pr-12", Branch: "alice/widget", WorktreePath: sampleWorktree, Merge: true})
	if strings.Contains(m, OverlapsFile) {
		t.Error("the merge variant is unchanged: it writes no overlap file (#255)")
	}
}

// #347: a PR the PR loop replayed three times took an ADR number main had just
// landed each time, and each resolution renumbered it in a NEW commit on top.
// The ADR index merges by line union, so the next replay cherry-picked the
// adding commit's index line, and every earlier renumber's, back in beside the
// current one: dead links, one more per replay, that each session deleted by hand
// (one lost a turn to a sed pattern that never matched). The replay variant must
// say to renumber inside the commit that added the ADR, to skip an earlier
// renumber commit, and, as a backstop, to check every index line names a file
// and delete a stale one with a fixed-string filter. The merge variant replays
// nothing and may not amend, so it carries none of it.
func TestRebaseFixFoldsAnADRRenumberIntoTheCommitThatAddedIt(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})

	for _, want := range []string{
		"INSIDE the commit that added it, never in a new commit on top",
		"git diff --name-only --diff-filter=A origin/main..._premerge -- docs/adr/",
		"git log --format=%H --diff-filter=A origin/main.._premerge -- 'docs/adr/*-<slug>.md'",
		"git cherry-pick --allow-empty origin/main..<adding commit>",
		"git commit --amend --no-edit",
		"git cherry-pick --allow-empty <adding commit>.._premerge",
		"only renumbered that ADR",
		"After ANY replay, whether or not you renumbered",
		"every line of the ADR index names a file that exists",
		"grep -vF",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("replay prompt lacks %q", want)
		}
	}
	if strings.Index(p, "git commit --amend --no-edit") > strings.Index(p, "git branch -D _premerge") {
		t.Error("the renumber names _premerge, so it must come before the marker is dropped")
	}

	m := For(RebaseFix, Context{Ticket: sample, Slug: "pr-12", Branch: "alice/widget", WorktreePath: sampleWorktree, Merge: true})
	if strings.Contains(m, "git commit --amend") {
		t.Error("the merge variant must not tell a human's branch to amend (ADR-0019)")
	}
}

// #403: the envelope says what triggered the session. A replay git left paths
// unmerged in is a genuine content conflict, and the session is told the paths. A
// PR only GitHub reads as conflicting is not told its changes overlap: the
// session's premise would be wrong.
func TestRebaseFixSaysWhatTriggeredIt(t *testing.T) {
	for _, merge := range []bool{false, true} {
		conflicted := For(RebaseFix, Context{Ticket: sample, Slug: "pr-12", Branch: "feat/gh-7", WorktreePath: sampleWorktree, Merge: merge, Conflicted: []string{"internal/a.go", "docs/b.md"}})
		for _, want := range []string{"genuine content conflict", "`internal/a.go`, `docs/b.md`"} {
			if !strings.Contains(conflicted, want) {
				t.Errorf("merge=%v: a replay git left paths unmerged in must say %q", merge, want)
			}
		}
		github := For(RebaseFix, Context{Ticket: sample, Slug: "pr-12", Branch: "feat/gh-7", WorktreePath: sampleWorktree, Merge: merge})
		if !strings.Contains(github, "GitHub reports") {
			t.Errorf("merge=%v: a conflict with no unmerged paths must say GitHub reported it", merge)
		}
		for _, wrong := range []string{"genuine content conflict", "the changes overlap"} {
			if strings.Contains(github, wrong) {
				t.Errorf("merge=%v: a conflict with no unmerged paths must not claim %q", merge, wrong)
			}
		}
	}
}

// #473: a resolution session followed "compile and run the tests of the packages
// you touched, and stop there", left its hand-merged hunks unformatted, and the
// host re-gate went red on the formatter alone over a green base, so a correct
// resolution was dropped. Both variants must make running the project's formatter
// over the resolved tree a step that is never skipped, name the Consumer's gates
// so the session can find the formatter's auto-fixing counterpart, and commit
// what it changes the way each variant may: the replay amends or adds one commit,
// the merge, whose history must not be rewritten, adds one.
func TestRebaseFixFormatsTheResolvedTreeBeforeItStops(t *testing.T) {
	gates := []Gate{{Name: "test", Command: "dotnet test"}, {Name: "format", Command: "dotnet format --verify-no-changes"}}
	for _, merge := range []bool{false, true} {
		p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree, Merge: merge, Gates: gates})
		for _, want := range []string{
			"run the project's formatter over the resolved tree",
			"`format`: `dotnet format --verify-no-changes`",
			"`test`: `dotnet test`",
			"auto-fixing counterpart",
			"Never skip it",
			"a red formatter gate alone drops the resolution",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("merge=%v: prompt must carry the format step; missing %q", merge, want)
			}
		}
		amend := "`git commit --amend --no-edit`"
		if got := strings.Contains(p, amend); got == merge {
			t.Errorf("merge=%v: prompt carries %s = %v; only the replay may amend", merge, amend, got)
		}
		if !strings.Contains(p, "compile and run the tests of the packages you touched, format the resolved tree, and stop there") {
			t.Errorf("merge=%v: the stop-there list must name the format step", merge)
		}
	}
}

// A Consumer with no gates configured still gets the format step, pointed at the
// project's own format command.
func TestRebaseFixFormatStepWithoutGatesPointsAtTheProjectsFormatter(t *testing.T) {
	p := For(RebaseFix, Context{Ticket: sample, Slug: "beh-362", BranchPrefix: "feat", WorktreePath: sampleWorktree})
	if !strings.Contains(p, "run the project's formatter over the resolved tree") {
		t.Errorf("prompt must carry the format step without gates")
	}
	if strings.Contains(p, "The project's gates are") {
		t.Errorf("prompt must not list gates the Consumer did not configure")
	}
}

// #514: a session with no registry hand-merged a conflicted pnpm-lock.yaml with a
// throwaway script and committed a lockfile no tool had verified. Both variants
// now tell a session whose conflict holds a lockfile to take one side of it whole,
// with the ref that names that side in its variant, and that the harness installs
// it with post_create before any gate and stops the push if it does not install.
// A conflict with no lockfile in it is not told.
func TestRebaseFixTellsALockfileConflictToTakeOneSideForTheHarnessToInstall(t *testing.T) {
	for name, c := range map[string]struct {
		merge      bool
		branchSide string
	}{
		"rebase": {false, "git checkout _premerge -- web/pnpm-lock.yaml"},
		"merge":  {true, "git checkout HEAD -- web/pnpm-lock.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := Context{Ticket: sample, Slug: "pr-12", Branch: "feat/gh-7", WorktreePath: sampleWorktree, Merge: c.merge,
				Conflicted: []string{"web/package.json", "web/pnpm-lock.yaml"}, PostCreate: "pnpm install --frozen-lockfile"}
			got := For(RebaseFix, ctx)
			for _, want := range []string{
				"`web/pnpm-lock.yaml` is a lockfile",
				"Do NOT hand-merge it",
				"git checkout origin/main -- web/pnpm-lock.yaml",
				c.branchSide,
				"re-runs post_create (`pnpm install --frozen-lockfile`) host-side over your commit, before any gate",
				"stops the push if that install fails or rewrites the lockfile",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("a lockfile conflict must say %q", want)
				}
			}

			ctx.PostCreate = ""
			if got := For(RebaseFix, ctx); !strings.Contains(got, "has no post_create to install it with") {
				t.Error("with no post_create the session must not be promised a host-side install")
			}

			ctx.Conflicted = []string{"internal/a.go"}
			if got := For(RebaseFix, ctx); strings.Contains(got, "is a lockfile") {
				t.Error("a conflict with no lockfile in it must not get the lockfile steer")
			}
		})
	}
}

// #501: a move-heavy resolution touched many test files, its scoped test run
// passed the CLI's 10-minute foreground limit and was moved to the background,
// and the session stopped on it, which killed it. Both variants give the touched
// packages' tests a budget, and say to wait for a run that was moved anyway.
func TestRebaseFixGivesTheResolutionsTestsABudget(t *testing.T) {
	for _, merge := range []bool{false, true} {
		p := For(RebaseFix, Context{Ticket: sample, Slug: "gh-501", BranchPrefix: "feat", WorktreePath: sampleWorktree, Merge: merge})
		for _, want := range []string{
			"the narrowest test pattern that covers the resolved hunks and finishes in under 10 minutes",
			"wait for it before you stop",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("merge=%v: prompt missing %q", merge, want)
			}
		}
	}
}
