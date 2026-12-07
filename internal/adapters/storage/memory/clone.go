package memory

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// The clone helpers below produce values that share no mutable memory
// (slices, maps, pointers, raw JSON) with their input. Every value crossing
// the boundary of a store goes through them, in both directions.

func cloneRaw(r json.RawMessage) json.RawMessage {
	if r == nil {
		return nil
	}
	return slices.Clone(r)
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneSections(s []domain.CardSection) []domain.CardSection {
	if s == nil {
		return nil
	}
	out := make([]domain.CardSection, len(s))
	for i, sec := range s {
		out[i] = domain.CardSection{Title: sec.Title, Items: slices.Clone(sec.Items)}
	}
	return out
}

func cloneMeetingProposal(m *domain.MeetingProposal) *domain.MeetingProposal {
	if m == nil {
		return nil
	}
	v := *m
	v.Attendees = slices.Clone(m.Attendees)
	return &v
}

func cloneDraft(d *domain.Draft) *domain.Draft {
	if d == nil {
		return nil
	}
	v := *d
	v.Sections = cloneSections(d.Sections)
	v.Meeting = cloneMeetingProposal(d.Meeting)
	v.AlternativeSlots = slices.Clone(d.AlternativeSlots)
	if d.PlannedActions != nil {
		v.PlannedActions = make([]domain.PlannedAction, len(d.PlannedActions))
		for i, a := range d.PlannedActions {
			a.Arguments = cloneRaw(a.Arguments)
			v.PlannedActions[i] = a
		}
	}
	return &v
}

func cloneResult(r *domain.TaskResult) *domain.TaskResult {
	if r == nil {
		return nil
	}
	v := domain.TaskResult{}
	if r.Actions != nil {
		v.Actions = make([]domain.ActionResult, len(r.Actions))
		for i, a := range r.Actions {
			a.Output = cloneRaw(a.Output)
			v.Actions[i] = a
		}
	}
	return &v
}

func cloneTranscript(msgs []domain.ChatMessage) []domain.ChatMessage {
	if msgs == nil {
		return nil
	}
	out := make([]domain.ChatMessage, len(msgs))
	for i, m := range msgs {
		if m.ToolCalls != nil {
			calls := make([]domain.ToolCall, len(m.ToolCalls))
			for j, c := range m.ToolCalls {
				c.Extra = cloneRaw(c.Extra)
				calls[j] = c
			}
			m.ToolCalls = calls
		}
		out[i] = m
	}
	return out
}

// cloneTask returns a deep copy of t.
func cloneTask(t *domain.Task) *domain.Task {
	v := *t
	v.Draft = cloneDraft(t.Draft)
	v.Feedback = slices.Clone(t.Feedback)
	v.Transcript = cloneTranscript(t.Transcript)
	v.Result = cloneResult(t.Result)
	v.LeaseExpiresAt = cloneTimePtr(t.LeaseExpiresAt)
	v.ReportDeliveredAt = cloneTimePtr(t.ReportDeliveredAt)
	v.ClosureNotifiedAt = cloneTimePtr(t.ClosureNotifiedAt)
	v.DeliveryFailedSince = cloneTimePtr(t.DeliveryFailedSince)
	v.ClosureClaimedUntil = cloneTimePtr(t.ClosureClaimedUntil)
	v.ClosedAt = cloneTimePtr(t.ClosedAt)
	return &v
}

func cloneIncomingEvent(e domain.IncomingEvent) domain.IncomingEvent {
	if e.Action != nil {
		a := *e.Action
		e.Action = &a
	}
	return e
}

func cloneEvent(e domain.TaskEvent) domain.TaskEvent {
	e.Payload = cloneRaw(e.Payload)
	return e
}

func cloneEmployee(e domain.Employee) domain.Employee {
	e.Aliases = slices.Clone(e.Aliases)
	return e
}

func cloneQuote(q domain.Quote) domain.Quote {
	q.Items = slices.Clone(q.Items)
	return q
}

func cloneMeeting(m domain.Meeting) domain.Meeting {
	m.Attendees = slices.Clone(m.Attendees)
	return m
}
