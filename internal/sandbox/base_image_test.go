package sandbox

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// aptInstallRe captures the package list of an `apt-get install` in a RUN
// instruction, up to the `&&` that ends it (line continuations included).
var aptInstallRe = regexp.MustCompile(`apt-get install -y --no-install-recommends((?:[^&]|\\\n)*)&&`)

// baseImagePackages returns every Debian package Dockerfile.base installs.
func baseImagePackages(t *testing.T) map[string]bool {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(harnessRoot(t), "Dockerfile.base"))
	if err != nil {
		t.Fatal(err)
	}
	pkgs := map[string]bool{}
	for _, m := range aptInstallRe.FindAllStringSubmatch(string(body), -1) {
		for _, f := range strings.Fields(m[1]) {
			if f != `\` {
				pkgs[f] = true
			}
		}
	}
	if len(pkgs) == 0 {
		t.Fatal("found no apt-get install package list in Dockerfile.base; has its layout changed?")
	}
	return pkgs
}

// The claude CLI's Bash tool provides `rg` only as a shell function around its
// bundled ripgrep, so a script or xargs a session runs got `rg: not found`. The
// base image installs a real ripgrep on PATH for every process (#493).
func TestBaseImageInstallsRipgrepOnPath(t *testing.T) {
	pkgs := baseImagePackages(t)
	for _, want := range []string{"git", "gosu", "ripgrep"} {
		if !pkgs[want] {
			t.Errorf("Dockerfile.base does not apt-get install %q", want)
		}
	}
}
