package git

import (
	"path/filepath"
	"strings"
)

// pendingFixRefs is the namespace a slug's saved CI fixes live under:
// `refs/harness/pending-fix/<slug>/<head>`, one per branch head they fix (#500).
// The ref keeps the fix's commits reachable after the worktree is removed and the
// next checkout resets the branch to origin's tip.
func (w Worktree) pendingFixRefs() string {
	return "refs/harness/pending-fix/" + filepath.Base(w.path) + "/"
}

// SavePendingFix saves the worktree's HEAD as the committed CI fix of the branch
// at head (#500), replacing any fix saved for another head, and returns it. The
// caller saves a fix whose push a gate the environment failed held back, so the
// next run at the same head can re-gate it instead of fixing CI again. It pushes
// nothing. A HEAD that is head itself is no fix, and is not saved.
func (w Worktree) SavePendingFix(head string) (string, error) {
	tip, err := w.HeadSHA()
	if err != nil {
		return "", err
	}
	w.DropPendingFixes()
	if tip == head {
		return "", nil
	}
	if err := w.run("git", "-C", w.repo, "update-ref", w.pendingFixRefs()+head, tip); err != nil {
		return "", err
	}
	return tip, nil
}

// PendingFix is the CI fix [Worktree.SavePendingFix] saved for the branch at head,
// and whether there is one. Only a fix that sits on head counts: anything else
// does not fix the branch as it stands. Any git failure reads as none: the caller
// then works CI afresh.
func (w Worktree) PendingFix(head string) (string, bool) {
	out, err := w.output("git", "-C", w.repo, "rev-parse", "--verify", "-q", w.pendingFixRefs()+head+"^{commit}")
	if err != nil {
		return "", false
	}
	tip := strings.TrimSpace(string(out))
	if tip == head || w.run("git", "-C", w.repo, "merge-base", "--is-ancestor", head, tip) != nil {
		return "", false
	}
	return tip, true
}

// DropPendingFixes deletes every CI fix saved for the slug: one that was pushed,
// or one a real red showed wrong. Best-effort.
func (w Worktree) DropPendingFixes() {
	out, err := w.output("git", "-C", w.repo, "for-each-ref", "--format=%(refname)", w.pendingFixRefs())
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(string(out)) {
		_ = w.run("git", "-C", w.repo, "update-ref", "-d", ref)
	}
}
