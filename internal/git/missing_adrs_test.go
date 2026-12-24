package git

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// #502: a ticket cited the next free ADR number, planned but not yet on
// origin/main, and both sessions built without it. MissingADRs names each cited
// number origin/main has no `docs/adr/NNNN-*.md` for, reading the origin/main the
// last fetch left: a file only in the host's own checkout does not count.
func TestMissingADRsNamesTheNumbersOriginMainHasNoFileFor(t *testing.T) {
	author, host := newSharedRemote(t)
	commitFileAt(t, author, "docs/adr/0083-a-cleared-branch-lands-on-the-next-run.md", "ADR 0083 (#521)", time.Now())
	commitFileAt(t, author, "docs/adr/0084-a-ci-fix-gate-killed-twice-is-inconclusive.md", "ADR 0084 (#534)", time.Now())
	commitFileAt(t, author, "docs/adr/README.md", "index", time.Now())
	commitFileAt(t, author, "docs/how-to/0085-not-an-adr.md", "not an ADR", time.Now())
	runGit(t, host, "fetch", "-q", "origin")
	if err := os.MkdirAll(filepath.Join(host, "docs/adr"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "docs/adr/0086-only-local.md"), []byte("local only"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := Open(host, testPrefix).MissingADRs([]string{"0084", "0085", "0083", "0086"})
	if want := []string{"0085", "0086"}; !reflect.DeepEqual(got, want) {
		t.Errorf("MissingADRs = %v, want %v", got, want)
	}
}

// A project with no docs/adr/ on origin/main keeps its ADRs elsewhere, if at all,
// and a checkout git cannot read says nothing: the check is advisory, so it fails
// open to silence rather than flag every citation.
func TestMissingADRsFailsOpen(t *testing.T) {
	_, host := newSharedRemote(t)
	if got := Open(host, testPrefix).MissingADRs([]string{"0085"}); got != nil {
		t.Errorf("no docs/adr on origin/main: want nil, got %v", got)
	}
	if got := Open(t.TempDir(), testPrefix).MissingADRs([]string{"0085"}); got != nil {
		t.Errorf("not a repo: want nil, got %v", got)
	}
}
