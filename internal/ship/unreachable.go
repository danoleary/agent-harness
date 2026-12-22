package ship

import (
	"errors"
	"strings"

	"github.com/danoleary/agent-harness/internal/proc"
)

// networkSignatures are lower-cased fragments of git's and gh's stderr that mark a
// remote call that never reached the remote: DNS, a connect timeout, a refused or
// reset connection, no route, gh's own offline wording (#490). A push the remote
// answered and refused (a rejected lease, a hook, a 403) carries none of them.
var networkSignatures = []string{
	"could not resolve host",
	"failed to connect to",
	"couldn't connect to server",
	"connection timed out",
	"operation timed out",
	"connection refused",
	"connection reset",
	"network is unreachable",
	"no route to host",
	"dial tcp",
	"i/o timeout",
	"no such host",
	"tls handshake timeout",
	"error connecting to",
	"check your internet connection",
}

// Unreachable reports whether a failed push or `gh pr create` never reached the
// remote: its error names a network failure, or the call hung past its timeout
// (proc.ErrTimeout). git's own retry (internal/git) has already ridden out the
// blip by then, so the landing is left for the next run, which needs no session
// to finish it (#490).
func Unreachable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, proc.ErrTimeout) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, sig := range networkSignatures {
		if strings.Contains(msg, sig) {
			return true
		}
	}
	return false
}
