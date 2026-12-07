package domain

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// EventKind classifies a platform-neutral inbound event.
type EventKind string

const (
	// EventText is a text message, including voice messages that an adapter
	// has already transcribed (Transcribed is then true).
	EventText EventKind = "text"
	// EventAction is a click on an ApprovalCard button.
	EventAction EventKind = "action"
	// EventFollow is sent when a user starts talking to the bot.
	EventFollow EventKind = "follow"
	// EventUnsupported is anything the adapter could not turn into one of the
	// kinds above (stickers, failed transcription, ...). Notice explains why.
	EventUnsupported EventKind = "unsupported"
)

// IncomingEvent is the single, platform-neutral shape every ChannelAdapter
// turns its webhooks into. The core never sees a platform payload.
type IncomingEvent struct {
	// ID is the platform's event ID, used to de-duplicate webhook redelivery.
	// It may be empty when the platform provides none.
	ID             string      `json:"id"`
	Channel        ChannelType `json:"channel"`
	ExternalUserID string      `json:"external_user_id"`
	Kind           EventKind   `json:"kind"`
	Text           string      `json:"text,omitempty"`
	Transcribed    bool        `json:"transcribed,omitempty"`
	// ExplicitFeedback is set by a channel adapter when the user entered
	// Text through the platform's "give revision feedback" affordance (on
	// LINE: the keyboard the reject button opens, pre-filled with a prompt
	// the adapter strips again). Such text is revision feedback even when the
	// sender could also dispatch work. Adapters without such an affordance
	// leave it false, and the core decides from context.
	ExplicitFeedback bool        `json:"explicit_feedback,omitempty"`
	Action           *CardAction `json:"action,omitempty"`
	// Notice is a user-facing explanation for EventUnsupported events.
	Notice string `json:"notice,omitempty"`
	// ReplyToken is an opaque, short-lived token some platforms hand out for
	// answering this exact event cheaply. Adapters that do not have the
	// concept leave it empty.
	ReplyToken string    `json:"reply_token,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
}

// UnifiedEvent is the name the architecture documents use for the unified
// inbound event model; it is the same type as IncomingEvent.
type UnifiedEvent = IncomingEvent

// CleanText removes from user-supplied text what stores and chat platforms
// refuse: NUL characters (PostgreSQL rejects them in text and jsonb) and
// invalid UTF-8 sequences. Everything else, including line breaks, is kept.
func CleanText(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	return strings.ToValidUTF8(s, "")
}

// Sanitized returns the event with CleanText applied to everything a user
// typed or an adapter wrote for a user: Text, Notice and Action.Comment.
// The receiver is not modified.
func (e IncomingEvent) Sanitized() IncomingEvent {
	e.Text = CleanText(e.Text)
	e.Notice = CleanText(e.Notice)
	if e.Action != nil {
		a := *e.Action
		a.Comment = CleanText(a.Comment)
		e.Action = &a
	}
	return e
}

// ActionType is what a card button does.
type ActionType string

const (
	ActionApprove ActionType = "approve"
	ActionReject  ActionType = "reject"
)

// CardAction is a button on an ApprovalCard (outbound) and the click on it
// (inbound). TaskID + Revision make every click idempotent: a click only
// counts while the task is still waiting on exactly that revision.
type CardAction struct {
	Type     ActionType `json:"type"`
	TaskID   string     `json:"task_id"`
	Revision int        `json:"revision"`
	// Label is the button caption (outbound only).
	Label string `json:"label,omitempty"`
	// Comment carries reviewer feedback when the platform can collect it
	// together with the click (inbound only; e.g. a Slack modal). Platforms
	// that cannot leave it empty and the feedback arrives as the next text.
	Comment string `json:"comment,omitempty"`
}

// Caption is the text to show on the button: Label, or the default caption
// of the action type when Label is empty.
func (a CardAction) Caption() string {
	switch {
	case a.Label != "":
		return a.Label
	case a.Type == ActionApprove:
		return LabelApprove
	case a.Type == ActionReject:
		return LabelReject
	default:
		return string(a.Type)
	}
}

const actionCodecVersion = "1"

// Encode serialises the action's identity into a compact string that fits a
// LINE postback (300 chars), a Slack button value or a Teams action payload.
// Label and Comment are not part of the encoding.
func (a CardAction) Encode() string {
	v := url.Values{}
	v.Set("v", actionCodecVersion)
	v.Set("a", string(a.Type))
	v.Set("t", a.TaskID)
	v.Set("r", strconv.Itoa(a.Revision))
	return v.Encode()
}

// ErrInvalidAction is returned by ParseCardAction for malformed payloads.
var ErrInvalidAction = errors.New("invalid card action payload")

// ParseCardAction is the inverse of CardAction.Encode.
func ParseCardAction(s string) (CardAction, error) {
	v, err := url.ParseQuery(s)
	if err != nil {
		return CardAction{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
	}
	if v.Get("v") != actionCodecVersion {
		return CardAction{}, fmt.Errorf("%w: unsupported version %q", ErrInvalidAction, v.Get("v"))
	}
	a := CardAction{Type: ActionType(v.Get("a")), TaskID: v.Get("t")}
	if a.Type != ActionApprove && a.Type != ActionReject {
		return CardAction{}, fmt.Errorf("%w: unknown action %q", ErrInvalidAction, a.Type)
	}
	if a.TaskID == "" {
		return CardAction{}, fmt.Errorf("%w: missing task id", ErrInvalidAction)
	}
	rev, err := strconv.Atoi(v.Get("r"))
	if err != nil || rev < 0 {
		return CardAction{}, fmt.Errorf("%w: bad revision %q", ErrInvalidAction, v.Get("r"))
	}
	a.Revision = rev
	return a, nil
}
