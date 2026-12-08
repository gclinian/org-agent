package domain

import (
	"fmt"
	"strings"
	"time"
)

// MessageKind is the shape of an outbound message.
type MessageKind string

const (
	MessageText         MessageKind = "text"
	MessageApprovalCard MessageKind = "approval_card"
	MessageTaskReport   MessageKind = "task_report"
)

// OutboundMessage is a platform-neutral message for one recipient. Each
// ChannelAdapter decides how to render it (LINE: Flex Message, Slack: Block
// Kit, ...). Adapters that cannot render rich content send PlainText().
type OutboundMessage struct {
	Kind   MessageKind   `json:"kind"`
	Text   string        `json:"text,omitempty"`
	Card   *ApprovalCard `json:"card,omitempty"`
	Report *TaskReport   `json:"report,omitempty"`
	// ReplyToken is the IncomingEvent.ReplyToken this message answers, if
	// any. Adapters may use it for a cheaper reply and must fall back to a
	// normal send when it is empty, expired or already used.
	ReplyToken string `json:"reply_token,omitempty"`
	// IdempotencyKey, when set, names this logical delivery (for example
	// "<task id>:card:r2"). Sending the same key again must not deliver a
	// second copy on channels that can de-duplicate (LINE: X-Line-Retry-Key);
	// channels that cannot simply ignore it. Empty means no de-duplication.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// TextMessage builds a plain text message.
func TextMessage(text string) OutboundMessage {
	return OutboundMessage{Kind: MessageText, Text: text}
}

// CardMessage builds an approval-card message.
func CardMessage(card ApprovalCard) OutboundMessage {
	return OutboundMessage{Kind: MessageApprovalCard, Card: &card}
}

// ReportMessage builds a structured task-report message.
func ReportMessage(report TaskReport) OutboundMessage {
	return OutboundMessage{Kind: MessageTaskReport, Report: &report}
}

// WithReplyToken returns a copy of m that answers the given reply token.
func (m OutboundMessage) WithReplyToken(token string) OutboundMessage {
	m.ReplyToken = token
	return m
}

// WithIdempotencyKey returns a copy of m that is delivered at most once per
// key on channels that support it.
func (m OutboundMessage) WithIdempotencyKey(key string) OutboundMessage {
	m.IdempotencyKey = key
	return m
}

// PlainText renders any message as text: the fallback for channels without
// rich content and the alt text of rich messages.
func (m OutboundMessage) PlainText() string {
	switch {
	case m.Kind == MessageApprovalCard && m.Card != nil:
		return m.Card.PlainText()
	case m.Kind == MessageTaskReport && m.Report != nil:
		return m.Report.PlainText()
	default:
		return m.Text
	}
}

// Default captions of the two approval buttons.
const (
	LabelApprove = "核准並回報老闆"
	LabelReject  = "退回修改"
)

// ApprovalCard asks an assignee to approve or reject a draft. It is purely
// descriptive: it knows nothing about Flex Messages or Block Kit.
type ApprovalCard struct {
	TaskID   string `json:"task_id"`
	Revision int    `json:"revision"`
	Title    string `json:"title"`
	// Assigner is the display name of the supervisor who dispatched the task.
	Assigner string `json:"assigner"`
	// Assignee is the display name of the person approving.
	Assignee string `json:"assignee"`
	// Request is the supervisor's original wording.
	Request string `json:"request,omitempty"`
	// Summary is the agent's summary of what it did and proposes.
	Summary string `json:"summary"`
	// Sections are titled bullet lists, e.g. the quotation highlights.
	Sections []CardSection `json:"sections,omitempty"`
	// Meeting is the proposed meeting slot, if the task involves one.
	Meeting *MeetingProposal `json:"meeting,omitempty"`
	// AlternativeSlots are other slots that would also work for Meeting.
	AlternativeSlots []TimeSlot `json:"alternative_slots,omitempty"`
	// Notes are the agent's caveats for the reviewer.
	Notes string `json:"notes,omitempty"`
	// RevisionNote quotes what this revision responds to (revision > 1): the
	// assignee's feedback, or a notice the system wrote itself.
	RevisionNote string `json:"revision_note,omitempty"`
	// RevisionNoteFromSystem reports that RevisionNote is a system notice (the
	// approved plan could not be carried out), not something the assignee
	// asked for. Renderers title the note accordingly.
	RevisionNoteFromSystem bool         `json:"revision_note_from_system,omitempty"`
	Actions                []CardAction `json:"actions"`
	CreatedAt              time.Time    `json:"created_at"`
}

// Headings of the revision note on an approval card.
const (
	RevisionNoteHeadingFeedback = "依回饋修改"
	RevisionNoteHeadingSystem   = "系統通知"
)

// RevisionNoteHeading is the heading that fits the card's revision note.
func (c ApprovalCard) RevisionNoteHeading() string {
	if c.RevisionNoteFromSystem {
		return RevisionNoteHeadingSystem
	}
	return RevisionNoteHeadingFeedback
}

// Action returns the card's action of the given type.
func (c ApprovalCard) Action(t ActionType) (CardAction, bool) {
	for _, a := range c.Actions {
		if a.Type == t {
			return a, true
		}
	}
	return CardAction{}, false
}

// PlainText renders the card as text.
func (c ApprovalCard) PlainText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "【待審批】%s（#%s・第 %d 版）\n", c.Title, ShortID(c.TaskID), c.Revision)
	fmt.Fprintf(&b, "交辦主管：%s\n", c.Assigner)
	if c.Request != "" {
		fmt.Fprintf(&b, "交辦內容：%s\n", c.Request)
	}
	if c.RevisionNote != "" {
		fmt.Fprintf(&b, "%s：%s\n", c.RevisionNoteHeading(), c.RevisionNote)
	}
	fmt.Fprintf(&b, "任務摘要：%s\n", c.Summary)
	writeSections(&b, c.Sections)
	writeMeeting(&b, "建議會議時段", c.Meeting)
	if len(c.AlternativeSlots) > 0 {
		b.WriteString("其他可行時段：\n")
		for _, s := range c.AlternativeSlots {
			fmt.Fprintf(&b, "・%s\n", FormatTimeRange(s.Start, s.End))
		}
	}
	if c.Notes != "" {
		fmt.Fprintf(&b, "備註：%s\n", c.Notes)
	}
	if len(c.Actions) > 0 {
		labels := make([]string, 0, len(c.Actions))
		for _, a := range c.Actions {
			labels = append(labels, "［"+a.Caption()+"］")
		}
		b.WriteString(strings.Join(labels, " "))
	}
	return strings.TrimRight(b.String(), "\n")
}

// TaskReport is the structured closing report sent to the assigner (and the
// basis of the assignee's closing notice).
type TaskReport struct {
	TaskID   string     `json:"task_id"`
	Title    string     `json:"title"`
	Status   TaskStatus `json:"status"`
	Assigner string     `json:"assigner"`
	Assignee string     `json:"assignee"`
	// Request is the supervisor's original wording.
	Request  string        `json:"request,omitempty"`
	Summary  string        `json:"summary"`
	Sections []CardSection `json:"sections,omitempty"`
	// Meeting is the meeting that was approved and written to the calendar.
	Meeting *MeetingProposal `json:"meeting,omitempty"`
	// Outcomes are one-line results of the executed actions.
	Outcomes []string `json:"outcomes,omitempty"`
	// Notes are the agent's caveats, carried over from the approved draft.
	Notes string `json:"notes,omitempty"`
	// Changes says why each redone draft was redone, oldest first, so the
	// assigner can see why the outcome differs from what they asked for
	// (the assignee moved the meeting, or the approved slot was taken).
	Changes []ReportChange `json:"changes,omitempty"`
	// FailureReason is set when Status is FAILED.
	FailureReason string    `json:"failure_reason,omitempty"`
	Revisions     int       `json:"revisions"`
	ClosedAt      time.Time `json:"closed_at"`
}

// ReportChange is one round of redrafting a closing report tells the
// assigner about: why the draft of Revision was redone.
type ReportChange struct {
	// Revision is the draft revision that was sent back.
	Revision int `json:"revision"`
	// Note is the assignee's feedback, or the service's own notice when
	// FromSystem is set (see FeedbackFromSystem).
	Note       string `json:"note"`
	FromSystem bool   `json:"from_system,omitempty"`
}

// ReportChangesHeading is the heading of a report's change log.
const ReportChangesHeading = "修改紀錄"

// Line renders the change as one line of the change log.
func (c ReportChange) Line() string {
	if c.FromSystem {
		return fmt.Sprintf("第 %d 版（系統通知）：%s", c.Revision, c.Note)
	}
	return fmt.Sprintf("第 %d 版經承辦人退回：%s", c.Revision, c.Note)
}

// PlainText renders the report as text.
func (r TaskReport) PlainText() string {
	var b strings.Builder
	head := "【結案回報】"
	if r.Status == StatusFailed {
		head = "【任務失敗】"
	}
	fmt.Fprintf(&b, "%s%s（#%s）\n", head, r.Title, ShortID(r.TaskID))
	fmt.Fprintf(&b, "承辦人：%s　狀態：%s\n", r.Assignee, r.Status.Label())
	if r.Request != "" {
		fmt.Fprintf(&b, "交辦內容：%s\n", r.Request)
	}
	if r.FailureReason != "" {
		fmt.Fprintf(&b, "失敗原因：%s\n", r.FailureReason)
	}
	if r.Summary != "" {
		fmt.Fprintf(&b, "處理摘要：%s\n", r.Summary)
	}
	writeSections(&b, r.Sections)
	writeMeeting(&b, "已排定會議", r.Meeting)
	if len(r.Outcomes) > 0 {
		b.WriteString("執行結果：\n")
		for _, o := range r.Outcomes {
			fmt.Fprintf(&b, "・%s\n", o)
		}
	}
	if len(r.Changes) > 0 {
		b.WriteString(ReportChangesHeading + "：\n")
		for _, c := range r.Changes {
			fmt.Fprintf(&b, "・%s\n", c.Line())
		}
	}
	if r.Notes != "" {
		fmt.Fprintf(&b, "備註：%s\n", r.Notes)
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeSections(b *strings.Builder, sections []CardSection) {
	for _, s := range sections {
		if len(s.Items) == 0 {
			continue
		}
		fmt.Fprintf(b, "%s：\n", s.Title)
		for _, it := range s.Items {
			fmt.Fprintf(b, "・%s\n", it)
		}
	}
}

func writeMeeting(b *strings.Builder, label string, m *MeetingProposal) {
	if m == nil {
		return
	}
	fmt.Fprintf(b, "%s：%s｜%s\n", label, m.Title, FormatTimeRange(m.Start, m.End))
	if len(m.Attendees) > 0 {
		fmt.Fprintf(b, "與會者：%s\n", strings.Join(m.Attendees, "、"))
	}
	if m.Location != "" {
		fmt.Fprintf(b, "地點：%s\n", m.Location)
	}
}
