package domain

import (
	"encoding/json"
	"time"
)

// TaskStatus is a state of the task state machine.
//
//	DISPATCHED ─claim→ IN_PROGRESS ─draft→ WAITING_APPROVAL ─approve→ APPROVED ─actions→ COMPLETED
//	                       ▲                     │ reject
//	                       └─claim─ REVISING ◀─feedback─ REVISION_REQUESTED
//
// APPROVED may also fall back to REVISING: when an approved action turns out
// to be impossible by the time it runs (the proposed slot was taken or is
// already past), the agent redrafts instead of the task failing. Every
// non-terminal state may also move to FAILED.
type TaskStatus string

const (
	// StatusDispatched: created by the supervisor, queued for the assignee's agent.
	StatusDispatched TaskStatus = "DISPATCHED"
	// StatusInProgress: an employee agent holds the lease and is drafting.
	StatusInProgress TaskStatus = "IN_PROGRESS"
	// StatusWaitingApproval: a draft exists and its approval card is with the assignee.
	StatusWaitingApproval TaskStatus = "WAITING_APPROVAL"
	// StatusRevisionRequested: the assignee clicked "reject"; waiting for their feedback text.
	StatusRevisionRequested TaskStatus = "REVISION_REQUESTED"
	// StatusRevising: feedback received, queued for the agent to redraft.
	StatusRevising TaskStatus = "REVISING"
	// StatusApproved: the assignee approved; planned actions are being executed.
	StatusApproved TaskStatus = "APPROVED"
	// StatusCompleted: planned actions done; terminal.
	StatusCompleted TaskStatus = "COMPLETED"
	// StatusFailed: gave up after retries; terminal.
	StatusFailed TaskStatus = "FAILED"
)

var transitions = map[TaskStatus][]TaskStatus{
	StatusDispatched:        {StatusInProgress, StatusFailed},
	StatusInProgress:        {StatusWaitingApproval, StatusDispatched, StatusRevising, StatusFailed},
	StatusWaitingApproval:   {StatusApproved, StatusRevisionRequested, StatusRevising, StatusFailed},
	StatusRevisionRequested: {StatusRevising, StatusFailed},
	StatusRevising:          {StatusInProgress, StatusFailed},
	StatusApproved:          {StatusCompleted, StatusRevising, StatusFailed},
}

// CanTransition reports whether from → to is an edge of the state machine.
func CanTransition(from, to TaskStatus) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// Terminal reports whether no further transition is possible.
func (s TaskStatus) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed
}

// Queued reports whether the task is waiting for an employee agent to claim it.
func (s TaskStatus) Queued() bool {
	return s == StatusDispatched || s == StatusRevising
}

// Valid reports whether s is a known status.
func (s TaskStatus) Valid() bool {
	if s.Terminal() {
		return true
	}
	_, ok := transitions[s]
	return ok
}

// Label is the Traditional Chinese name shown to users.
func (s TaskStatus) Label() string {
	switch s {
	case StatusDispatched:
		return "已交辦"
	case StatusInProgress:
		return "助理處理中"
	case StatusWaitingApproval:
		return "待承辦人審批"
	case StatusRevisionRequested:
		return "退回修改（待補充說明）"
	case StatusRevising:
		return "依回饋重新草擬中"
	case StatusApproved:
		return "已核准（執行中）"
	case StatusCompleted:
		return "已結案"
	case StatusFailed:
		return "處理失敗"
	default:
		return string(s)
	}
}

// FeedbackSource says who a Feedback entry comes from.
type FeedbackSource string

const (
	// FeedbackFromAssignee is feedback the assignee typed after rejecting a
	// draft. It is the zero value, so entries stored before the field existed
	// read as the assignee's.
	FeedbackFromAssignee FeedbackSource = ""
	// FeedbackFromSystem is a notice the service wrote itself: the assignee
	// APPROVED the draft, but its planned action could no longer be carried
	// out (the slot was taken, or already past), so the draft has to be
	// redone. Agents and cards must not present it as the assignee's opinion.
	FeedbackFromSystem FeedbackSource = "system"
)

// Feedback is one reason to redo a draft revision: the reviewer's feedback,
// or a notice from the service itself (see Source).
type Feedback struct {
	Revision int       `json:"revision"`
	Text     string    `json:"text"`
	At       time.Time `json:"at"`
	// Source is who wrote Text; empty means the assignee.
	Source FeedbackSource `json:"source,omitempty"`
}

// FromSystem reports whether the entry is a notice from the service, not
// something the assignee wrote.
func (f Feedback) FromSystem() bool { return f.Source == FeedbackFromSystem }

// Task is a unit of work a supervisor hands to a subordinate's agent.
// Everything an agent needs to resume it lives here, so the service itself
// holds no state.
type Task struct {
	ID string `json:"id"`
	// DedupKey makes creation idempotent
	// ("<channel>:<event id>:<assignee id>:<n>"). Empty means no
	// de-duplication.
	DedupKey        string      `json:"dedup_key,omitempty"`
	Title           string      `json:"title"`
	Instructions    string      `json:"instructions"`
	OriginalRequest string      `json:"original_request"`
	AssignerID      string      `json:"assigner_id"`
	AssigneeID      string      `json:"assignee_id"`
	SourceChannel   ChannelType `json:"source_channel,omitempty"`
	Status          TaskStatus  `json:"status"`
	// Revision counts drafts: 0 until the first draft, then 1, 2, ... The
	// approval card for a draft carries the revision it was built from.
	Revision   int           `json:"revision"`
	Draft      *Draft        `json:"draft,omitempty"`
	Feedback   []Feedback    `json:"feedback,omitempty"`
	Transcript []ChatMessage `json:"transcript,omitempty"`
	Result     *TaskResult   `json:"result,omitempty"`
	// FailureReason is set when Status is FAILED.
	FailureReason string `json:"failure_reason,omitempty"`
	// Attempt is the fencing token of the current work claim. It increases on
	// every claim and is reset when a phase succeeds.
	Attempt        int        `json:"attempt"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"`
	// CardDeliveredRevision is the latest revision whose approval card is
	// known to have reached the assignee.
	CardDeliveredRevision int `json:"card_delivered_revision"`
	// ReportDeliveredAt is set once the closing report of a terminal task
	// reached the assigner. It is tracked apart from ClosureNotifiedAt so
	// that retrying the assignee's notice never re-sends the report.
	ReportDeliveredAt *time.Time `json:"report_delivered_at,omitempty"`
	// ClosureNotifiedAt is set once nothing more will be sent about a
	// terminal task: both closing messages were delivered, or delivery was
	// given up.
	ClosureNotifiedAt *time.Time `json:"closure_notified_at,omitempty"`
	// DeliveryFailedSince is when the current run of failed deliveries (of
	// the approval card, or of the closing messages) began; nil while
	// deliveries work. It is cleared by a successful delivery and by every
	// status change, and bounds how long delivery is retried.
	DeliveryFailedSince *time.Time `json:"delivery_failed_since,omitempty"`
	// DeliveryFailures counts the failed deliveries of the current run. It is
	// zero exactly when DeliveryFailedSince is nil. Delivery is given up only
	// after it failed for long enough AND often enough, so two isolated
	// failures on either side of a downtime are not mistaken for an outage.
	DeliveryFailures int `json:"delivery_failures,omitempty"`
	// ClosureClaimedUntil is set while one worker is sending the closing
	// messages of a terminal task, so that two workers (or replicas) never
	// send them at the same time. A claim that is not released expires.
	ClosureClaimedUntil *time.Time `json:"closure_claimed_until,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	ClosedAt            *time.Time `json:"closed_at,omitempty"`
}

// LatestFeedback returns the most recent feedback, if any.
func (t *Task) LatestFeedback() (Feedback, bool) {
	if len(t.Feedback) == 0 {
		return Feedback{}, false
	}
	return t.Feedback[len(t.Feedback)-1], true
}

// QueueStatus is the queued state a task returns to when a drafting attempt
// is abandoned: REVISING when it is redrafting on feedback, else DISPATCHED.
func (t *Task) QueueStatus() TaskStatus {
	if t.Revision > 0 && len(t.Feedback) > 0 {
		return StatusRevising
	}
	return StatusDispatched
}

// Task event types recorded in the audit log (task_events).
const (
	TaskEventCreated          = "task.created"
	TaskEventClaimed          = "task.claimed"
	TaskEventStatusChanged    = "task.status_changed"
	TaskEventToolCalled       = "agent.tool_called"
	TaskEventDraftSubmitted   = "agent.draft_submitted"
	TaskEventCardSent         = "channel.card_sent"
	TaskEventActionReceived   = "channel.action_received"
	TaskEventFeedbackReceived = "task.feedback_received"
	TaskEventActionExecuted   = "task.action_executed"
	TaskEventNotified         = "channel.notified"
	TaskEventError            = "task.error"
	// TaskEventDeliveryAbandoned: a card or closing message could not be
	// delivered within the allowed time and is no longer retried.
	TaskEventDeliveryAbandoned = "channel.delivery_abandoned"
)

// Actors that are not employees.
const (
	ActorSystem = "system"
	ActorAgent  = "agent"
)

// TaskEvent is one append-only entry of a task's audit log.
type TaskEvent struct {
	ID     int64      `json:"id"`
	TaskID string     `json:"task_id"`
	Type   string     `json:"type"`
	From   TaskStatus `json:"from_status,omitempty"`
	To     TaskStatus `json:"to_status,omitempty"`
	// Actor is an employee ID, ActorSystem or ActorAgent.
	Actor     string          `json:"actor"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}
