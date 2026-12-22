package filing

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/danoleary/agent-harness/internal/findings"
	"github.com/danoleary/agent-harness/internal/tracker"
	"github.com/danoleary/agent-harness/internal/version"
)

// fakeFiler records the findings (and their filing options) it was asked to file
// and replays scripted results.
type fakeFiler struct {
	calls   []findings.Finding
	opts    []tracker.FileFindingOptions
	results []fakeResult
}

type fakeResult struct {
	issue tracker.CreatedIssue
	err   error
}

func (f *fakeFiler) FileFinding(fn findings.Finding, opts tracker.FileFindingOptions) (tracker.CreatedIssue, error) {
	i := len(f.calls)
	f.calls = append(f.calls, fn)
	f.opts = append(f.opts, opts)
	if i < len(f.results) {
		return f.results[i].issue, f.results[i].err
	}
	return tracker.CreatedIssue{}, nil
}

// fakeSearcher replays a scripted set of already-filed findings (or an error).
type fakeSearcher struct {
	existing []tracker.ExistingFinding
	err      error
	calls    int
}

func (s *fakeSearcher) SearchFindings(_ string) ([]tracker.ExistingFinding, error) {
	s.calls++
	return s.existing, s.err
}

func (s *fakeSearcher) FindingsTeam() (string, error) { return "team", nil }

// noExisting is a searcher that finds nothing already tracked (the first-run case).
func noExisting() *fakeSearcher { return &fakeSearcher{} }

// fakeMatcher replays a scripted semantic verdict: the identifier it matches f to
// (or "" for none), or an error. It records the open set it was handed so a test
// can assert the candidate list was passed through.
type fakeMatcher struct {
	matchTo  string
	err      error
	calls    int
	lastOpen []tracker.ExistingFinding
}

func (m *fakeMatcher) MatchFinding(_ findings.Finding, open []tracker.ExistingFinding) (string, error) {
	m.calls++
	m.lastOpen = open
	return m.matchTo, m.err
}

// fakeRecorder records which issues were bumped as recurrences and replays a
// scripted count/error.
type fakeRecorder struct {
	bumped      []string
	relatedKeys []string
	count       int
	err         error
}

func (r *fakeRecorder) RecordOccurrence(identifier, relatedKey string) (int, error) {
	r.bumped = append(r.bumped, identifier)
	r.relatedKeys = append(r.relatedKeys, relatedKey)
	return r.count, r.err
}

// fakeSink is a tracker.FindingsSink built from the three independently
// scriptable halves above, so a test can still script (and assert on) filing,
// searching and recurrence-recording separately while handing filing the single
// port it now takes. A nil half is an inert default.
type fakeSink struct {
	*fakeFiler
	*fakeSearcher
	*fakeRecorder
}

func sink(f *fakeFiler, se *fakeSearcher, r *fakeRecorder) *fakeSink {
	if f == nil {
		f = &fakeFiler{}
	}
	if se == nil {
		se = &fakeSearcher{}
	}
	if r == nil {
		r = &fakeRecorder{}
	}
	return &fakeSink{f, se, r}
}

// recorder captures the narration events filing emits.
type recorder struct{ events []string }

func (r *recorder) Event(msg string) { r.events = append(r.events, msg) }

func writeDropbox(t *testing.T, dir, contents string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out.json"), []byte(contents), 0o644); err != nil {
		t.Fatalf("write out.json: %v", err)
	}
}

// The harness-findings artifact dir is the ADR-0011 local sink: it lives under
// the Consumer checkout's .agent-harness/, so nothing leaves the repo.
func TestHarnessFindingsDir(t *testing.T) {
	got := HarnessFindingsDir("/repo")
	want := filepath.Join("/repo", ".agent-harness", "harness-findings")
	if got != want {
		t.Errorf("HarnessFindingsDir = %q, want %q", got, want)
	}
}

func TestWriteHarnessFindingsWritesJSONPerFinding(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness-findings")
	fs := []findings.Finding{
		{Title: "Playwright deps missing", Body: "libnss3 absent", Key: "sandbox-playwright-deps", Kind: "sandbox", Audience: findings.AudienceHarness},
	}
	rec := &recorder{}

	WriteHarnessFindings(dir, "BEH-639", fs, rec)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("wrote %d files, want 1", len(entries))
	}
	if entries[0].Name() != "sandbox-playwright-deps.json" {
		t.Errorf("file name = %q, want the key slug", entries[0].Name())
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("read finding file: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("finding file is not JSON: %v", err)
	}
	if got["title"] != "Playwright deps missing" || got["body"] != "libnss3 absent" {
		t.Errorf("finding file content = %+v", got)
	}
	if got["audience"] != "harness" {
		t.Errorf("audience = %v, want harness", got["audience"])
	}
	// Provenance: the ticket whose session surfaced it (useful for BEH-640 upstreaming).
	if got["related_key"] != "BEH-639" {
		t.Errorf("related_key = %v, want BEH-639", got["related_key"])
	}
	// And the harness build that observed it (#395).
	if got["observed_by"] != version.ObservedBy() {
		t.Errorf("observed_by = %v, want %q", got["observed_by"], version.ObservedBy())
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "sandbox-playwright-deps") {
		t.Errorf("expected narration mentioning the finding, got %q", rec.events)
	}
}

// A keyless finding is named by a slug of its title, and a re-run overwrites the
// same file rather than accumulating duplicates (the slug is stable per class).
func TestWriteHarnessFindingsSlugsTitleAndOverwrites(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness-findings")
	f := findings.Finding{Title: "Opaque vitest crash!", Body: "v1", Audience: findings.AudienceHarness}
	rec := &recorder{}

	WriteHarnessFindings(dir, "BEH-639", []findings.Finding{f}, rec)
	f.Body = "v2"
	WriteHarnessFindings(dir, "BEH-639", []findings.Finding{f}, rec)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("wrote %d files, want 1 (re-run must overwrite)", len(entries))
	}
	if entries[0].Name() != "opaque-vitest-crash.json" {
		t.Errorf("file name = %q, want a slug of the title", entries[0].Name())
	}
	data, _ := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	var got map[string]any
	_ = json.Unmarshal(data, &got)
	if got["body"] != "v2" {
		t.Errorf("body = %v, want the overwriting v2", got["body"])
	}
}

func TestRoutePartitionsByAudience(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(t.TempDir(), "harness-findings")
	writeDropbox(t, dir, `[
		{"title":"flaky spec","body":"retries","audience":"project"},
		{"title":"sandbox missing deps","body":"libnss3","key":"sandbox-deps","audience":"harness"}
	]`)
	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-900"}}}}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), HarnessDir: harnessDir, Log: rec}.Route(dir, "team-uuid", "BEH-639")

	// project → tracker, and ONLY the project finding.
	if len(filer.calls) != 1 || filer.calls[0].Title != "flaky spec" {
		t.Fatalf("filer calls = %+v, want just the project finding", filer.calls)
	}
	// harness → local dir, never the tracker.
	entries, err := os.ReadDir(harnessDir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "sandbox-deps.json" {
		t.Fatalf("harness dir entries = %v, want just the harness finding", entries)
	}
}

// The default (no audience) routes to the local dir, never the tracker — the
// "nothing leaves the repo" guarantee holds even for a legacy/unclassified dropbox.
func TestRouteDefaultsUnclassifiedToLocalNotTracker(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(t.TempDir(), "harness-findings")
	writeDropbox(t, dir, `[{"title":"legacy finding","body":"no audience field"}]`)
	filer := &fakeFiler{}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), HarnessDir: harnessDir, Log: rec}.Route(dir, "team-uuid", "BEH-639")

	if len(filer.calls) != 0 {
		t.Errorf("unclassified finding must NOT reach the tracker, got %+v", filer.calls)
	}
	entries, err := os.ReadDir(harnessDir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("unclassified finding should be written locally, got %d files", len(entries))
	}
}

// With an upstream sink wired (feedback.upstream = github), harness findings file
// to the public harness repo instead of the local dir, and project findings still
// route to the Consumer's tracker (ADR-0011/BEH-640).
func TestRouteUpstreamsHarnessFindingsToPublicRepo(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(t.TempDir(), "harness-findings")
	writeDropbox(t, dir, `[
		{"title":"flaky spec","body":"retries","audience":"project"},
		{"title":"sandbox missing deps","body":"libnss3","key":"sandbox-deps","audience":"harness"}
	]`)
	projectFiler := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-900"}}}}
	upstreamFiler := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "#12"}}}}
	up := &Upstream{Sink: sink(upstreamFiler, noExisting(), nil), Container: "example-org/agent-harness", Project: "herd"}
	rec := &recorder{}

	Router{Project: sink(projectFiler, noExisting(), nil), Upstream: up, HarnessDir: harnessDir, Log: rec}.Route(dir, "team-uuid", "BEH-639")

	// harness finding → the upstream sink, NOT the local dir.
	if len(upstreamFiler.calls) != 1 || upstreamFiler.calls[0].Title != "sandbox missing deps" {
		t.Fatalf("upstream filer calls = %+v, want just the harness finding", upstreamFiler.calls)
	}
	if _, err := os.Stat(harnessDir); !os.IsNotExist(err) {
		t.Errorf("harness dir should not be written when upstreaming, stat err = %v", err)
	}
	// project finding → the Consumer's tracker.
	if len(projectFiler.calls) != 1 || projectFiler.calls[0].Title != "flaky spec" {
		t.Errorf("project filer calls = %+v, want just the project finding", projectFiler.calls)
	}
}

// The upstream filing is stamped with the reporting-project name (not the worked
// ticket), so a maintainer reading the public repo sees which project reported it
// (ADR-0011 provenance).
func TestRouteUpstreamTagsFilingWithProject(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"opaque crash","body":"x","key":"opaque-crash","audience":"harness"}]`)
	upstreamFiler := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "#12"}}}}
	up := &Upstream{Sink: sink(upstreamFiler, noExisting(), nil), Container: "example-org/agent-harness", Project: "herd"}

	Router{Project: sink(&fakeFiler{}, noExisting(), nil), Upstream: up, HarnessDir: filepath.Join(t.TempDir(), "hf"), Log: &recorder{}}.Route(dir, "team-uuid", "BEH-639")

	if len(upstreamFiler.opts) != 1 || upstreamFiler.opts[0].RelatedKey != "herd" {
		t.Errorf("upstream FileFinding RelatedKey = %+v, want the project name \"herd\"", upstreamFiler.opts)
	}
}

// Cross-project dedup: a harness finding whose key already has an open upstream
// issue is recorded as a project-tagged recurrence on that issue, never re-filed.
func TestRouteUpstreamDedupsByKeyAsProjectTaggedRecurrence(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"sandbox missing deps","body":"libnss3","key":"sandbox-deps","audience":"harness"}]`)
	upstreamFiler := &fakeFiler{}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "#7", Title: "Playwright deps", Key: "sandbox-deps"},
	}}
	rec2 := &fakeRecorder{count: 3}
	up := &Upstream{Sink: sink(upstreamFiler, searcher, rec2), Container: "example-org/agent-harness", Project: "herd"}
	rec := &recorder{}

	Router{Project: sink(&fakeFiler{}, noExisting(), nil), Upstream: up, HarnessDir: filepath.Join(t.TempDir(), "hf"), Log: rec}.Route(dir, "team-uuid", "BEH-639")

	if len(upstreamFiler.calls) != 0 {
		t.Fatalf("expected the recurring key deduped, but %d filed upstream", len(upstreamFiler.calls))
	}
	if len(rec2.bumped) != 1 || rec2.bumped[0] != "#7" {
		t.Errorf("expected a recurrence bump on #7, got %+v", rec2.bumped)
	}
	// The recurrence is tagged with the reporting project, not the ticket.
	if rec2.relatedKeys[0] != "herd" {
		t.Errorf("recurrence relatedKey = %q, want the project name \"herd\"", rec2.relatedKeys[0])
	}
}

func TestFileFilesEachFindingAndNarrates(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[
		{"title":"setup friction","body":"tokens:build not run","kind":"setup"},
		{"title":"opaque error","body":"vitest crash"}
	]`)

	filer := &fakeFiler{results: []fakeResult{
		{issue: tracker.CreatedIssue{Identifier: "BEH-401"}},
		{issue: tracker.CreatedIssue{Identifier: "BEH-402"}},
	}}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 2 {
		t.Fatalf("expected 2 findings filed, got %d", len(filer.calls))
	}
	if filer.calls[0].Title != "setup friction" {
		t.Errorf("first filed = %q", filer.calls[0].Title)
	}
	joined := strings.Join(rec.events, "\n")
	if !strings.Contains(joined, "BEH-401") || !strings.Contains(joined, "BEH-402") {
		t.Errorf("expected both filed identifiers narrated, got: %q", joined)
	}
}

// Dedup: a finding whose key already has an OPEN issue is not filed again —
// it's narrated as already tracked instead. This is the core BEH-410 behaviour.
func TestFileSkipsFindingAlreadyTrackedByOpenIssue(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"Playwright can't run in sandbox","body":"missing deps","key":"sandbox-playwright-missing-deps"}]`)

	filer := &fakeFiler{}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "Storybook unrunnable", Key: "sandbox-playwright-missing-deps"},
	}}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, &fakeRecorder{count: 2}), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Fatalf("expected the duplicate to be skipped, but %d were filed", len(filer.calls))
	}
	joined := strings.Join(rec.events, "\n")
	if !strings.Contains(joined, "recurred (occurrence 2)") || !strings.Contains(joined, "BEH-405") {
		t.Errorf("expected a recurrence narration naming BEH-405, got: %q", joined)
	}
}

// Dedup keys off OPEN issues only: a closed/canceled match must NOT suppress a
// re-file, or a wontfix would permanently mask a real regression after a fix ships.
func TestFileRefilesWhenOnlyMatchIsClosed(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"Playwright regressed again","body":"deps missing","key":"sandbox-playwright-missing-deps"}]`)

	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-500"}}}}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "old one", Key: "sandbox-playwright-missing-deps", Closed: true},
	}}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, nil), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 1 {
		t.Fatalf("expected the finding re-filed past the closed match, got %d filed", len(filer.calls))
	}
	joined := strings.Join(rec.events, "\n")
	if !strings.Contains(joined, "BEH-500") {
		t.Errorf("expected the new issue narrated, got: %q", joined)
	}
}

// Fallback dedup: when a finding carries no explicit key, its normalized title
// is the match key, so a re-surfaced finding with the same title still dedups.
func TestFileDedupsOnTitleWhenNoKey(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"Build OOM-killed at prerender","body":"exit 137"}]`)

	filer := &fakeFiler{}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-407", Title: "build oom-killed at prerender  "},
	}}
	rec := &recorder{}
	bumper := &fakeRecorder{count: 2}

	Router{Project: sink(filer, searcher, bumper), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Fatalf("expected the same-title finding deduped, got %d filed", len(filer.calls))
	}
	if len(bumper.bumped) != 1 || bumper.bumped[0] != "BEH-407" {
		t.Errorf("expected a recurrence bump on BEH-407, got %+v", bumper.bumped)
	}
}

// Dedup is best-effort (ADR-0001): a search failure must degrade to the
// pre-dedup behaviour — file everything, narrate the degradation, never crash.
func TestFileFilesAllWhenSearchFails(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"a","body":"x"},{"title":"b","body":"y"}]`)

	filer := &fakeFiler{}
	searcher := &fakeSearcher{err: errBoom}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, nil), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 2 {
		t.Fatalf("expected both findings filed despite the search failure, got %d", len(filer.calls))
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "dedup search failed") {
		t.Errorf("expected a degraded-dedup narration, got: %v", rec.events)
	}
}

// Within a single dropbox, two findings sharing a key collapse to one filed
// issue — the same dedup applies in-run, not just across runs.
func TestFileDedupsWithinASingleRun(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[
		{"title":"first wording","body":"a","key":"same-class"},
		{"title":"second wording","body":"b","key":"same-class"}
	]`)

	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-600"}}}}
	rec := &recorder{}
	bumper := &fakeRecorder{count: 2}

	Router{Project: sink(filer, noExisting(), bumper), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 1 {
		t.Fatalf("expected the two same-key findings collapsed to one filed, got %d", len(filer.calls))
	}
	if len(bumper.bumped) != 1 || bumper.bumped[0] != "BEH-600" {
		t.Errorf("expected the second narrated as a recurrence on BEH-600, got %+v", bumper.bumped)
	}
}

// The common case: no session dropped a dropbox → file nothing, say nothing.
func TestFileIsSilentWhenNoDropbox(t *testing.T) {
	filer := &fakeFiler{}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), Log: rec}.File(t.TempDir(), "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Errorf("expected nothing filed, got %d", len(filer.calls))
	}
	if len(rec.events) != 0 {
		t.Errorf("expected no narration, got %v", rec.events)
	}
}

// Findings present but no team id resolved → file nothing, narrate why (we can't
// guess the team, and silently dropping findings would hide the gap).
func TestFileSkipsWhenNoTeamID(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"x","body":"y"}]`)
	filer := &fakeFiler{}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), Log: rec}.File(dir, "", "BEH-370")

	if len(filer.calls) != 0 {
		t.Errorf("expected nothing filed without a team id, got %d", len(filer.calls))
	}
	if len(rec.events) != 1 || !strings.Contains(rec.events[0], "no team id") {
		t.Errorf("expected one 'no team id' narration, got %v", rec.events)
	}
}

// A malformed dropbox is degraded to one narration line, never a crash.
func TestFileNarratesUnreadableDropbox(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `{not valid json`)
	filer := &fakeFiler{}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Errorf("expected nothing filed from a bad dropbox, got %d", len(filer.calls))
	}
	if len(rec.events) != 1 || !strings.Contains(rec.events[0], "unreadable") {
		t.Errorf("expected one 'unreadable' narration, got %v", rec.events)
	}
}

// One finding failing to file must not abort the rest.
func TestFileContinuesPastAFilingError(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"first","body":"a"},{"title":"second","body":"b"}]`)
	filer := &fakeFiler{results: []fakeResult{
		{err: errBoom},
		{issue: tracker.CreatedIssue{Identifier: "BEH-402"}},
	}}
	rec := &recorder{}

	Router{Project: sink(filer, noExisting(), nil), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 2 {
		t.Fatalf("expected both findings attempted, got %d", len(filer.calls))
	}
	joined := strings.Join(rec.events, "\n")
	if !strings.Contains(joined, "failed to file") || !strings.Contains(joined, "BEH-402") {
		t.Errorf("expected a failure line and the second filed, got: %q", joined)
	}
}

// ClearDropbox removes a prior run's dropbox so it isn't re-filed: the findings
// dir is reused across runs of the same ticket, and the agent leaves out.json
// untouched when it has no findings. After a clear, File sees nothing to file.
func TestClearDropboxPreventsRefilingStaleFindings(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"from run 1","body":"a"}]`)

	if err := ClearDropbox(dir); err != nil {
		t.Fatalf("ClearDropbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out.json")); !os.IsNotExist(err) {
		t.Fatalf("expected dropbox removed, stat err = %v", err)
	}

	// A second run that drops nothing must file nothing — not run 1's stale finding.
	filer := &fakeFiler{}
	rec := &recorder{}
	Router{Project: sink(filer, noExisting(), nil), Log: rec}.File(dir, "team-uuid", "BEH-370")
	if len(filer.calls) != 0 {
		t.Errorf("expected nothing filed after clear, got %d", len(filer.calls))
	}
	if len(rec.events) != 0 {
		t.Errorf("expected no narration after clear, got %v", rec.events)
	}
}

// Clearing a dir with no dropbox is a no-op, not an error (the common case: a
// first run, or a re-run after the prior run dropped nothing).
func TestClearDropboxIsNoOpWhenAbsent(t *testing.T) {
	if err := ClearDropbox(t.TempDir()); err != nil {
		t.Errorf("ClearDropbox on empty dir = %v, want nil", err)
	}
}

// ClearEmptyDropbox removes a present-but-empty default `[]` dropbox so the
// "absent file = never ran" contract holds after a spending-cap abort: the
// retrospective skill writes out.json as `[]` up front (BEH-536's incremental
// write), so a session capped mid-run leaves that default `[]`, which would
// otherwise read as "ran, found nothing" and suppress the retry (BEH-568).
func TestClearEmptyDropboxRemovesDefaultEmptyArray(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[]`)

	removed, err := ClearEmptyDropbox(dir)
	if err != nil {
		t.Fatalf("ClearEmptyDropbox: %v", err)
	}
	if !removed {
		t.Error("expected removed = true for a default [] dropbox")
	}
	if DropboxExists(dir) {
		t.Error("expected dropbox removed so DropboxExists is false (never-ran contract)")
	}
}

// A spending-cap abort may strike after the session wrote real findings
// incrementally — those must survive so the harness still files them. Only the
// empty default is cleared.
func TestClearEmptyDropboxPreservesRealFindings(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"real friction","body":"detail"}]`)

	removed, err := ClearEmptyDropbox(dir)
	if err != nil {
		t.Fatalf("ClearEmptyDropbox: %v", err)
	}
	if removed {
		t.Error("expected removed = false when the dropbox carries real findings")
	}
	if !DropboxExists(dir) {
		t.Error("expected the dropbox with real findings to be kept")
	}
}

// Clearing an empty dropbox in a dir that has none is a no-op (an abort that
// never started never wrote one).
func TestClearEmptyDropboxIsNoOpWhenAbsent(t *testing.T) {
	removed, err := ClearEmptyDropbox(t.TempDir())
	if err != nil {
		t.Errorf("ClearEmptyDropbox on empty dir = %v, want nil", err)
	}
	if removed {
		t.Error("expected removed = false when there is no dropbox")
	}
}

// DropboxExists is the retrospective tool's ground truth: it reports whether the
// session wrote out.json at all. It owns the dropbox filename so the truth check
// and the filer can never disagree on which file is the dropbox.
func TestDropboxExistsReportsPresence(t *testing.T) {
	dir := t.TempDir()
	if DropboxExists(dir) {
		t.Error("expected absent before the session writes the dropbox")
	}

	writeDropbox(t, dir, `[]`)
	if !DropboxExists(dir) {
		t.Error("expected present once out.json is written (even as [])")
	}
}

// AlreadyFiled feeds a retrospective re-run the set of settled finding classes
// (BEH-539). It returns the team's OPEN filed findings as {key, title}, skipping
// closed ones (a closed finding is no longer a settled class to avoid).
func TestAlreadyFiledReturnsOpenFindingsSkippingClosed(t *testing.T) {
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-529", Title: "Build OOMs", Key: "sandbox-build-oom"},
		{Identifier: "BEH-100", Title: "old closed one", Key: "ancient-class", Closed: true},
	}}
	rec := &recorder{}

	got := Router{Project: sink(nil, searcher, nil), Log: rec}.AlreadyFiled(t.TempDir(), "team-uuid")

	if len(got) != 1 {
		t.Fatalf("expected only the open finding, got %d: %+v", len(got), got)
	}
	if got[0].Key != "sandbox-build-oom" || got[0].Title != "Build OOMs" {
		t.Errorf("unexpected entry: %+v", got[0])
	}
}

// The prior run's dropbox is read (before ClearDropbox wipes it) so classes that
// never reached Linear still count as settled — merged with the Linear set and
// deduped by key so a class in both sources appears once.
func TestAlreadyFiledMergesPriorDropboxAndDedupsByKey(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[
		{"title":"Build OOMs","body":"x","key":"sandbox-build-oom"},
		{"title":"Storybook OOMs","body":"y","key":"sandbox-storybook-oom"}
	]`)
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-529", Title: "Build OOMs", Key: "sandbox-build-oom"},
	}}

	got := Router{Project: sink(nil, searcher, nil), Log: &recorder{}}.AlreadyFiled(dir, "team-uuid")

	keys := map[string]int{}
	for _, f := range got {
		keys[f.Key]++
	}
	if keys["sandbox-build-oom"] != 1 {
		t.Errorf("expected the shared class deduped to one, got %d (%+v)", keys["sandbox-build-oom"], got)
	}
	if keys["sandbox-storybook-oom"] != 1 {
		t.Errorf("expected the dropbox-only class included once, got %d (%+v)", keys["sandbox-storybook-oom"], got)
	}
	if len(got) != 2 {
		t.Errorf("expected exactly two classes after dedup, got %d: %+v", len(got), got)
	}
}

// Best-effort (ADR-0001): a Linear search failure must degrade to the dropbox
// classes alone and narrate, never crash.
func TestAlreadyFiledDegradesToDropboxWhenSearchFails(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"Build OOMs","body":"x","key":"sandbox-build-oom"}]`)
	searcher := &fakeSearcher{err: errBoom}
	rec := &recorder{}

	got := Router{Project: sink(nil, searcher, nil), Log: rec}.AlreadyFiled(dir, "team-uuid")

	if len(got) != 1 || got[0].Key != "sandbox-build-oom" {
		t.Fatalf("expected the dropbox class despite the search failure, got %+v", got)
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "failed") {
		t.Errorf("expected a degraded-lookup narration, got %v", rec.events)
	}
}

// The result is sorted (key, then title) so the injected prompt is
// deterministic across runs regardless of the order Linear returns findings in.
func TestAlreadyFiledSortsDeterministically(t *testing.T) {
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-3", Title: "Z last", Key: "zzz-class"},
		{Identifier: "BEH-1", Title: "A first", Key: "aaa-class"},
		{Identifier: "BEH-2", Title: "mmm title only"},
	}}

	got := Router{Project: sink(nil, searcher, nil), Log: &recorder{}}.AlreadyFiled(t.TempDir(), "team-uuid")

	gotKeys := make([]string, len(got))
	for i, f := range got {
		gotKeys[i] = f.Key
	}
	// Empty key (title-only) sorts before any explicit key, then key ascending.
	want := []string{"", "aaa-class", "zzz-class"}
	if !reflect.DeepEqual(gotKeys, want) {
		t.Errorf("AlreadyFiled not sorted deterministically: got %v, want %v", gotKeys, want)
	}
}

// First run: nothing filed and no prior dropbox → empty, no narration.
func TestAlreadyFiledIsEmptyOnFirstRun(t *testing.T) {
	rec := &recorder{}
	got := Router{Project: sink(nil, noExisting(), nil), Log: rec}.AlreadyFiled(t.TempDir(), "team-uuid")
	if len(got) != 0 {
		t.Errorf("expected nothing already filed on a first run, got %+v", got)
	}
	if len(rec.events) != 0 {
		t.Errorf("expected no narration on a clean first run, got %v", rec.events)
	}
}

// The headline BEH-573 behaviour: a finding whose prose and key DON'T match any
// open issue exactly, but which the semantic matcher reports is the same class,
// is NOT filed as a new issue — the matched issue is bumped as a recurrence.
func TestFileSemanticMatchBumpsInsteadOfFiling(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"review aborted on spend cap yet PR still opened","body":"no verdict","key":"review-spendcap-abort-pushes-pr-without-verdict"}]`)

	filer := &fakeFiler{}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-572", Title: "spending-cap-aborted review still pushes a PR", Key: "review-spending-cap-abort-still-pushes-pr-without-qualitative-review"},
	}}
	matcher := &fakeMatcher{matchTo: "BEH-572"}
	bumper := &fakeRecorder{count: 2}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, bumper), Matcher: matcher, Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Fatalf("expected the reworded duplicate NOT filed, but %d were filed", len(filer.calls))
	}
	if len(bumper.bumped) != 1 || bumper.bumped[0] != "BEH-572" {
		t.Fatalf("expected BEH-572 bumped once as a recurrence, got %v", bumper.bumped)
	}
	joined := strings.Join(rec.events, "\n")
	if !strings.Contains(joined, "recurred") || !strings.Contains(joined, "BEH-572") {
		t.Errorf("expected a recurrence narration naming BEH-572, got: %q", joined)
	}
}

// With a recorder wired, an EXACT key match is also recorded as a recurrence
// (comment-and-bump), not the silent skip — and the fast exact short-circuit is
// preserved, so the semantic matcher is never consulted for an exact hit.
func TestFileExactMatchBumpsAndSkipsSemanticPass(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"Playwright can't run in sandbox","body":"missing deps","key":"sandbox-playwright-missing-deps"}]`)

	filer := &fakeFiler{}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "Storybook unrunnable", Key: "sandbox-playwright-missing-deps"},
	}}
	matcher := &fakeMatcher{matchTo: "BEH-999"} // would mis-match if ever consulted
	bumper := &fakeRecorder{count: 3}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, bumper), Matcher: matcher, Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Fatalf("expected exact dup not filed, got %d filed", len(filer.calls))
	}
	if matcher.calls != 0 {
		t.Errorf("expected the matcher NOT consulted on an exact hit (short-circuit), got %d calls", matcher.calls)
	}
	if len(bumper.bumped) != 1 || bumper.bumped[0] != "BEH-405" {
		t.Fatalf("expected BEH-405 bumped on the exact match, got %v", bumper.bumped)
	}
}

// No-match: when neither the exact key/title nor the semantic matcher matches, the
// finding is filed as a new issue (the matcher returning "" must not block it).
func TestFileFilesNewWhenSemanticReturnsNoMatch(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"a brand new failure class","body":"x"}]`)

	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-700"}}}}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "unrelated open finding"},
	}}
	matcher := &fakeMatcher{matchTo: ""} // explicitly "none of these"
	bumper := &fakeRecorder{}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, bumper), Matcher: matcher, Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 1 {
		t.Fatalf("expected the unmatched finding filed as new, got %d filed", len(filer.calls))
	}
	if len(bumper.bumped) != 0 {
		t.Errorf("expected nothing bumped on a no-match, got %v", bumper.bumped)
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "BEH-700") {
		t.Errorf("expected the new issue narrated, got %v", rec.events)
	}
}

// Best-effort (ADR-0001): a semantic-matcher ERROR must degrade to filing the
// finding (the pre-semantic behaviour) and narrate, never crash or silently drop.
func TestFileFilesWhenSemanticMatcherErrors(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"some finding","body":"x"}]`)

	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-701"}}}}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "an open finding"},
	}}
	matcher := &fakeMatcher{err: errBoom}
	bumper := &fakeRecorder{}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, bumper), Matcher: matcher, Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 1 {
		t.Fatalf("expected the finding filed despite the matcher error, got %d filed", len(filer.calls))
	}
	if len(bumper.bumped) != 0 {
		t.Errorf("expected nothing bumped when the matcher errored, got %v", bumper.bumped)
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "semantic dedup failed") {
		t.Errorf("expected a degraded-semantic narration, got %v", rec.events)
	}
}

// Best-effort: a recorder failure on a confirmed match must NOT fall back to
// filing a duplicate — the match still held, so the finding is skipped with a
// degraded narration. Re-filing on a transient comment error is the worse outcome.
func TestFileSkipsWithoutRefilingWhenRecorderErrors(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"dup","body":"x","key":"same-class"}]`)

	filer := &fakeFiler{}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "tracked", Key: "same-class"},
	}}
	bumper := &fakeRecorder{err: errBoom}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, bumper), Log: rec}.File(dir, "team-uuid", "BEH-370")

	if len(filer.calls) != 0 {
		t.Fatalf("expected no duplicate filed when the recorder errors, got %d filed", len(filer.calls))
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "recurrence not recorded") {
		t.Errorf("expected a degraded-recorder narration, got %v", rec.events)
	}
}

// The matcher is handed the open candidate set to compare against (the thing that
// lets it spot a same-class recurrence at all).
func TestFilePassesOpenFindingsToMatcher(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"new wording","body":"x"}]`)

	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "BEH-702"}}}}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "BEH-405", Title: "open one", Closed: false},
		{Identifier: "BEH-406", Title: "closed one", Closed: true},
	}}
	matcher := &fakeMatcher{matchTo: ""}
	rec := &recorder{}

	Router{Project: sink(filer, searcher, &fakeRecorder{}), Matcher: matcher, Log: rec}.File(dir, "team-uuid", "BEH-370")

	if matcher.calls != 1 {
		t.Fatalf("expected the matcher consulted once, got %d", matcher.calls)
	}
	if len(matcher.lastOpen) != 1 || matcher.lastOpen[0].Identifier != "BEH-405" {
		t.Errorf("expected only the OPEN finding passed as a candidate, got %+v", matcher.lastOpen)
	}
}

var errBoom = boomError("boom")

type boomError string

func (e boomError) Error() string { return string(e) }

// writeHarnessRecord drops a harness-finding artifact into dir as an earlier
// retrospective (of any ticket) would have left it.
func writeHarnessRecord(t *testing.T, dir, relatedKey string, f findings.Finding) {
	t.Helper()
	f.Audience = findings.AudienceHarness
	WriteHarnessFindings(dir, relatedKey, []findings.Finding{f}, &recorder{})
}

// #65: the settled list is global for harness findings. A class another ticket's
// retrospective already wrote to the local artifact dir is passed to this ticket's
// session too, so it reuses that key instead of coining a new one.
func TestAlreadyFiledIncludesLocalHarnessFindingsFromOtherTickets(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "harness-findings")
	writeHarnessRecord(t, harnessDir, "#46", findings.Finding{
		Title: "Host gate re-run reports exit 127 as a red gate", Key: "host-gate-missing-toolchain-reported-as-red-gate",
	})

	got := Router{Project: sink(nil, noExisting(), nil), HarnessDir: harnessDir, Log: &recorder{}}.AlreadyFiled(t.TempDir(), "team-uuid")

	want := []PriorFinding{{Key: "host-gate-missing-toolchain-reported-as-red-gate", Title: "Host gate re-run reports exit 127 as a red gate"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AlreadyFiled = %+v, want the other ticket's harness finding %+v", got, want)
	}
}

// With the upstream sink wired, the open harness findings live in the public repo,
// so that is where the global settled set comes from — closed ones excluded.
func TestAlreadyFiledIncludesOpenUpstreamHarnessFindings(t *testing.T) {
	upstream := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "#7", Title: "Sandbox missing libnss3", Key: "sandbox-deps"},
		{Identifier: "#3", Title: "fixed long ago", Key: "old-class", Closed: true},
	}}
	up := &Upstream{Sink: sink(nil, upstream, nil), Container: "example-org/agent-harness"}

	got := Router{Project: sink(nil, noExisting(), nil), Upstream: up, Log: &recorder{}}.AlreadyFiled(t.TempDir(), "team-uuid")

	want := []PriorFinding{{Key: "sandbox-deps", Title: "Sandbox missing libnss3"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AlreadyFiled = %+v, want only the open upstream finding %+v", got, want)
	}
}

// Best-effort (ADR-0001): an upstream search failure narrates and still returns
// the Project sink's classes.
func TestAlreadyFiledDegradesWhenUpstreamSearchFails(t *testing.T) {
	project := &fakeSearcher{existing: []tracker.ExistingFinding{{Identifier: "BEH-1", Title: "flaky spec", Key: "flaky-spec"}}}
	up := &Upstream{Sink: sink(nil, &fakeSearcher{err: errBoom}, nil), Container: "example-org/agent-harness"}
	rec := &recorder{}

	got := Router{Project: sink(nil, project, nil), Upstream: up, Log: rec}.AlreadyFiled(t.TempDir(), "team-uuid")

	if len(got) != 1 || got[0].Key != "flaky-spec" {
		t.Errorf("AlreadyFiled = %+v, want the project class despite the upstream failure", got)
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "failed") {
		t.Errorf("expected a degraded-lookup narration, got %v", rec.events)
	}
}

// #65 backstop: a new harness finding whose key closely matches an open one (the
// same failure class under a drifted slug) is still written, but flagged as a
// probable duplicate — in the narration and on the artifact itself.
func TestWriteHarnessFindingsFlagsProbableDuplicate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness-findings")
	writeHarnessRecord(t, dir, "#46", findings.Finding{
		Title: "Host gate exit 127 misreported", Key: "host-gate-missing-toolchain-reported-as-red-gate",
	})
	rec := &recorder{}

	WriteHarnessFindings(dir, "#65", []findings.Finding{{
		Title: "Gate re-run without the toolchain reads red", Key: "gate-rerun-missing-toolchain-reported-as-red-gate",
		Audience: findings.AudienceHarness,
	}}, rec)

	data, err := os.ReadFile(filepath.Join(dir, "gate-rerun-missing-toolchain-reported-as-red-gate.json"))
	if err != nil {
		t.Fatalf("the probable duplicate must still be written: %v", err)
	}
	var got map[string]any
	_ = json.Unmarshal(data, &got)
	if got["probable_duplicate_of"] != "host-gate-missing-toolchain-reported-as-red-gate" {
		t.Errorf("probable_duplicate_of = %v, want the open class's key", got["probable_duplicate_of"])
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "probable duplicate of host-gate-missing-toolchain-reported-as-red-gate") {
		t.Errorf("expected a probable-duplicate narration, got %q", rec.events)
	}
}

// The flag fires on a close match only: an unrelated class, and a re-run of the
// SAME class (which overwrites its own file), are not probable duplicates.
func TestWriteHarnessFindingsDoesNotFlagUnrelatedOrSameClass(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "harness-findings")
	writeHarnessRecord(t, dir, "#46", findings.Finding{Title: "Playwright deps missing", Key: "sandbox-playwright-deps"})
	rec := &recorder{}

	WriteHarnessFindings(dir, "#65", []findings.Finding{
		{Title: "Playwright deps missing", Key: "sandbox-playwright-deps", Audience: findings.AudienceHarness},
		{Title: "Retrospective keys drift across tickets", Key: "retro-finding-key-drift", Audience: findings.AudienceHarness},
	}, rec)

	if strings.Contains(strings.Join(rec.events, "\n"), "probable duplicate") {
		t.Errorf("expected no probable-duplicate flag, got %q", rec.events)
	}
	for _, name := range []string{"sandbox-playwright-deps.json", "retro-finding-key-drift.json"} {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		if strings.Contains(string(data), "probable_duplicate_of") {
			t.Errorf("%s carries a probable_duplicate_of flag: %s", name, data)
		}
	}
}

// Upstream, a near-match that the exact key/title pass misses is filed but
// flagged: the narration says so and the issue body names the open issue, so
// the maintainer triaging the public repo sees the likely duplicate.
func TestRouteUpstreamFlagsProbableDuplicateInBody(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[{"title":"Gate re-run without toolchain reads red","body":"exit 127","key":"gate-rerun-missing-toolchain-reported-as-red-gate","audience":"harness"}]`)
	upstreamFiler := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "#80"}}}}
	searcher := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "#64", Title: "Host gate exit 127 misreported", Key: "host-gate-missing-toolchain-reported-as-red-gate"},
	}}
	up := &Upstream{Sink: sink(upstreamFiler, searcher, nil), Container: "example-org/agent-harness", Project: "herd"}
	rec := &recorder{}

	Router{Project: sink(nil, noExisting(), nil), Upstream: up, Log: rec}.Route(dir, "team-uuid", "#65")

	if len(upstreamFiler.calls) != 1 {
		t.Fatalf("the probable duplicate must still be filed, got %d calls", len(upstreamFiler.calls))
	}
	body := upstreamFiler.calls[0].Body
	if !strings.HasPrefix(body, "exit 127") || !strings.Contains(body, "#64") {
		t.Errorf("filed body = %q, want the original body plus a probable-duplicate note naming #64", body)
	}
	if !strings.Contains(strings.Join(rec.events, "\n"), "probable duplicate of #64") {
		t.Errorf("expected a probable-duplicate narration, got %q", rec.events)
	}
}

// The token-overlap test itself: a drifted slug of the same words matches, a
// class sharing only filler words or one generic token does not.
func TestProbablyDuplicate(t *testing.T) {
	cases := []struct {
		a, b findings.Finding
		want bool
	}{
		{findings.Finding{Key: "gate-rerun-missing-toolchain-reported-as-red-gate"}, findings.Finding{Key: "host-gate-missing-toolchain-reported-as-red-gate"}, true},
		{findings.Finding{Title: "Sandbox is missing libnss3 for Playwright"}, findings.Finding{Title: "Playwright: libnss3 missing in the sandbox"}, true},
		{findings.Finding{Key: "sandbox-playwright-deps"}, findings.Finding{Key: "sandbox-build-oom"}, false},
		{findings.Finding{Title: "The gate is red"}, findings.Finding{Title: "The retrospective is slow"}, false},
		{findings.Finding{Key: "same-key"}, findings.Finding{Key: "same-key"}, true},
	}
	for _, c := range cases {
		if got := probablyDuplicate(c.a, c.b.Key, c.b.Title); got != c.want {
			t.Errorf("probablyDuplicate(%+v, %+v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// A local record already flagged as a probable duplicate stays out of the settled
// list: its canonical class is listed, and offering both keys would invite the
// session to keep the drifted one alive.
func TestAlreadyFiledOmitsFlaggedProbableDuplicates(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "harness-findings")
	writeHarnessRecord(t, harnessDir, "#46", findings.Finding{
		Title: "Host gate exit 127 misreported", Key: "host-gate-missing-toolchain-reported-as-red-gate",
	})
	writeHarnessRecord(t, harnessDir, "#50", findings.Finding{
		Title: "Gate re-run without the toolchain reads red", Key: "gate-rerun-missing-toolchain-reported-as-red-gate",
	})

	got := Router{Project: sink(nil, noExisting(), nil), HarnessDir: harnessDir, Log: &recorder{}}.AlreadyFiled(t.TempDir(), "team-uuid")

	want := []PriorFinding{{Key: "host-gate-missing-toolchain-reported-as-red-gate", Title: "Host gate exit 127 misreported"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AlreadyFiled = %+v, want only the canonical class %+v", got, want)
	}
}

// ADR-0033: the router marks a new finding Ready unless the session flagged it
// needs_human or it reads as a probable duplicate of an open one — both cases a
// person should look at before an agent spends a run on it.
func TestFileMarksReadyUnlessNeedsHumanOrProbableDuplicate(t *testing.T) {
	dir := t.TempDir()
	writeDropbox(t, dir, `[
		{"title":"Fail make check when a guard is missing","body":"x","key":"check-guard-missing"},
		{"title":"Pick a merge-queue strategy","body":"y","key":"merge-queue-strategy","needs_human":true},
		{"title":"Gate re-run without the toolchain reads red","body":"z","key":"gate-rerun-missing-toolchain-reported-as-red-gate"}
	]`)
	filer := &fakeFiler{}
	open := &fakeSearcher{existing: []tracker.ExistingFinding{{
		Identifier: "#46", Title: "Host gate exit 127 misreported", Key: "host-gate-missing-toolchain-reported-as-red-gate",
	}}}

	Router{Project: sink(filer, open, nil), Log: &recorder{}}.File(dir, "acme/widgets", "#99")

	if len(filer.opts) != 3 {
		t.Fatalf("expected 3 findings filed, got %d", len(filer.opts))
	}
	if want := []bool{true, false, false}; filer.opts[0].Ready != want[0] || filer.opts[1].Ready != want[1] || filer.opts[2].Ready != want[2] {
		t.Errorf("Ready = [%v %v %v], want %v", filer.opts[0].Ready, filer.opts[1].Ready, filer.opts[2].Ready, want)
	}
}

// A finding the host writes with WriteDropbox files like one a session dropped,
// needs_human and dedup key intact (#125).
func TestWriteDropboxFilesThroughTheRouter(t *testing.T) {
	dir := t.TempDir()
	want := findings.Finding{Title: "base is red", Body: "b", Audience: findings.AudienceProject, Key: "base-gates-red", NeedsHuman: true}
	if err := WriteDropbox(dir, []findings.Finding{want}); err != nil {
		t.Fatalf("WriteDropbox: %v", err)
	}

	filer := &fakeFiler{}
	Router{Project: sink(filer, noExisting(), nil), Log: &recorder{}}.File(dir, "team-uuid", "#125")

	if len(filer.calls) != 1 || filer.calls[0].Key != want.Key || filer.calls[0].Title != want.Title {
		t.Fatalf("filed %+v, want the written finding", filer.calls)
	}
	if filer.opts[0].Ready {
		t.Error("a needs_human finding must not be filed agent-ready (ADR-0033)")
	}
}

// Every finding the harness files carries a footer naming the harness build that
// observed it (#395), so the session that later picks the ticket up can run
// `git log <sha>..origin/main` instead of re-deriving whether the premise still
// holds. Both sinks get it: the Consumer's tracker and the public harness repo.
func TestFileStampsObservingBuildOnTheBody(t *testing.T) {
	defer func(v, c string) { version.Version, version.Commit = v, c }(version.Version, version.Commit)
	version.Version, version.Commit = "v9.8.7", "abc1234"

	dir := t.TempDir()
	writeDropbox(t, dir, `[
		{"title":"flaky spec","body":"retries","audience":"project"},
		{"title":"worktree reclaimed mid-retrospective","body":"reaped early","key":"worktree-reclaimed","audience":"harness"}
	]`)
	projectFiler := &fakeFiler{}
	upstreamFiler := &fakeFiler{}
	up := &Upstream{Sink: sink(upstreamFiler, noExisting(), nil), Container: "example-org/agent-harness", Project: "herd"}

	Router{Project: sink(projectFiler, noExisting(), nil), Upstream: up, Log: &recorder{}}.Route(dir, "team-uuid", "BEH-639")

	const footer = "Observed by agent-harness v9.8.7 (abc1234)"
	for name, calls := range map[string][]findings.Finding{"project": projectFiler.calls, "upstream": upstreamFiler.calls} {
		if len(calls) != 1 {
			t.Fatalf("%s filer calls = %d, want 1", name, len(calls))
		}
		body := calls[0].Body
		lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
		if !strings.Contains(lines[len(lines)-1], footer) {
			t.Errorf("%s body = %q, want it to end in a %q footer", name, body, footer)
		}
		if !strings.HasPrefix(body, map[string]string{"project": "retries", "upstream": "reaped early"}[name]) {
			t.Errorf("%s body = %q, want the finding's own body kept ahead of the footer", name, body)
		}
	}
}

// followUpDropbox writes fs as the host does for a session's follow-ups.
func followUpDropbox(t *testing.T, worked string, titles ...string) string {
	t.Helper()
	dir := t.TempDir()
	var fs []findings.Finding
	for _, title := range titles {
		fs = append(fs, findings.Finding{
			Title: title, Body: "b\n\n" + findings.FollowUpFooter(worked),
			Audience: findings.AudienceProject, Kind: findings.KindFollowUp, NeedsHuman: true,
		})
	}
	if err := WriteDropbox(dir, fs); err != nil {
		t.Fatalf("WriteDropbox: %v", err)
	}
	return dir
}

// #491: the first session of #491 asked for a follow-up and the harness filed it
// as #492. The resumed session asked for it again under a reworded title. The
// filer saw the probable duplicate and filed a second ticket anyway, flagged. A
// follow-up that reads as a twin of an open follow-up of the same ticket is now
// skipped and the skip narrated.
func TestFileSkipsAFollowUpTheSameTicketAlreadyFiled(t *testing.T) {
	dir := followUpDropbox(t, "#491", "Move the PR loop onto the tracker port")
	filer, rec := &fakeFiler{}, &recorder{}
	open := &fakeSearcher{existing: []tracker.ExistingFinding{{
		Identifier: "#492", Title: "Move the PR loop onto the new tracker port", FollowUpOf: "#491",
	}}}

	Router{Project: sink(filer, open, nil), Log: rec}.File(dir, "acme/widgets", "#491")

	if len(filer.calls) != 0 {
		t.Fatalf("filed %+v, want the twin of #492 skipped", filer.calls)
	}
	got := strings.Join(rec.events, "\n")
	if !strings.Contains(got, "already filed for #491 as #492") || strings.Contains(got, "filing anyway") {
		t.Errorf("events = %s, want the skip narrated", got)
	}
}

// A follow-up that reads as a probable duplicate of a ticket not filed as this
// ticket's follow-up still files, flagged, as before #491: the heuristic may be
// wrong, and only the same parent makes a twin likely.
func TestFileFlagsAFollowUpThatMatchesAnUnrelatedTicket(t *testing.T) {
	for name, parent := range map[string]string{"another ticket's follow-up": "#300", "a finding": ""} {
		t.Run(name, func(t *testing.T) {
			dir := followUpDropbox(t, "#491", "Move the PR loop onto the tracker port")
			filer, rec := &fakeFiler{}, &recorder{}
			open := &fakeSearcher{existing: []tracker.ExistingFinding{{
				Identifier: "#301", Title: "Move the PR loop onto the new tracker port", FollowUpOf: parent,
			}}}

			Router{Project: sink(filer, open, nil), Log: rec}.File(dir, "acme/widgets", "#491")

			if len(filer.calls) != 1 || !strings.Contains(filer.calls[0].Body, "Probable duplicate of #301") {
				t.Fatalf("filed %+v, want it filed and flagged", filer.calls)
			}
			if got := strings.Join(rec.events, "\n"); !strings.Contains(got, "filing anyway, flagged") {
				t.Errorf("events = %s, want the flag narrated", got)
			}
		})
	}
}

// A follow-up of this ticket that is no twin of the new one does not stop it, and
// a retrospective finding that reads like this ticket's follow-up is no follow-up:
// both file.
func TestFileFilesPastAnUnlikeFollowUpOfTheSameTicket(t *testing.T) {
	dir := followUpDropbox(t, "#491", "Document the new port in DESIGN.md")
	filer := &fakeFiler{}
	open := &fakeSearcher{existing: []tracker.ExistingFinding{{
		Identifier: "#492", Title: "Move the PR loop onto the new tracker port", FollowUpOf: "#491",
	}}}

	Router{Project: sink(filer, open, nil), Log: &recorder{}}.File(dir, "acme/widgets", "#491")
	if len(filer.calls) != 1 {
		t.Fatalf("filed %d, want the unlike follow-up filed", len(filer.calls))
	}

	retro := t.TempDir()
	writeDropbox(t, retro, `[{"title":"Move the PR loop onto the tracker port","body":"x","audience":"project"}]`)
	filer = &fakeFiler{}
	Router{Project: sink(filer, open, nil), Log: &recorder{}}.File(retro, "acme/widgets", "#491")
	if len(filer.calls) != 1 {
		t.Fatalf("filed %d, want a non-follow-up finding filed, flagged", len(filer.calls))
	}
}

// FollowUpsOf lists the titles of the open follow-ups filed for a ticket, for its
// next implementation session's prompt (#491): not another ticket's follow-ups,
// not a finding, not a closed one.
func TestFollowUpsOfListsTheTicketsOpenFollowUps(t *testing.T) {
	open := &fakeSearcher{existing: []tracker.ExistingFinding{
		{Identifier: "#492", Title: "Move the PR loop onto the new tracker port", FollowUpOf: "#491"},
		{Identifier: "#493", Title: "Another ticket's half", FollowUpOf: "#300"},
		{Identifier: "#494", Title: "A retrospective finding"},
		{Identifier: "#495", Title: "Closed half", FollowUpOf: "#491", Closed: true},
		{Identifier: "#496", Title: "Document the port", FollowUpOf: "#491"},
	}}

	got := Router{Project: sink(nil, open, nil), Log: &recorder{}}.FollowUpsOf("acme/widgets", "#491")

	want := []string{"Move the PR loop onto the new tracker port", "Document the port"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FollowUpsOf = %q, want %q", got, want)
	}
}

// A failed search narrates and lists none: the filer's skip still guards (ADR-0001).
func TestFollowUpsOfDegradesWhenSearchFails(t *testing.T) {
	rec := &recorder{}
	got := Router{Project: sink(nil, &fakeSearcher{err: errors.New("boom")}, nil), Log: rec}.FollowUpsOf("acme/widgets", "#491")
	if len(got) != 0 || !strings.Contains(strings.Join(rec.events, "\n"), "boom") {
		t.Errorf("FollowUpsOf = %q, events = %q, want none and the failure narrated", got, rec.events)
	}
}

// Two twin follow-ups in one marker file once: the first registers as this
// ticket's follow-up for the second to match.
func TestFileSkipsATwinFollowUpWithinOneMarker(t *testing.T) {
	dir := followUpDropbox(t, "#491", "Move the PR loop onto the new tracker port", "Move the PR loop onto the tracker port")
	filer := &fakeFiler{results: []fakeResult{{issue: tracker.CreatedIssue{Identifier: "#492"}}}}

	Router{Project: sink(filer, noExisting(), nil), Log: &recorder{}}.File(dir, "acme/widgets", "#491")

	if len(filer.calls) != 1 {
		t.Fatalf("filed %d, want the twin skipped", len(filer.calls))
	}
}
