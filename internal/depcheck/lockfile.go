package depcheck

import "path"

// lockfiles are the base names of the lockfiles package managers write: files a
// tool generates from the manifests and the registry, which no hand-merge can
// make sound (#514).
var lockfiles = []string{
	"pnpm-lock.yaml", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
	"bun.lock", "bun.lockb", "go.sum", "Cargo.lock", "uv.lock", "poetry.lock",
	"Pipfile.lock", "pdm.lock", "Gemfile.lock", "composer.lock", "mix.lock",
	"packages.lock.json", "Package.resolved", "pubspec.lock", "flake.lock",
}

// Lockfiles names the lockfiles among the repo-relative paths, at any depth, in
// the order given; nil when there is none.
func Lockfiles(paths []string) []string {
	var out []string
	for _, p := range paths {
		if contains(lockfiles, path.Base(p)) {
			out = append(out, p)
		}
	}
	return out
}
