package ship

import (
	"errors"
	"fmt"
	"testing"

	"github.com/danoleary/agent-harness/internal/proc"
)

func TestUnreachableTellsANetworkFailureFromAnAnswer(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		// #490: the push's connect timeout on port 443.
		{errors.New("fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443 after 75003 ms: Couldn't connect to server"), true},
		{errors.New("fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com"), true},
		{errors.New("ssh: connect to host github.com port 22: Connection timed out"), true},
		{errors.New("error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com"), true},
		{errors.New(`Post "https://api.github.com/graphql": dial tcp: lookup api.github.com: no such host`), true},
		{fmt.Errorf("%q did not respond within 2m0s: %w", "git", proc.ErrTimeout), true},
		// Answers from the remote: nothing to wait out.
		{errors.New("! [rejected] feat/x -> feat/x (stale info)\nerror: failed to push some refs"), false},
		{errors.New("remote: Permission to o/r.git denied to bot.\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403"), false},
		{errors.New("pull request create failed: GraphQL: A pull request already exists for o:feat/x."), false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := Unreachable(tc.err); got != tc.want {
			t.Errorf("Unreachable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
