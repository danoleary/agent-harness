package stream

import "encoding/json"

// BackgroundTasks follows the session's background runs through the stream, to
// say which of them the session ended on (#501). A headless (`claude -p`)
// session ends at its last end_turn: nothing wakes it again. The pinned CLI kills
// a background shell still running then after a 5 s grace ("print wind-down:
// killing background shell"), and a run still going at stream close at teardown.
// So a session that ends its turn to wait for a run's completion notice exits 0
// with the run killed and its result lost. In #501 that run was the rebasefix
// session's test of its resolution.
//
// The CLI reports a task in system events: task_started (is_backgrounded false
// for a foreground call, which a later task_updated patch.is_backgrounded true
// moves to the background, as the 600 s foreground limit does), task_updated
// (patch.status pending, running, completed, failed, killed or paused) and
// task_notification (status completed, failed or stopped). Only a local_bash
// run or a local_agent subagent is followed: an ambient task is the CLI's own
// housekeeping, and the other kinds (a workflow, an MCP or remote task, a
// monitor) are not work the session tests with.
//
// A run is lost when it was killed or stopped and the session took no turn
// after (a session that stopped its own run reads the result and carries on), or
// when it was in the background and never ended at all. A completed or failed
// run is the session's to read, whenever it ends.
type BackgroundTasks struct {
	tasks map[string]*bgTask
	order []string
}

type bgTask struct {
	description  string
	backgrounded bool
	ended        bool
	// unseen marks a run killed or stopped with no assistant turn after it.
	unseen bool
}

// followedTaskTypes are the task kinds whose loss leaves the session's work
// unverified.
var followedTaskTypes = map[string]bool{"local_bash": true, "local_agent": true}

type taskEvent struct {
	Type           string `json:"type"`
	Subtype        string `json:"subtype"`
	TaskID         string `json:"task_id"`
	Description    string `json:"description"`
	TaskType       string `json:"task_type"`
	IsBackgrounded bool   `json:"is_backgrounded"`
	Ambient        bool   `json:"ambient"`
	Status         string `json:"status"`
	Patch          struct {
		Status         string `json:"status"`
		IsBackgrounded *bool  `json:"is_backgrounded"`
	} `json:"patch"`
}

// Observe moves the tasks one stream-json line reports on. A malformed line
// moves nothing.
func (b *BackgroundTasks) Observe(line string) {
	var e taskEvent
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return
	}
	if e.Type == "assistant" {
		for _, t := range b.tasks {
			t.unseen = false
		}
		return
	}
	if e.Type != "system" {
		return
	}
	if e.Subtype == "task_started" {
		if !followedTaskTypes[e.TaskType] || e.Ambient {
			return
		}
		if b.tasks == nil {
			b.tasks = map[string]*bgTask{}
		}
		if _, ok := b.tasks[e.TaskID]; !ok {
			b.order = append(b.order, e.TaskID)
		}
		b.tasks[e.TaskID] = &bgTask{description: e.Description, backgrounded: e.IsBackgrounded}
		return
	}
	t, ok := b.tasks[e.TaskID]
	if !ok {
		return
	}
	switch e.Subtype {
	case "task_updated":
		if e.Patch.IsBackgrounded != nil {
			t.backgrounded = *e.Patch.IsBackgrounded
		}
		t.end(e.Patch.Status)
	case "task_notification":
		t.end(e.Status)
	}
}

// end records a task's status: completed or failed ends it, killed or stopped
// ends it unseen.
func (t *bgTask) end(status string) {
	switch status {
	case "completed", "failed":
		t.ended, t.unseen = true, false
	case "killed", "stopped":
		t.ended, t.unseen = true, true
	}
}

// LostAtEnd is the description of each run the session ended on, in the order
// they started: killed or stopped with no turn of the session's after it, or
// still in the background when the stream closed. None when every run the
// session started ended where it could read it.
func (b *BackgroundTasks) LostAtEnd() []string {
	var lost []string
	for _, id := range b.order {
		t := b.tasks[id]
		if t.unseen || (t.backgrounded && !t.ended) {
			lost = append(lost, t.description)
		}
	}
	return lost
}
