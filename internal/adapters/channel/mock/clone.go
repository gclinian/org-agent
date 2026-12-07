package mock

import (
	"slices"

	"github.com/gclinian/org-agent/internal/domain"
)

// The outbox hands out deep copies so that neither the sender nor an
// inspecting test can mutate what was recorded.

func cloneRecord(r Record) Record {
	r.Message = cloneMessage(r.Message)
	return r
}

func cloneMessage(m domain.OutboundMessage) domain.OutboundMessage {
	if m.Card != nil {
		c := *m.Card
		c.Sections = cloneSections(c.Sections)
		c.Meeting = cloneMeeting(c.Meeting)
		c.AlternativeSlots = slices.Clone(c.AlternativeSlots)
		c.Actions = slices.Clone(c.Actions)
		m.Card = &c
	}
	if m.Report != nil {
		r := *m.Report
		r.Sections = cloneSections(r.Sections)
		r.Meeting = cloneMeeting(r.Meeting)
		r.Outcomes = slices.Clone(r.Outcomes)
		m.Report = &r
	}
	return m
}

func cloneSections(in []domain.CardSection) []domain.CardSection {
	if in == nil {
		return nil
	}
	out := make([]domain.CardSection, len(in))
	for i, s := range in {
		out[i] = domain.CardSection{Title: s.Title, Items: slices.Clone(s.Items)}
	}
	return out
}

func cloneMeeting(m *domain.MeetingProposal) *domain.MeetingProposal {
	if m == nil {
		return nil
	}
	c := *m
	c.Attendees = slices.Clone(m.Attendees)
	return &c
}
