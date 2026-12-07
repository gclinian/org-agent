package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Calendar is an in-memory ports.CalendarGateway. It is safe for concurrent
// use.
type Calendar struct {
	clock    ports.Clock
	mu       sync.Mutex
	meetings map[string]domain.Meeting
	byKey    map[string]string // idempotency key -> meeting ID
}

var _ ports.CalendarGateway = (*Calendar)(nil)

// NewCalendar returns an empty calendar that stamps CreatedAt from clock
// (the system clock when nil).
func NewCalendar(clock ports.Clock) *Calendar {
	if clock == nil {
		clock = ports.SystemClock{}
	}
	return &Calendar{
		clock:    clock,
		meetings: make(map[string]domain.Meeting),
		byKey:    make(map[string]string),
	}
}

// ReplaceSeed removes every meeting whose Source is seed and stores
// meetings instead, all with Source seed. Meetings created by agents are
// kept. A zero CreatedAt is stamped from the clock. It is meant for seeding.
func (c *Calendar) ReplaceSeed(meetings []domain.Meeting) error {
	now := c.clock.Now()
	fresh := make([]domain.Meeting, len(meetings))
	for i, m := range meetings {
		if m.ID == "" {
			return fmt.Errorf("memory: seed meeting %d (%q): empty id", i, m.Title)
		}
		m = cloneMeeting(m)
		m.Source = domain.MeetingSourceSeed
		if m.CreatedAt.IsZero() {
			m.CreatedAt = now
		}
		fresh[i] = m
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Validate everything first so a failed seed leaves the calendar as it was.
	ids := make(map[string]bool, len(fresh))
	for _, m := range fresh {
		if ids[m.ID] {
			return fmt.Errorf("memory: seed meeting %s listed twice", m.ID)
		}
		ids[m.ID] = true
		if old, ok := c.meetings[m.ID]; ok && old.Source != domain.MeetingSourceSeed {
			return fmt.Errorf("memory: seed meeting %s collides with an existing %s meeting", m.ID, old.Source)
		}
		if id, ok := c.byKey[m.IdempotencyKey]; ok && m.IdempotencyKey != "" && c.meetings[id].Source != domain.MeetingSourceSeed {
			return fmt.Errorf("memory: seed meeting %s reuses the idempotency key of meeting %s", m.ID, id)
		}
	}
	for id, m := range c.meetings {
		if m.Source == domain.MeetingSourceSeed {
			c.forgetLocked(id)
		}
	}
	for _, m := range fresh {
		c.meetings[m.ID] = m
		if m.IdempotencyKey != "" {
			c.byKey[m.IdempotencyKey] = m.ID
		}
	}
	return nil
}

func (c *Calendar) forgetLocked(id string) {
	m := c.meetings[id]
	delete(c.meetings, id)
	if m.IdempotencyKey != "" && c.byKey[m.IdempotencyKey] == id {
		delete(c.byKey, m.IdempotencyKey)
	}
}

// ListMeetings implements ports.CalendarGateway. Meetings are ordered by
// start time, ties broken by end time and then ID.
func (c *Calendar) ListMeetings(ctx context.Context, ownerID string, from, to time.Time) ([]domain.Meeting, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	window := domain.TimeSlot{Start: from, End: to}
	c.mu.Lock()
	out := make([]domain.Meeting, 0)
	for _, m := range c.meetings {
		if m.OwnerID == ownerID && window.Overlaps(domain.TimeSlot{Start: m.Start, End: m.End}) {
			out = append(out, cloneMeeting(m))
		}
	}
	c.mu.Unlock()
	slices.SortFunc(out, func(a, b domain.Meeting) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// CreateMeeting implements ports.CalendarGateway. Text a model chose is
// cleaned first (sanitize.Meeting). An empty Source becomes agent. A meeting without an owner, or whose End is not after its Start, is
// rejected; so is an explicit ID that already exists (ErrConflict).
func (c *Calendar) CreateMeeting(ctx context.Context, m domain.Meeting) (domain.Meeting, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Meeting{}, false, err
	}
	if m.OwnerID == "" {
		return domain.Meeting{}, false, errors.New("memory: create meeting: owner is required")
	}
	if !m.End.After(m.Start) {
		return domain.Meeting{}, false, fmt.Errorf("memory: create meeting: end %v is not after start %v", m.End, m.Start)
	}
	m = cloneMeeting(sanitize.Meeting(m))
	if m.Source == "" {
		m.Source = domain.MeetingSourceAgent
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if m.IdempotencyKey != "" {
		if id, ok := c.byKey[m.IdempotencyKey]; ok {
			return cloneMeeting(c.meetings[id]), false, nil
		}
	}
	if m.ID == "" {
		m.ID = domain.NewID()
	} else if _, ok := c.meetings[m.ID]; ok {
		return domain.Meeting{}, false, fmt.Errorf("memory: create meeting %s: id already exists: %w", m.ID, ports.ErrConflict)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = c.clock.Now()
	}
	c.meetings[m.ID] = m
	if m.IdempotencyKey != "" {
		c.byKey[m.IdempotencyKey] = m.ID
	}
	return cloneMeeting(m), true, nil
}
