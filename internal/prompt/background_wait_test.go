package prompt

import (
	"slices"
	"strings"
	"testing"
)

// #426: a review session ran its gate with run_in_background and also armed a
// Monitor on `tail -f <log> | grep --line-buffered ...`. The gate finished and the
// session reached end_turn, but `tail -f` never exits, so the CLI kept the session
// alive until the Monitor's 10-minute expiry: about 7 minutes of a 25-minute cap
// passed with no work. Every Stage's envelope now says to wait on the background
// task's own completion notice, never to use `tail -f` as a Monitor source, and to
// give any Monitor a source that ends when the run ends.
// backgroundWaitSteer is a shared steer, and
// TestEveryPromptBuilderCarriesTheEnvelopeSteers holds every Stage to it (#528).
func TestBackgroundWaitSteerSteersOffANeverEndingMonitorSource(t *testing.T) {
	for _, want := range []string{
		"run_in_background",
		"never use `tail -f`",
		"until-loop",
		"exits on the run's summary line or its failure line",
		// #501: a headless session ends at its last end_turn, and the CLI
		// kills a background run still going then.
		"never end your turn while a background command is still running",
		"moved to the background",
		"output file",
	} {
		if !strings.Contains(backgroundWaitSteer, want) {
			t.Errorf("backgroundWaitSteer missing %q", want)
		}
	}
	// The #426 advice to end the turn and wait for the completion notice
	// is what killed #501's test run.
	if strings.Contains(backgroundWaitSteer, "end your turn rather than poll") {
		t.Error("backgroundWaitSteer still says to end the turn on a background run")
	}
	if !slices.Contains(sharedSteers, backgroundWaitSteer) {
		t.Error("backgroundWaitSteer is not in sharedSteers, so no Stage carries it")
	}
}

// The steer is trusted envelope prose, appended un-defanged like bashQuirkSteer,
// so it must carry no live `!`+backtick directive (BEH-709).
func TestBackgroundWaitSteerCarriesNoLiveDirective(t *testing.T) {
	if strings.Contains(backgroundWaitSteer, bangBacktick) {
		t.Errorf("backgroundWaitSteer contains a live %q directive opener", bangBacktick)
	}
}
