package domain

import (
	"encoding/json"
	"time"
)

// CardSection is a titled bullet list shown on cards and reports,
// e.g. {Title: "報價重點", Items: [...]}.
type CardSection struct {
	Title string   `json:"title"`
	Items []string `json:"items"`
}

// MeetingProposal is a meeting an agent suggests. Its JSON form is also the
// argument object of the calendar_create_meeting tool.
type MeetingProposal struct {
	Title     string    `json:"title"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Attendees []string  `json:"attendees,omitempty"`
	Location  string    `json:"location,omitempty"`
	Agenda    string    `json:"agenda,omitempty"`
}

// PlannedAction is a side-effecting tool call an agent wants to make. It is
// never executed while drafting: the orchestrator runs it only after the
// assignee approves the draft that contains it.
type PlannedAction struct {
	Tool        string          `json:"tool"`
	Arguments   json.RawMessage `json:"arguments"`
	Description string          `json:"description"`
}

// Draft is what an employee agent proposes for a task: its findings plus the
// actions to perform once a human approves.
type Draft struct {
	Summary  string           `json:"summary"`
	Sections []CardSection    `json:"sections,omitempty"`
	Meeting  *MeetingProposal `json:"meeting,omitempty"`
	// AlternativeSlots are other meeting slots that would also work. They are
	// shown on the approval card, so the reviewer can ask for one of them, and
	// never in the closing report.
	AlternativeSlots []TimeSlot `json:"alternative_slots,omitempty"`
	// Notes are the agent's caveats for the reviewer: data it could not find,
	// why it proposes something other than what was asked.
	Notes          string          `json:"notes,omitempty"`
	PlannedActions []PlannedAction `json:"planned_actions,omitempty"`
}

// ActionResult records one executed PlannedAction.
type ActionResult struct {
	Tool string `json:"tool"`
	// Summary is a one-line, human-readable outcome ("已建立會議…").
	Summary    string          `json:"summary"`
	Output     json.RawMessage `json:"output,omitempty"`
	ExecutedAt time.Time       `json:"executed_at"`
}

// TaskResult is the outcome of an approved task.
type TaskResult struct {
	Actions []ActionResult `json:"actions,omitempty"`
}
