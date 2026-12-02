package stages

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
)

// #486: the host's DNS was still down when the run reached its retrospective, so
// the tracker fetch failed on the lookup. That is the network, not the
// retrospective: the step is deferred, launching nothing, rather than ending the
// run on a hard error. The transcripts stay under the ticket's logs for the next
// run's retrospective.
func TestRetrospectiveDefersWhenTheTrackerIsUnreachable(t *testing.T) {
	h, _ := handedOff(t, "#486")
	h.Trk.FetchErr = &url.Error{Op: "Get", URL: "https://api.github.com/repos/acme/widgets/issues/486", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true},
	}}
	log := stageLog(t, "#486")

	res := Retrospective(h, stageCfg(), log, Args{Identifier: "#486"})

	if res.Err != nil || !res.OK {
		t.Fatalf("an unreachable tracker defers the retrospective, not a hard error; got %+v", res)
	}
	if len(h.Agents) != 0 {
		t.Errorf("agent runs = %v, want no retrospective session without the ticket", labels(h.Agents))
	}
	if got := narration(t, log); !strings.Contains(got, "retrospective ⏸ deferred") {
		t.Errorf("the run log must say the retrospective was deferred; run.jsonl = %s", got)
	}
}

// A tracker that answered — a missing ticket, a rejected token — is not the
// network, and still ends the step on its error.
func TestRetrospectiveStillFailsOnATrackerThatAnswered(t *testing.T) {
	h, _ := handedOff(t, "#486")
	h.Trk.FetchErr = errors.New("GitHub answered HTTP 401: Bad credentials")

	res := Retrospective(h, stageCfg(), stageLog(t, "#486"), Args{Identifier: "#486"})

	if res.Err == nil {
		t.Errorf("a tracker that answered with an error is a hard error, got %+v", res)
	}
}
