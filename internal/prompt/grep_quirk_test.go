package prompt

import (
	"slices"
	"strings"
	"testing"
)

// #505: in the sandbox the Bash tool's `grep` is a shell function that re-execs
// the bundled CLI as ugrep. A session ran `grep -aoE ".{0,200}<literal>.{0,300}"`
// to see the bytes around a match in a binary and got `ugrep: error: error at
// position N ... exceeds complexity limits`; `LC_ALL=C` did not help, and it lost
// three calls before it switched to a Python one-liner. GNU grep at /usr/bin/grep
// accepts the pattern, but a shell function wins over PATH, so the image cannot
// fix it: every Stage's envelope names the limit and the ways round it, in
// bashQuirkSteer, a shared steer TestEveryPromptBuilderCarriesTheEnvelopeSteers
// holds every Stage to (#528).
func TestBashQuirkSteerSaysGrepIsUgrepWithABoundedRepeatLimit(t *testing.T) {
	for _, want := range []string{
		"`grep` is ugrep",
		"`.{0,200}`",
		"exceeds complexity limits",
		"`LC_ALL=C` does not help",
		"`grep -P`",
		"`command grep`",
		"Python byte search",
	} {
		if !strings.Contains(bashQuirkSteer, want) {
			t.Errorf("bashQuirkSteer missing %q", want)
		}
	}
	if !slices.Contains(sharedSteers, bashQuirkSteer) {
		t.Error("bashQuirkSteer is not in sharedSteers, so no Stage carries it")
	}
}
