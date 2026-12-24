package depcheck

import (
	"reflect"
	"testing"
)

// #514: a conflict-resolution session cannot regenerate a lockfile, so the
// harness has to tell which conflicted or resolved paths are one, at any depth.
func TestLockfilesNamesThePackageManagersLockfilesAmongPaths(t *testing.T) {
	paths := []string{
		"pnpm-lock.yaml", "web/package.json", "apps/api/package-lock.json", "yarn.lock",
		"go.sum", "go.mod", "Cargo.lock", "uv.lock", "poetry.lock", "Gemfile.lock",
		"composer.lock", "bun.lockb", "bun.lock", "packages.lock.json",
		"docs/pnpm-lock.yaml.md", "internal/lock.go", "README.md",
	}
	want := []string{
		"pnpm-lock.yaml", "apps/api/package-lock.json", "yarn.lock", "go.sum",
		"Cargo.lock", "uv.lock", "poetry.lock", "Gemfile.lock", "composer.lock",
		"bun.lockb", "bun.lock", "packages.lock.json",
	}
	if got := Lockfiles(paths); !reflect.DeepEqual(got, want) {
		t.Errorf("Lockfiles = %q, want %q", got, want)
	}
	if got := Lockfiles([]string{"main.go", "package.json"}); got != nil {
		t.Errorf("Lockfiles over no lockfile = %q, want none", got)
	}
}
