package findings

import (
	"strings"
	"testing"
)

// The key marker round-trips: what KeyMarker writes, ExtractKey reads back. This
// is the whole point of the shared home — the three adapters file and search
// through the same pair, so a finding filed under one tracker dedups under
// another.
func TestKeyMarkerRoundTrips(t *testing.T) {
	body := "some prose\n\n" + KeyMarker("sandbox-playwright-missing-deps")
	if got := ExtractKey(body); got != "sandbox-playwright-missing-deps" {
		t.Errorf("ExtractKey = %q, want sandbox-playwright-missing-deps (body: %q)", got, body)
	}
}

func TestExtractKeyIsEmptyWithoutAMarker(t *testing.T) {
	if got := ExtractKey("a body the harness never keyed"); got != "" {
		t.Errorf("ExtractKey(no marker) = %q, want \"\"", got)
	}
}

func TestExtractOccurrencesDefaultsToOne(t *testing.T) {
	if got := ExtractOccurrences("a body with no marker"); got != 1 {
		t.Errorf("ExtractOccurrences(no marker) = %d, want 1", got)
	}
	if got := ExtractOccurrences("x <!-- occurrences: 5 --> y"); got != 5 {
		t.Errorf("ExtractOccurrences(marker 5) = %d, want 5", got)
	}
}

// A junk or out-of-range count is not a reason to crash or to lose the finding:
// it degrades to the original-filing default (ADR-0001).
func TestExtractOccurrencesDefaultsOnJunk(t *testing.T) {
	if got := ExtractOccurrences("<!-- occurrences: 0 -->"); got != 1 {
		t.Errorf("ExtractOccurrences(0) = %d, want 1", got)
	}
}

func TestWithOccurrencesAppendsAndReplaces(t *testing.T) {
	appended := WithOccurrences("body", 2)
	if !strings.Contains(appended, "body") || !strings.Contains(appended, "<!-- occurrences: 2 -->") {
		t.Errorf("WithOccurrences append = %q", appended)
	}
	replaced := WithOccurrences("body <!-- occurrences: 2 -->", 3)
	if strings.Count(replaced, "occurrences:") != 1 || !strings.Contains(replaced, "<!-- occurrences: 3 -->") {
		t.Errorf("WithOccurrences replace = %q", replaced)
	}
}

// An empty body gets the bare marker, not a leading blank line.
func TestWithOccurrencesOnEmptyBody(t *testing.T) {
	if got := WithOccurrences("   ", 4); got != "<!-- occurrences: 4 -->" {
		t.Errorf("WithOccurrences(empty) = %q", got)
	}
}

// WithoutOccurrences undoes every WithOccurrences bump: the body reads as it did
// when it was filed, whatever the count (#480).
func TestWithoutOccurrencesUndoesTheBump(t *testing.T) {
	filed := "body\n\n<!-- finding-key: k -->"
	for _, n := range []int{2, 3, 11} {
		bumped := WithOccurrences(filed, n)
		if got := WithoutOccurrences(bumped); got != filed {
			t.Errorf("WithoutOccurrences(%q) = %q, want %q", bumped, got, filed)
		}
		if got := WithoutOccurrences(WithOccurrences(bumped, n+1)); got != filed {
			t.Errorf("a replaced marker = %q, want %q", got, filed)
		}
	}
	if got := WithoutOccurrences(filed); got != filed {
		t.Errorf("a body with no marker must read unchanged, got %q", got)
	}
}

// The follow-up footer round-trips: what FollowUpFooter writes onto a follow-up's
// body, ExtractFollowUpOf reads back off the filed ticket, so the harness knows
// which worked ticket asked for it (#491).
func TestFollowUpFooterRoundTrips(t *testing.T) {
	for _, parent := range []string{"#491", "BEH-12", "PROJ-7"} {
		body := "the second half\n\n" + FollowUpFooter(parent) + "\n\n_Surfaced during " + parent + " by the agent harness._"
		if got := ExtractFollowUpOf(body); got != parent {
			t.Errorf("ExtractFollowUpOf = %q, want %q (body: %q)", got, parent, body)
		}
	}
}

// A ticket some other path filed, a retrospective finding included, is no
// ticket's follow-up.
func TestExtractFollowUpOfIsEmptyOnAnotherFinding(t *testing.T) {
	if got := ExtractFollowUpOf("prose\n\n_Surfaced during #491 by the agent harness._"); got != "" {
		t.Errorf("ExtractFollowUpOf(no footer) = %q, want \"\"", got)
	}
}
