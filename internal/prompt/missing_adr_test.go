package prompt

import (
	"strings"
	"testing"
)

// #502: the ticket told the session to follow sections of an ADR origin/main did
// not have yet. Both sessions looked for the file, found none and carried on
// without saying so. Every Implement variant and the Review envelope name each
// missing ADR, make the ticket's own acceptance criteria the spec, and ask for the
// gap to be named in the handoff.
func TestImplementAndReviewNameACitedADRMissingFromOriginMain(t *testing.T) {
	prompts := map[string]string{
		"review": For(Review, Context{Ticket: sample, Slug: "gh-502", BranchPrefix: testPrefix, Body: exampleBody(t, "review"), MissingADRs: []string{"0085"}}),
	}
	for name, resume := range map[string]Resume{"fresh": Fresh, "resumed": ResumedBranch, "refusal": AfterRefusal} {
		prompts[name] = For(Implement, Context{Ticket: sample, Slug: "gh-502", BranchPrefix: testPrefix, Body: exampleBody(t, "implement"), Resume: resume, MissingADRs: []string{"0085"}})
	}
	for name, p := range prompts {
		for _, want := range []string{"ADR-0085", "not on `origin/main`", "acceptance criteria", "the only spec", "handoff", "If this branch already adds that ADR"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: prompt missing %q", name, want)
			}
		}
	}
}

func TestImplementAndReviewOmitTheMissingADRSectionWhenNone(t *testing.T) {
	impl := bImpl(t, sample, "gh-502")
	rev := For(Review, Context{Ticket: sample, Slug: "gh-502", BranchPrefix: testPrefix})
	for name, p := range map[string]string{"implement": impl, "review": rev} {
		if strings.Contains(p, "not on `origin/main`") {
			t.Errorf("%s: a ticket citing no missing ADR must carry no missing-ADR section", name)
		}
	}
}
