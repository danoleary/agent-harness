package git_test

import (
	"testing"

	"github.com/danoleary/agent-harness/internal/gittest"
)

// #500: a CI fix committed over the PR's head, saved, outlives the worktree's
// removal and the next checkout, which resets the branch to origin's tip. It is
// keyed on the head it fixes, and a dropped one is gone.
func TestAPendingFixSurvivesTheNextCheckout(t *testing.T) {
	repo := gittest.New(t)
	head := repo.Publish("alice/widget")
	wt := repo.Checkout().WorktreeOn("pr-12", "alice/widget")
	if _, err := wt.CheckoutRemote(); err != nil {
		t.Fatalf("CheckoutRemote: %v", err)
	}
	if tip, err := wt.SavePendingFix(head); err != nil || tip != "" {
		t.Fatalf("a HEAD that is the head itself is no fix: SavePendingFix = %q, %v", tip, err)
	}
	repo.Commit(wt, "thing.go", "package thing\n", "Fix TestThing")
	tip, err := wt.SavePendingFix(head)
	if err != nil || tip == "" {
		t.Fatalf("SavePendingFix = %q, %v", tip, err)
	}
	if err := wt.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := wt.CheckoutRemote(); err != nil {
		t.Fatalf("CheckoutRemote: %v", err)
	}
	if now, _ := wt.HeadSHA(); now != head {
		t.Fatalf("the checkout starts at origin's tip %s, got %s", head, now)
	}

	if got, ok := wt.PendingFix(head); !ok || got != tip {
		t.Fatalf("PendingFix(%s) = %s, %v; want %s", head, got, ok, tip)
	}
	if got, ok := wt.PendingFix("0000000000000000000000000000000000000000"); ok {
		t.Errorf("a fix of another head must not be found, got %s", got)
	}
	wt.DropPendingFixes()
	if got, ok := wt.PendingFix(head); ok {
		t.Errorf("a dropped fix must be gone, got %s", got)
	}
}
