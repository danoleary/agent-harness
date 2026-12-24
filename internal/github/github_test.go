package github

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// call records one transport invocation so tests can assert the adapter issued
// the right REST request (method + path + body).
type call struct {
	method string
	path   string
	body   any
}

// fakeTransport returns a Transport that replays canned JSON keyed by
// "<METHOD> <path>", recording every call. An unmapped call is a test failure
// (surfaced as a transport error) so a test that forgets to stub a request fails
// loudly rather than silently parsing null.
func fakeTransport(responses map[string]any) (Transport, *[]call) {
	calls := &[]call{}
	tr := func(method, path string, body any) (json.RawMessage, error) {
		*calls = append(*calls, call{method: method, path: path, body: body})
		resp, ok := responses[method+" "+path]
		if !ok {
			return nil, fmt.Errorf("unexpected transport call: %s %s", method, path)
		}
		b, err := json.Marshal(resp)
		if err != nil {
			return nil, err
		}
		return b, nil
	}
	return tr, calls
}

// TestFetchTicketMapsIssue is the tracer bullet: the GitHub adapter resolves a
// #number Key to the harness ticket shape via one issues GET. It pins that the
// Key is opaque (accepts "#42") and normalises to the bare number in the path.
func TestFetchTicketMapsIssue(t *testing.T) {
	tr, calls := fakeTransport(map[string]any{
		"GET /repos/acme/widgets/issues/42": map[string]any{
			"number":     42,
			"title":      "Fix the thing",
			"body":       "Do the work",
			"html_url":   "https://github.com/acme/widgets/issues/42",
			"created_at": "2026-11-14T03:40:00Z",
		},
	})
	c := NewClient(tr, "acme", "widgets", Options{})

	got, err := c.FetchTicket("#42")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Identifier != "#42" {
		t.Errorf("Identifier = %q, want #42", got.Identifier)
	}
	if got.Title != "Fix the thing" {
		t.Errorf("Title = %q, want %q", got.Title, "Fix the thing")
	}
	if got.Description != "Do the work" {
		t.Errorf("Description = %q, want %q", got.Description, "Do the work")
	}
	if got.URL != "https://github.com/acme/widgets/issues/42" {
		t.Errorf("URL = %q", got.URL)
	}
	if got.TeamID != "acme/widgets" {
		t.Errorf("TeamID = %q, want acme/widgets", got.TeamID)
	}
	// #335: the filed time bounds the scan for commits that landed since.
	if want := time.Date(2026, 11, 14, 3, 40, 0, 0, time.UTC); !got.Created.Equal(want) {
		t.Errorf("Created = %v, want %v", got.Created, want)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected exactly one transport call, got %d: %+v", len(*calls), *calls)
	}
	if (*calls)[0].method != "GET" || (*calls)[0].path != "/repos/acme/widgets/issues/42" {
		t.Errorf("call = %s %s, want GET /repos/acme/widgets/issues/42", (*calls)[0].method, (*calls)[0].path)
	}
}

// #498: each child carries whether GitHub reports it completed, so an umbrella
// whose children all merged is not dispatched. Only a closed issue closed as
// completed (or closed before GitHub recorded a reason) is done: an open one, or
// one closed as not planned or as a duplicate, is not.
func TestFetchTicketReadsWhetherEachChildIsDone(t *testing.T) {
	tr, _ := fakeTransport(map[string]any{
		"GET /repos/acme/widgets/issues/10": map[string]any{
			"number": 10, "title": "Umbrella",
			"body": "- [ ] #41\n- [ ] #42\n- [ ] #43\n- [ ] #44\n- [ ] #45\n",
		},
		"GET /repos/acme/widgets/issues/41": map[string]any{"number": 41, "state": "closed", "state_reason": "completed"},
		"GET /repos/acme/widgets/issues/42": map[string]any{"number": 42, "state": "closed"},
		"GET /repos/acme/widgets/issues/43": map[string]any{"number": 43, "state": "open"},
		"GET /repos/acme/widgets/issues/44": map[string]any{"number": 44, "state": "closed", "state_reason": "not_planned"},
		"GET /repos/acme/widgets/issues/45": map[string]any{"number": 45, "state": "closed", "state_reason": "duplicate"},
	})
	got, err := NewClient(tr, "acme", "widgets", Options{}).FetchTicket("#10")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var done []bool
	for _, s := range got.SubIssues {
		done = append(done, s.Done)
	}
	if want := []bool{true, true, false, false, false}; !reflect.DeepEqual(done, want) {
		t.Errorf("Done = %v, want %v", done, want)
	}
}

// TestFetchTicketPullsTaskListChildren pins the LCD child normalisation: an
// umbrella issue's task-list checkbox lines (`- [ ] #45`) are followed to their
// child issues and inlined as SubIssues, mirroring how the Linear adapter inlines
// sub-issues (BEH-619) so a sandboxed session never reaches GitHub. A bare `#99`
// in prose is NOT a task-list item and must not become a child (it is read only to
// see whether it is an open prerequisite PR, #82 — here it is a plain issue).
func TestFetchTicketPullsTaskListChildren(t *testing.T) {
	tr, _ := fakeTransport(map[string]any{
		"GET /repos/acme/widgets/issues/10": map[string]any{
			"number": 10,
			"title":  "Umbrella",
			"body":   "Do these:\n- [ ] #45\n- [x] #46 done\n\nSee also #99 inline in prose.",
		},
		"GET /repos/acme/widgets/issues/45": map[string]any{"number": 45, "title": "Child A", "body": "body a"},
		"GET /repos/acme/widgets/issues/46": map[string]any{"number": 46, "title": "Child B", "body": "body b"},
		"GET /repos/acme/widgets/issues/99": map[string]any{"number": 99, "title": "Mention", "state": "open"},
	})
	c := NewClient(tr, "acme", "widgets", Options{})

	got, err := c.FetchTicket("#10")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got.SubIssues) != 2 {
		t.Fatalf("expected 2 task-list children (#45, #46), got %d: %+v", len(got.SubIssues), got.SubIssues)
	}
	if got.SubIssues[0].Identifier != "#45" || got.SubIssues[0].Title != "Child A" || got.SubIssues[0].Description != "body a" {
		t.Errorf("child[0] = %+v, want #45/Child A/body a", got.SubIssues[0])
	}
	if got.SubIssues[1].Identifier != "#46" || got.SubIssues[1].Title != "Child B" {
		t.Errorf("child[1] = %+v, want #46/Child B", got.SubIssues[1])
	}
}
