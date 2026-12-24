package ci

import (
	"errors"
	"strings"
	"testing"
)

// adrCollisionLog is the failed log of the #538 incident as `gh run view
// --log-failed` prints it: the harness's own `make check` job, red on check-adr
// naming the two files that share a number.
const adrCollisionLog = "Check, build\tCheck\t2026-12-20T10:00:00.0000000Z ✓ every bash script runs under bash 3.2\n" +
	"Check, build\tCheck\t2026-12-20T10:00:01.0000000Z docs/adr: ADR-0094 is taken by more than one file: 0094-a-gate-that-never-ran-is-no-verdict.md 0094-every-ci-watch-read-is-pinned.md\n" +
	"Check, build\tCheck\t2026-12-20T10:00:01.0000000Z \n" +
	"Check, build\tCheck\t2026-12-20T10:00:01.0000000Z Found 1 ADR numbering problem(s). Number a new ADR against origin/main's\n" +
	"Check, build\tCheck\t2026-12-20T10:00:01.0000000Z docs/adr/, not local main: a sibling branch may have taken the same number.\n" +
	"Check, build\tCheck\t2026-12-20T10:00:01.0000000Z make: *** [Makefile:186: check-adr] Error 1\n" +
	"Check, build\tCheck\t2026-12-20T10:00:01.0000000Z ##[error]Process completed with exit code 2.\n"

func line(job, step, text string) string {
	return job + "\t" + step + "\t2026-12-20T10:00:00.0000000Z " + text + "\n"
}

// #538: a static check's red is the same on every run, and a red the log cannot
// show is one is not.
func TestDeterministicLog(t *testing.T) {
	for name, tc := range map[string]struct {
		log  string
		want string // a fragment of the reason; "" for not deterministic
	}{
		"the incident's check-adr red": {log: adrCollisionLog, want: "make target `check-adr` is a static check"},
		"gofmt under make":             {log: line("ci", "Check", "make: *** [Makefile:12: fmt-check] Error 1"), want: "`fmt-check`"},
		"a nested make's vet":          {log: line("ci", "Check", "make[1]: *** [vet] Error 2"), want: "`vet`"},
		"a lint step":                  {log: line("lint", "Run golangci-lint", "main.go:3: unused"), want: "step `Run golangci-lint`"},
		"the ADR text outside make":    {log: line("docs", "ADR numbers", "docs/adr: ADR-0001 is taken by more than one file: a b"), want: "is taken by more than one file"},
		"a go test red":                {log: line("ci", "Check", "--- FAIL: TestRace (0.01s)") + line("ci", "Check", "make: *** [Makefile:200: test] Error 1")},
		"check-scripts runs tests":     {log: line("ci", "Check", "make: *** [Makefile:190: check-scripts] Error 1")},
		"a static and a test target":   {log: line("ci", "Check", "make: *** [Makefile:186: check-adr] Error 1") + line("ci", "Check", "make: *** [Makefile:200: test] Error 1")},
		"a lint and test step":         {log: line("ci", "Lint and test", "FAIL")},
		"a step that says nothing":     {log: line("ci", "Check", "##[error]Process completed with exit code 2.")},
		"a lint job beside a test job": {log: line("lint", "Run golangci-lint", "unused") + line("unit", "Run tests", "FAIL TestRace")},
		"an empty log":                 {log: ""},
	} {
		got := deterministicLog(tc.log)
		if tc.want == "" && got != "" {
			t.Errorf("%s: deterministicLog = %q, want not deterministic", name, got)
		}
		if tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: deterministicLog = %q, want it to name %q", name, got, tc.want)
		}
	}
}

// #538: the driver reads each failed run's log and calls the red deterministic only
// when every run's log is; an unreadable log may be a flake.
func TestDeterministicReadsEveryFailedRun(t *testing.T) {
	adr := Check{Name: "Check, build", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/100/job/1"}
	race := Check{Name: "e2e", Bucket: BucketFail, Link: "https://github.com/o/r/actions/runs/101/job/2"}
	logs := map[string]string{"100": adrCollisionLog, "101": line("e2e", "Run tests", "FAIL TestRace")}
	d := &GhDriver{fetchRunLog: func(id string) ([]byte, error) { return []byte(logs[id]), nil }}
	if got := d.Deterministic([]Check{adr}); !strings.Contains(got, "Check, build: make target `check-adr`") {
		t.Errorf("Deterministic(check-adr) = %q, want the job and its static target", got)
	}
	if got := d.Deterministic([]Check{adr, race}); got != "" {
		t.Errorf("Deterministic(check-adr, e2e) = %q, want not deterministic", got)
	}
	if got := d.Deterministic([]Check{{Name: "external", Bucket: BucketFail}}); got != "" {
		t.Errorf("Deterministic(no Actions run) = %q, want not deterministic", got)
	}
	d.fetchRunLog = func(string) ([]byte, error) { return nil, errors.New("log not found") }
	if got := d.Deterministic([]Check{adr}); got != "" {
		t.Errorf("Deterministic(unreadable log) = %q, want not deterministic", got)
	}
}
