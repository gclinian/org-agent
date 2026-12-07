package ports

import (
	"context"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// SupervisorInput is one message from somebody who may dispatch work.
type SupervisorInput struct {
	// Sender is the supervisor (boss or manager) who wrote Text.
	Sender domain.Employee
	// Team is everyone Sender may dispatch to.
	Team []domain.Employee
	// Text is the message (already transcribed when it was voice).
	Text string
	// History is the recent exchange between Sender and this agent before
	// Text, oldest first: plain user and assistant turns, no tool calls. It
	// is what makes the answer to a clarifying question understandable.
	History []domain.ChatMessage
	// RecentTasks are Sender's latest dispatched tasks, newest first, so the
	// agent can answer progress questions.
	RecentTasks []domain.Task
	// Now is the current time in the organisation's time zone.
	Now time.Time
}

// DispatchPlan is one task the supervisor agent decided to hand out.
type DispatchPlan struct {
	// AssigneeID is always a member of SupervisorInput.Team.
	AssigneeID string
	// Title is a short task title.
	Title string
	// Instructions is the full brief for the assignee's agent.
	Instructions string
}

// SupervisorPlan is the supervisor agent's decision. Dispatches may be empty
// (a question, a progress inquiry, an unknown assignee); Reply is then the
// answer to send. When Dispatches is non-empty Reply may be empty and the
// orchestrator writes the acknowledgement itself.
type SupervisorPlan struct {
	Dispatches []DispatchPlan
	Reply      string
}

// ReportInput is everything needed to summarise a closed task.
type ReportInput struct {
	Task     domain.Task
	Assigner domain.Employee
	Assignee domain.Employee
	Now      time.Time
}

// SupervisorAgent is the boss-facing agent: it turns free text into dispatch
// decisions (intent parsing + assignee matching) and summarises finished work.
type SupervisorAgent interface {
	Plan(ctx context.Context, in SupervisorInput) (*SupervisorPlan, error)
	// BuildReport produces the structured closing report for the assigner.
	// It works for COMPLETED and FAILED tasks.
	BuildReport(ctx context.Context, in ReportInput) (domain.TaskReport, error)
}

// DraftInput asks an employee agent to work on a task. On a first draft
// Task.Transcript is empty; on a redraft Task carries the previous Draft,
// Transcript and the Feedback to address.
type DraftInput struct {
	Task     domain.Task
	Assigner domain.Employee
	Assignee domain.Employee
	Now      time.Time
}

// ToolTrace records one tool call an agent made while drafting.
type ToolTrace struct {
	Name      string        `json:"name"`
	Arguments string        `json:"arguments"`
	Summary   string        `json:"summary,omitempty"`
	Error     string        `json:"error,omitempty"`
	Duration  time.Duration `json:"duration_ns"`
}

// DraftOutput is the result of one drafting run.
type DraftOutput struct {
	// Draft is the proposal, with PlannedActions filled in for every side
	// effect that must wait for approval.
	Draft domain.Draft
	// Transcript is the complete conversation to persist with the task.
	Transcript []domain.ChatMessage
	// Trace lists the tool calls made during this run, in order.
	Trace []ToolTrace
}

// EmployeeAgent is an employee's personal agent: it runs the tool-calling
// loop with read-only tools and produces a Draft for human approval.
type EmployeeAgent interface {
	Draft(ctx context.Context, in DraftInput) (*DraftOutput, error)
}

// ---- Prompt protocol -------------------------------------------------------
// Agents talk to the model through two terminal functions and mark a few
// machine-readable blocks in their system prompts. The names are fixed here
// so agents and LLM test doubles agree on them.

const (
	// FuncDispatchTask is the function the supervisor model calls once per
	// task to hand out. Its arguments are DispatchTaskArgs.
	FuncDispatchTask = "dispatch_task"
	// FuncSubmitDraft is the function the employee model calls exactly once
	// to finish drafting. Its arguments are SubmitDraftArgs.
	FuncSubmitDraft = "submit_draft"

	// TagTeamRoster wraps a JSON []RosterEntry in the supervisor's system prompt.
	TagTeamRoster = "team_roster"
	// TagCurrentTime wraps the current time (RFC 3339) in every system prompt.
	TagCurrentTime = "current_time"
	// TagAssignee wraps a JSON RosterEntry of the task's assignee in the
	// employee agent's system prompt.
	TagAssignee = "assignee"
	// TagRecentTasks wraps a JSON []TaskBrief (newest first) in the
	// supervisor's system prompt, for answering progress questions.
	TagRecentTasks = "recent_tasks"
	// TagFeedback wraps the reviewer's feedback, verbatim, in the user
	// message that asks the employee agent's model for a redraft. It keeps
	// the reviewer's words apart from the instructions around them.
	TagFeedback = "reviewer_feedback"
	// TagSystemNotice wraps, in the user message that asks for a redraft, a
	// notice the service wrote itself (domain.FeedbackFromSystem): the
	// assignee APPROVED the draft, but its planned action could not be
	// carried out any more (for example the slot was taken meanwhile). It is
	// used instead of TagFeedback, so a model never mistakes the notice for
	// the assignee's opinion.
	TagSystemNotice = "system_notice"
)

// TaskBrief is how a task is presented to the supervisor model.
type TaskBrief struct {
	ID          string `json:"id"`
	ShortID     string `json:"short_id"`
	Title       string `json:"title"`
	Assignee    string `json:"assignee"`
	Status      string `json:"status"`
	StatusLabel string `json:"status_label"`
	UpdatedAt   string `json:"updated_at"`
}

// RosterEntry is how a team member is presented to the model.
type RosterEntry struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Aliases    []string `json:"aliases,omitempty"`
	Title      string   `json:"title,omitempty"`
	Department string   `json:"department,omitempty"`
}

// DispatchTaskArgs are the arguments of FuncDispatchTask.
type DispatchTaskArgs struct {
	// AssigneeID is the roster ID of the assignee, when the model knows it.
	AssigneeID string `json:"assignee_id,omitempty"`
	// AssigneeName is the assignee as the supervisor named them ("小明").
	AssigneeName string `json:"assignee_name"`
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
}

// SlotArgs is a time interval as the model writes it: RFC 3339 timestamps
// with a UTC offset.
type SlotArgs struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// MeetingArgs is a proposed meeting as the model writes it. Start and End
// are RFC 3339 timestamps with a UTC offset. Alternatives are other slots
// that would also work; they become domain.Draft.AlternativeSlots.
type MeetingArgs struct {
	Title        string     `json:"title"`
	Start        string     `json:"start"`
	End          string     `json:"end"`
	Attendees    []string   `json:"attendees,omitempty"`
	Location     string     `json:"location,omitempty"`
	Agenda       string     `json:"agenda,omitempty"`
	Alternatives []SlotArgs `json:"alternatives,omitempty"`
}

// SubmitDraftArgs are the arguments of FuncSubmitDraft.
type SubmitDraftArgs struct {
	Summary  string               `json:"summary"`
	Sections []domain.CardSection `json:"sections,omitempty"`
	Meeting  *MeetingArgs         `json:"meeting,omitempty"`
	Notes    string               `json:"notes,omitempty"`
}

// WrapTag renders body inside <tag>…</tag> on its own lines.
func WrapTag(tag, body string) string {
	return "<" + tag + ">\n" + body + "\n</" + tag + ">"
}

// ExtractTag returns the trimmed text between the first <tag> and the
// following </tag> in text.
func ExtractTag(text, tag string) (string, bool) {
	open, closing := "<"+tag+">", "</"+tag+">"
	i := strings.Index(text, open)
	if i < 0 {
		return "", false
	}
	rest := text[i+len(open):]
	j := strings.Index(rest, closing)
	if j < 0 {
		return "", false
	}
	return strings.TrimSpace(rest[:j]), true
}
