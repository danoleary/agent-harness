package ci

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// ErrCIRerunTimeout is returned when, after pushing an auto-fix commit, CI never
// registers a run against the new branch HEAD within the poll budget. The fix was
// pushed but the harness cannot confirm CI re-evaluated it, so the watch stops
// rather than re-acting on the prior run's stale red (BEH-493).
var ErrCIRerunTimeout = errors.New("CI did not start a run for the pushed fix within the poll budget")

// runHeadJSONField is the single `gh run list --json` field awaitHeadRun reads.
const runHeadJSONField = "headSha"

// prHeadJSONField is the single `gh pr view --json` field the checks poll pins
// its reads with: the commit GitHub has as the PR's head (#515).
const prHeadJSONField = "headRefOid"

// awaitHeadRun blocks until ciHead — the head commit of the latest CI run for the
// branch — equals localHead, the commit the just-pushed fix produced, i.e. CI has
// actually started evaluating the new HEAD. Until then the prior run's red is
// stale and must not trigger another fix: a fast fix commit routinely lands before
// CI re-runs, and an immediate re-poll would re-act on the predating run and burn a
// whole fix session against an already-fixed problem (BEH-493). It returns nil once
// they converge, or ErrCIRerunTimeout if CI never picks up the new HEAD within the
// budget. A ciHead fetch error aborts immediately (a real gh failure, not something
// more polling fixes), except one that got no answer from GitHub (errPollTransient),
// which is retried like the checks poll's: only maxTransientPolls in a row, or a
// budget spent while GitHub is unreachable, surface it (#517). The clock is
// injected so the timing is deterministic in tests (mirrors poll).
func awaitHeadRun(localHead string, ciHead func() (string, error), cfg pollConfig, sleep func(time.Duration), now func() time.Time) error {
	deadline := now().Add(cfg.budget)
	transient := 0
	for {
		head, err := ciHead()
		if errors.Is(err, errPollTransient) {
			transient++
			if transient >= maxTransientPolls || !now().Add(cfg.interval).Before(deadline) {
				return err
			}
			sleep(cfg.interval)
			continue
		}
		transient = 0
		if err != nil {
			return err
		}
		if head == localHead {
			return nil
		}
		// Not caught up (stale prior run, or no run registered yet) — stop if the
		// next interval would carry us past the budget (no point sleeping toward a
		// deadline we can't beat), mirroring poll.
		if !now().Add(cfg.interval).Before(deadline) {
			return ErrCIRerunTimeout
		}
		sleep(cfg.interval)
	}
}

// interpretRunHead pulls the head commit SHA of the most recent CI run out of a
// `gh run list --branch <branch> -L 1 --json headSha` invocation. An empty array
// means Actions has not registered any run for the branch yet — it returns "" (a
// "keep waiting" signal, not an error). A gh failure with no parseable JSON is
// surfaced verbatim (a real failure — auth, bad branch — not something polling
// fixes), but one that got no answer from GitHub is errPollTransient, for the
// caller to retry (#517). Mirrors interpretChecksOutput.
func interpretRunHead(stdout, stderr []byte, runErr error) (string, error) {
	var runs []struct {
		HeadSHA string `json:"headSha"`
	}
	if err := json.Unmarshal(stdout, &runs); err == nil {
		if len(runs) == 0 {
			return "", nil
		}
		return runs[0].HeadSHA, nil
	}
	return "", ghReadErr("gh run list", stdout, stderr, runErr)
}

// interpretPRHead pulls the PR's head commit out of a `gh pr view <branch> --json
// headRefOid` invocation (#515). A failure that got no answer from GitHub is
// errPollTransient, which the checks poll retries.
func interpretPRHead(stdout, stderr []byte, runErr error) (string, error) {
	var pr struct {
		HeadRefOid string `json:"headRefOid"`
	}
	if err := json.Unmarshal(stdout, &pr); err == nil && pr.HeadRefOid != "" {
		return pr.HeadRefOid, nil
	}
	return "", ghReadErr("gh pr view", stdout, stderr, runErr)
}

// ghReadErr is the error of a gh read whose stdout held no usable JSON: a refused
// credential (errChecksUnauthenticated), no answer from GitHub (errPollTransient),
// or gh's own failure verbatim.
func ghReadErr(cmd string, stdout, stderr []byte, runErr error) error {
	if runErr == nil {
		return fmt.Errorf("%s returned no parseable JSON: %q", cmd, strings.TrimSpace(string(stdout)))
	}
	if errors.Is(runErr, exec.ErrNotFound) {
		return fmt.Errorf("%w: %v", errGhMissing, runErr)
	}
	s := strings.TrimSpace(string(stderr))
	switch {
	case isUnauthenticatedErr(s):
		return errChecksUnauthenticated
	case isTransientErr(s, runErr) && s != "":
		return fmt.Errorf("%w: %s: %s", errPollTransient, cmd, s)
	case isTransientErr(s, runErr):
		return fmt.Errorf("%w: %s: %v", errPollTransient, cmd, runErr)
	case s != "":
		return fmt.Errorf("%s failed: %w: %s", cmd, runErr, s)
	}
	return fmt.Errorf("%s failed: %w", cmd, runErr)
}
