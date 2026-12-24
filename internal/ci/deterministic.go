package ci

import (
	"regexp"
	"strings"
)

// A static check (a lint, a formatter, vet, the harness's own repo guards) gives
// the same answer on every run of the same commit. A flake re-run of one can never
// go green and costs a whole CI round, and the race steer a second red earns points
// the fix session at the wrong class of cause (#538). The watch reads the failed
// log before the re-run and skips it when every failed job is such a check.

// makeErrorRE matches the line make writes for the target whose recipe failed:
// "make: *** [Makefile:186: check-adr] Error 1", "make[1]: *** [lint] Error 2".
var makeErrorRE = regexp.MustCompile(`make(?:\[\d+\])?: \*\*\* \[(?:[^\]]*:\d+: )?([^\]]+)\] Error \d+`)

// staticTargets are the make targets and step words that name a static check. The
// harness's own `make check` guards are listed by name: check-scripts and test run
// tests, which can race, so a bare check- prefix is not enough.
var staticTargets = map[string]bool{
	"lint": true, "fmt": true, "fmt-check": true, "gofmt": true, "format": true, "formatting": true, "vet": true,
	"check-adr": true, "check-exec": true, "check-bash3": true, "check-awk": true, "check-script-git": true,
	"check-buildvcs": true, "check-ci": true, "check-bundle-links": true, "check-pipefail-grep": true,
}

// deterministicMessages are failure lines the harness's own static checks print,
// for a CI step that runs one outside make: the ADR collision and its summary.
var deterministicMessages = []string{
	"is taken by more than one file",
	"ADR numbering problem(s)",
}

// isStatic reports whether a make target or a step's word names a static check.
func isStatic(word string) bool {
	w := strings.ToLower(word)
	return staticTargets[w] || strings.HasSuffix(w, "lint") || strings.HasPrefix(w, "lint-")
}

// deterministicJob says why one job's `--log-failed` lines are a deterministic
// failure, or "" when they may not be. A make error line decides first: the job
// is deterministic only when every target it names is a static check. With none,
// a step named for a static check (and not for a test or build) decides, and last
// a failure line one of the harness's static checks prints.
func deterministicJob(log string) string {
	var targets []string
	var steps []string
	seen := map[string]bool{}
	for _, line := range strings.Split(log, "\n") {
		if m := makeErrorRE.FindStringSubmatch(line); m != nil {
			targets = append(targets, strings.TrimSpace(m[1]))
		}
		if fields := strings.SplitN(line, "\t", 3); len(fields) == 3 && !seen[fields[1]] {
			seen[fields[1]] = true
			steps = append(steps, fields[1])
		}
	}
	if len(targets) > 0 {
		if !all(targets, isStatic) {
			return ""
		}
		return "make target `" + strings.Join(targets, "`, `") + "` is a static check"
	}
	if len(steps) > 0 && all(steps, staticStep) {
		return "step `" + strings.Join(steps, "`, `") + "` is a static check"
	}
	for _, msg := range deterministicMessages {
		if strings.Contains(log, msg) {
			return "the log names a static check's failure (`" + msg + "`)"
		}
	}
	return ""
}

// all reports whether every one of words passes ok.
func all(words []string, ok func(string) bool) bool {
	for _, w := range words {
		if !ok(w) {
			return false
		}
	}
	return true
}

// staticStep reports whether a step name names a static check and no test or
// build beside it: "Run golangci-lint" and "go vet" do, "Lint and test" does not.
func staticStep(step string) bool {
	words := strings.FieldsFunc(step, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	})
	static := false
	for _, w := range words {
		switch strings.ToLower(w) {
		case "test", "tests", "build", "e2e":
			return false
		}
		static = static || isStatic(w)
	}
	return static
}

// deterministicLog says why a run's failed log is deterministic: every failed job
// in it is, and it has at least one. It is "" otherwise.
func deterministicLog(log string) string {
	jobs := splitJobLogs(log)
	if len(jobs) == 0 {
		return ""
	}
	var reasons []string
	for _, j := range jobs {
		why := deterministicJob(j.log)
		if why == "" {
			return ""
		}
		if j.name != "" {
			why = j.name + ": " + why
		}
		reasons = append(reasons, why)
	}
	return strings.Join(reasons, "; ")
}

// Deterministic reads the failed log of each Actions run behind the failed checks
// and says why the red is deterministic, or "" when any run's log could not be
// read or holds a job that is not a static check. A failed check with no Actions
// run cannot be re-run, so it does not hold the re-run back either way.
func (d *GhDriver) Deterministic(failed []Check) string {
	ids := RunIDs(failed)
	if len(ids) == 0 || d.fetchRunLog == nil {
		return ""
	}
	var reasons []string
	for _, id := range ids {
		stdout, err := d.fetchRunLog(id)
		if err != nil {
			return ""
		}
		why := deterministicLog(string(stdout))
		if why == "" {
			return ""
		}
		reasons = append(reasons, why)
	}
	return strings.Join(reasons, "; ")
}
