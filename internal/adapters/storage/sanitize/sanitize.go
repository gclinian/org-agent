// Package sanitize cleans text that users and models produce before a
// storage backend writes it, so every backend stores, and returns, exactly
// the same thing.
//
// PostgreSQL refuses U+0000 in text and in jsonb (SQLSTATE 22021 and 22P05)
// and every invalid UTF-8 sequence, and its jsonb also refuses a lone UTF-16
// surrogate escape. A map in memory accepts all of them. Without cleaning,
// one stray byte in a chat message would be stored by one backend and make
// the other fail. Every function applies domain.CleanText to each string it
// reaches and returns a value that shares no mutable memory it changed with
// its input; the input itself is never modified.
package sanitize

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"slices"

	"github.com/gclinian/org-agent/internal/domain"
)

// Text is domain.CleanText: it drops NUL characters and invalid UTF-8.
func Text(s string) string { return domain.CleanText(s) }

// Texts cleans every element of s; nil stays nil.
func Texts(s []string) []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = Text(v)
	}
	return out
}

// riskyEscape matches the JSON escapes PostgreSQL's jsonb rejects: \u0000
// and UTF-16 surrogates (only a well-formed pair is accepted, and Go's
// decoder turns a lone one into U+FFFD). A match inside an escaped
// backslash ("\\u0000") is a false positive, which only costs a needless
// re-encoding.
var riskyEscape = regexp.MustCompile(`(?i)\\u(0000|d[89a-f])`)

// JSON cleans a raw JSON document: NUL bytes and invalid UTF-8 are dropped,
// and a document that spells a NUL or a surrogate as an escape is decoded,
// cleaned string by string (object keys included) and encoded again, with
// numbers kept verbatim. A document that is not valid JSON is returned
// with only the byte-level cleaning. Empty input is returned unchanged.
func JSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	cleaned := Text(string(raw))
	if !riskyEscape.MatchString(cleaned) {
		if len(cleaned) == len(raw) {
			return raw
		}
		return json.RawMessage(cleaned)
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(cleaned)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return json.RawMessage(cleaned)
	}
	if _, err := dec.Token(); err != io.EOF {
		return json.RawMessage(cleaned)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cleanValue(v)); err != nil {
		return json.RawMessage(cleaned)
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

// cleanValue cleans every string of a decoded JSON value.
func cleanValue(v any) any {
	switch x := v.(type) {
	case string:
		return Text(x)
	case []any:
		for i := range x {
			x[i] = cleanValue(x[i])
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[Text(k)] = cleanValue(val)
		}
		return out
	default:
		return v
	}
}

// Event returns ev.Sanitized() with every other string field cleaned too
// (Channel, ID, ExternalUserID, ReplyToken and the action's TaskID and
// Label), so
// the whole event can be stored by any backend.
func Event(ev domain.IncomingEvent) domain.IncomingEvent {
	ev = ev.Sanitized()
	ev.Channel = domain.ChannelType(Text(string(ev.Channel)))
	ev.ID = Text(ev.ID)
	ev.ExternalUserID = Text(ev.ExternalUserID)
	ev.ReplyToken = Text(ev.ReplyToken)
	if ev.Action != nil {
		a := *ev.Action
		a.TaskID = Text(a.TaskID)
		a.Label = Text(a.Label)
		ev.Action = &a
	}
	return ev
}

// Draft returns a cleaned copy of d; nil stays nil.
func Draft(d *domain.Draft) *domain.Draft {
	if d == nil {
		return nil
	}
	v := *d
	v.Summary = Text(d.Summary)
	v.Notes = Text(d.Notes)
	if d.Sections != nil {
		v.Sections = make([]domain.CardSection, len(d.Sections))
		for i, s := range d.Sections {
			v.Sections[i] = domain.CardSection{Title: Text(s.Title), Items: Texts(s.Items)}
		}
	}
	if d.Meeting != nil {
		m := *d.Meeting
		m.Title = Text(m.Title)
		m.Location = Text(m.Location)
		m.Agenda = Text(m.Agenda)
		m.Attendees = Texts(m.Attendees)
		v.Meeting = &m
	}
	v.AlternativeSlots = slices.Clone(d.AlternativeSlots)
	if d.PlannedActions != nil {
		v.PlannedActions = make([]domain.PlannedAction, len(d.PlannedActions))
		for i, a := range d.PlannedActions {
			v.PlannedActions[i] = domain.PlannedAction{
				Tool: Text(a.Tool), Arguments: JSON(a.Arguments), Description: Text(a.Description),
			}
		}
	}
	return &v
}

// Feedback returns a cleaned copy of f.
func Feedback(f domain.Feedback) domain.Feedback {
	f.Text = Text(f.Text)
	f.Source = domain.FeedbackSource(Text(string(f.Source)))
	return f
}

// FeedbackList returns a cleaned copy of fs; nil stays nil.
func FeedbackList(fs []domain.Feedback) []domain.Feedback {
	if fs == nil {
		return nil
	}
	out := make([]domain.Feedback, len(fs))
	for i, f := range fs {
		out[i] = Feedback(f)
	}
	return out
}

// Transcript returns a cleaned copy of msgs; nil stays nil.
func Transcript(msgs []domain.ChatMessage) []domain.ChatMessage {
	if msgs == nil {
		return nil
	}
	out := make([]domain.ChatMessage, len(msgs))
	for i, m := range msgs {
		m.Role = domain.ChatRole(Text(string(m.Role)))
		m.Content = Text(m.Content)
		m.ToolCallID = Text(m.ToolCallID)
		m.Name = Text(m.Name)
		if m.ToolCalls != nil {
			calls := make([]domain.ToolCall, len(m.ToolCalls))
			for j, c := range m.ToolCalls {
				calls[j] = domain.ToolCall{
					ID: Text(c.ID), Name: Text(c.Name), Arguments: Text(c.Arguments), Extra: JSON(c.Extra),
				}
			}
			m.ToolCalls = calls
		}
		out[i] = m
	}
	return out
}

// Result returns a cleaned copy of r; nil stays nil.
func Result(r *domain.TaskResult) *domain.TaskResult {
	if r == nil {
		return nil
	}
	v := domain.TaskResult{}
	if r.Actions != nil {
		v.Actions = make([]domain.ActionResult, len(r.Actions))
		for i, a := range r.Actions {
			a.Tool = Text(a.Tool)
			a.Summary = Text(a.Summary)
			a.Output = JSON(a.Output)
			v.Actions[i] = a
		}
	}
	return &v
}

// Task returns a copy of t whose user and model text is cleaned: the title,
// instructions and original request, the dedup key (it embeds a platform
// event ID), the failure reason, the draft, feedback, transcript and
// result. Identifiers, statuses and times are copied as they are.
func Task(t *domain.Task) *domain.Task {
	v := *t
	v.DedupKey = Text(t.DedupKey)
	v.Title = Text(t.Title)
	v.Instructions = Text(t.Instructions)
	v.OriginalRequest = Text(t.OriginalRequest)
	v.FailureReason = Text(t.FailureReason)
	v.Draft = Draft(t.Draft)
	v.Feedback = FeedbackList(t.Feedback)
	v.Transcript = Transcript(t.Transcript)
	v.Result = Result(t.Result)
	return &v
}

// TaskEvent returns a copy of ev with its type, actor and payload cleaned.
func TaskEvent(ev domain.TaskEvent) domain.TaskEvent {
	ev.Type = Text(ev.Type)
	ev.Actor = Text(ev.Actor)
	ev.Payload = JSON(ev.Payload)
	return ev
}

// Meeting returns a copy of m with the text a model or user chose cleaned:
// title, location, agenda, attendees, the idempotency key and task ID.
func Meeting(m domain.Meeting) domain.Meeting {
	m.Title = Text(m.Title)
	m.Location = Text(m.Location)
	m.Agenda = Text(m.Agenda)
	m.Attendees = Texts(m.Attendees)
	m.IdempotencyKey = Text(m.IdempotencyKey)
	m.TaskID = Text(m.TaskID)
	return m
}
