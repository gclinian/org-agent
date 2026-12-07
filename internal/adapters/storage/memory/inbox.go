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

// EventInbox is an in-memory ports.EventInbox. It is safe for concurrent
// use; events are deep-copied on the way in and out. Like the PostgreSQL
// inbox it stores the event cleaned by sanitize.Event, and cleans the event
// IDs it is given, so both return the same thing. Records are kept until
// Purge removes them.
type EventInbox struct {
	mu      sync.Mutex
	records map[inboxKey]*inboxRecord
}

type inboxKey struct {
	channel domain.ChannelType
	eventID string
}

// keyOf returns the key an event with this channel and ID is stored under.
func keyOf(channel domain.ChannelType, eventID string) inboxKey {
	return inboxKey{domain.ChannelType(sanitize.Text(string(channel))), sanitize.Text(eventID)}
}

// inboxRecord is one stored event and its processing state.
type inboxRecord struct {
	event       domain.IncomingEvent
	receivedAt  time.Time
	handedOutAt time.Time
	processedAt *time.Time
	deliveries  int
	// startedAt is when the copy numbered startedDelivery started; nil when
	// no copy has started or the started copy stopped.
	startedAt       *time.Time
	startedDelivery int
}

// dueNow is the hand-out time of an event that must be handed out by the
// next ClaimStale whatever its staleAfter (StopProcessing, Release). It is
// before every real hand-out, so such events also come first.
var dueNow = time.Unix(0, 0).UTC()

var _ ports.EventInbox = (*EventInbox)(nil)

// NewEventInbox returns an empty inbox.
func NewEventInbox() *EventInbox {
	return &EventInbox{records: make(map[inboxKey]*inboxRecord)}
}

// errEmptyEventID rejects events the inbox cannot identify.
var errEmptyEventID = errors.New("event has no id")

// Record implements ports.EventInbox.
func (b *EventInbox) Record(ctx context.Context, ev domain.IncomingEvent, now time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ev = sanitize.Event(ev)
	if ev.ID == "" {
		return false, fmt.Errorf("memory: record %s event: %w", ev.Channel, errEmptyEventID)
	}
	k := inboxKey{ev.Channel, ev.ID}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.records[k]; ok {
		return false, nil
	}
	b.records[k] = &inboxRecord{event: cloneIncomingEvent(ev), receivedAt: now, handedOutAt: now, deliveries: 1}
	return true, nil
}

// MarkProcessed implements ports.EventInbox. The first processing time is
// kept.
func (b *EventInbox) MarkProcessed(ctx context.Context, channel domain.ChannelType, eventID string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if r, ok := b.records[keyOf(channel, eventID)]; ok && r.processedAt == nil {
		r.processedAt = &now
	}
	return nil
}

// StartProcessing implements ports.EventInbox. The check and the mark
// happen under the inbox lock, so they are one step with respect to every
// other method.
func (b *EventInbox) StartProcessing(ctx context.Context, channel domain.ChannelType, eventID string, delivery int, now time.Time, busyFor time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.records[keyOf(channel, eventID)]
	if !ok {
		return true, nil
	}
	if r.processedAt != nil {
		return false, nil
	}
	// Another copy is busy while it started less than busyFor ago (a start
	// mark in the future, from a replica whose clock runs ahead, is busy too).
	if r.startedAt != nil && r.startedDelivery != delivery && r.startedAt.After(now.Add(-busyFor)) {
		return false, nil
	}
	started := now
	r.startedAt, r.startedDelivery = &started, delivery
	r.handedOutAt = now
	return true, nil
}

// StopProcessing implements ports.EventInbox. The event becomes due at once
// by moving its hand-out time to dueNow.
func (b *EventInbox) StopProcessing(ctx context.Context, channel domain.ChannelType, eventID string, delivery int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.records[keyOf(channel, eventID)]
	if !ok || r.processedAt != nil || r.startedAt == nil || r.startedDelivery != delivery {
		return nil
	}
	r.startedAt, r.startedDelivery = nil, 0
	r.handedOutAt = dueNow
	return nil
}

// Release implements ports.EventInbox. The event becomes due at once by
// moving its hand-out time to dueNow (its receive time is not enough: an
// event stopped right after it was received is claimed long before that is
// stale). The start mark is kept: Release only undoes a claim, and a copy
// that started earlier may still be running.
func (b *EventInbox) Release(ctx context.Context, channel domain.ChannelType, eventID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.records[keyOf(channel, eventID)]
	if !ok || r.processedAt != nil {
		return nil
	}
	r.deliveries = max(r.deliveries-1, 1)
	r.handedOutAt = dueNow
	return nil
}

// ClaimStale implements ports.EventInbox. "Oldest first" means the least
// recently handed out first (stopped and released events, at dueNow, come
// before every stale one), ties broken by receive time and then by
// (channel, event id). A limit of zero or less means no limit.
//
// A claim leaves the start mark alone: it hands out a new copy, but the
// copy that started may still be running, and StartProcessing must keep
// refusing other copies until that one has been busy for busyFor.
func (b *EventInbox) ClaimStale(ctx context.Context, now time.Time, staleAfter time.Duration, limit int) ([]ports.InboxEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cutoff := now.Add(-staleAfter)
	b.mu.Lock()
	defer b.mu.Unlock()

	due := make([]*inboxRecord, 0)
	for _, r := range b.records {
		if r.processedAt == nil && !r.handedOutAt.After(cutoff) {
			due = append(due, r)
		}
	}
	slices.SortFunc(due, func(x, y *inboxRecord) int {
		return cmp.Or(x.handedOutAt.Compare(y.handedOutAt), x.receivedAt.Compare(y.receivedAt),
			cmp.Compare(x.event.Channel, y.event.Channel), cmp.Compare(x.event.ID, y.event.ID))
	})
	if limit > 0 && len(due) > limit {
		due = due[:limit]
	}
	out := make([]ports.InboxEntry, len(due))
	for i, r := range due {
		r.handedOutAt = now
		r.deliveries++
		out[i] = ports.InboxEntry{Event: cloneIncomingEvent(r.event), Deliveries: r.deliveries}
	}
	return out, nil
}

// Purge implements ports.EventInbox.
func (b *EventInbox) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var n int64
	for k, r := range b.records {
		if r.processedAt != nil && r.receivedAt.Before(cutoff) {
			delete(b.records, k)
			n++
		}
	}
	return n, nil
}
