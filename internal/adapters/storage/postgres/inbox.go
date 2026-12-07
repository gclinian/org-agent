package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// EventInbox is the PostgreSQL ports.EventInbox over the inbound_events
// table. Each row holds the event as JSON (payload) and its processing
// state. Records are kept until Purge removes them.
//
// The event is stored cleaned by sanitize.Event (PostgreSQL rejects NUL and
// invalid UTF-8 in jsonb), and every method cleans the event ID it is given
// the same way, so the memory inbox and this one behave alike.
//
// Rows without a payload were written by a replica on a version before
// migration 0003 (during a rolling deploy): that replica processes them
// itself, so they are never claimed and Purge treats them as processed.
// Rows of a replica on a version before migration 0005 carry no start mark
// (started_delivery, started_at), which reads as "no copy started".
type EventInbox struct {
	pool *pgxpool.Pool
}

var _ ports.EventInbox = (*EventInbox)(nil)

// NewEventInbox returns an inbox on pool. Every time it stores comes from
// the caller (the now arguments); options are accepted for symmetry with
// the other repositories and currently unused.
func NewEventInbox(pool *pgxpool.Pool, _ ...Option) *EventInbox {
	return &EventInbox{pool: pool}
}

// errEmptyEventID rejects events the inbox cannot identify.
var errEmptyEventID = errors.New("event has no id")

// Record implements ports.EventInbox. Concurrent calls for one event are
// arbitrated by the primary key: exactly one of them reports first.
func (b *EventInbox) Record(ctx context.Context, ev domain.IncomingEvent, now time.Time) (bool, error) {
	ev = sanitize.Event(ev)
	if ev.ID == "" {
		return false, fmt.Errorf("postgres: record %s event: %w", ev.Channel, errEmptyEventID)
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return false, fmt.Errorf("postgres: record %s event %s: encode: %w", ev.Channel, ev.ID, err)
	}
	tag, err := b.pool.Exec(ctx, `
		INSERT INTO inbound_events (channel_type, event_id, received_at, payload, handed_out_at, deliveries)
		VALUES ($1, $2, $3, $4, $3, 1)
		ON CONFLICT DO NOTHING`, string(ev.Channel), ev.ID, now, payload)
	if err != nil {
		return false, fmt.Errorf("postgres: record %s event %s: %w", ev.Channel, ev.ID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkProcessed implements ports.EventInbox. The first processing time is
// kept.
func (b *EventInbox) MarkProcessed(ctx context.Context, channel domain.ChannelType, eventID string, now time.Time) error {
	channel, eventID = cleanKey(channel, eventID)
	if _, err := b.pool.Exec(ctx, `
		UPDATE inbound_events SET processed_at = $3
		WHERE channel_type = $1 AND event_id = $2 AND processed_at IS NULL`,
		string(channel), eventID, now); err != nil {
		return fmt.Errorf("postgres: mark %s event %s processed: %w", channel, eventID, err)
	}
	return nil
}

// cleanKey cleans a (channel, event ID) pair like sanitize.Event does.
func cleanKey(channel domain.ChannelType, eventID string) (domain.ChannelType, string) {
	return domain.ChannelType(sanitize.Text(string(channel))), sanitize.Text(eventID)
}

// StartProcessing implements ports.EventInbox. Check and mark are one
// conditional UPDATE: the row is changed only when it is unprocessed and no
// other copy holds a start mark younger than busyFor.
//
// Concurrency, under READ COMMITTED: the UPDATE evaluates its condition on
// the latest committed row. When a concurrent statement is changing that
// row (another StartProcessing, StopProcessing, MarkProcessed, Release or
// ClaimStale), the UPDATE waits for its row lock and then re-evaluates the
// condition on the row version that statement left. Every outcome is thus
// that of running entirely before or entirely after each concurrent change:
// of two copies with different numbers starting at once, the second one
// sees the first one's fresh mark and is refused, and no copy starts once
// the processing mark has committed. ClaimStale locks with SKIP LOCKED, so
// it passes over a row this UPDATE holds, which is right: the new hand-out
// time makes the event not due anyway; a row ClaimStale holds is waited
// for, and since a claim does not touch the start mark the re-check gives
// the same answer.
//
// Only when the UPDATE changed nothing is the row looked up, in a fresh
// statement, to tell an event that was never recorded (proceed) from a
// recorded one that refuses this copy. Rows are only deleted by Purge, and
// only once processed. Should the event have been recorded, or its start
// mark cleared, between the two statements, the copy is refused, which is
// safe: an unprocessed event is handed out again by ClaimStale.
func (b *EventInbox) StartProcessing(ctx context.Context, channel domain.ChannelType, eventID string, delivery int, now time.Time, busyFor time.Duration) (bool, error) {
	channel, eventID = cleanKey(channel, eventID)
	tag, err := b.pool.Exec(ctx, `
		UPDATE inbound_events SET started_delivery = $3, started_at = $4, handed_out_at = $4
		WHERE channel_type = $1 AND event_id = $2 AND processed_at IS NULL
		  AND (started_at IS NULL OR started_delivery = $3 OR started_at <= $5)`,
		string(channel), eventID, delivery, now, now.Add(-busyFor))
	if err != nil {
		return false, fmt.Errorf("postgres: start processing %s event %s: %w", channel, eventID, err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	var recorded bool
	if err := b.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM inbound_events WHERE channel_type = $1 AND event_id = $2)`,
		string(channel), eventID).Scan(&recorded); err != nil {
		return false, fmt.Errorf("postgres: start processing %s event %s: %w", channel, eventID, err)
	}
	return !recorded, nil
}

// dueNow is the hand-out time of an event that must be handed out by the
// next ClaimStale whatever its staleAfter (StopProcessing, Release). It is
// before every real hand-out, so such events also come first.
var dueNow = time.Unix(0, 0).UTC()

// StopProcessing implements ports.EventInbox with one conditional UPDATE
// that applies only while delivery holds the start mark; the row lock
// orders it against concurrent StartProcessing calls like any other change.
// The event becomes due at once by moving its hand-out time to dueNow (its
// receive time may be far too recent to be stale).
func (b *EventInbox) StopProcessing(ctx context.Context, channel domain.ChannelType, eventID string, delivery int) error {
	channel, eventID = cleanKey(channel, eventID)
	if _, err := b.pool.Exec(ctx, `
		UPDATE inbound_events SET started_delivery = NULL, started_at = NULL, handed_out_at = $4
		WHERE channel_type = $1 AND event_id = $2 AND processed_at IS NULL AND started_delivery = $3`,
		string(channel), eventID, delivery, dueNow); err != nil {
		return fmt.Errorf("postgres: stop processing %s event %s: %w", channel, eventID, err)
	}
	return nil
}

// Release implements ports.EventInbox. The event becomes due at once by
// moving its hand-out time to dueNow (its receive time is not enough: an
// event stopped right after it was received is claimed long before that is
// stale). The start mark is kept: Release only undoes a claim, and a copy
// that started earlier may still be running.
func (b *EventInbox) Release(ctx context.Context, channel domain.ChannelType, eventID string) error {
	channel, eventID = cleanKey(channel, eventID)
	if _, err := b.pool.Exec(ctx, `
		UPDATE inbound_events SET deliveries = GREATEST(deliveries - 1, 1), handed_out_at = $3
		WHERE channel_type = $1 AND event_id = $2 AND processed_at IS NULL`,
		string(channel), eventID, dueNow); err != nil {
		return fmt.Errorf("postgres: release %s event %s: %w", channel, eventID, err)
	}
	return nil
}

// ClaimStale implements ports.EventInbox in a single statement: the due rows
// are locked with FOR UPDATE SKIP LOCKED and re-stamped in the same
// statement, so concurrent callers on any replica split the due events
// between them instead of waiting or sharing. "Oldest first" means the least
// recently handed out first (stopped and released events, at dueNow, come
// before every stale one), ties broken by receive time and then by
// (channel, event id). A limit of zero or less means no limit.
//
// A claim leaves the start mark alone: it hands out a new copy, but the
// copy that started may still be running, and StartProcessing must keep
// refusing other copies until that one has been busy for busyFor.
func (b *EventInbox) ClaimStale(ctx context.Context, now time.Time, staleAfter time.Duration, limit int) ([]ports.InboxEntry, error) {
	var lim any
	if limit > 0 {
		lim = limit
	}
	rows, err := b.pool.Query(ctx, `
		WITH due AS (
			SELECT channel_type, event_id, handed_out_at AS previous
			FROM inbound_events
			WHERE processed_at IS NULL AND payload IS NOT NULL AND handed_out_at <= $2
			ORDER BY handed_out_at, received_at, channel_type COLLATE "C", event_id COLLATE "C"
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE inbound_events AS e
		SET handed_out_at = $1, deliveries = e.deliveries + 1
		FROM due
		WHERE e.channel_type = due.channel_type AND e.event_id = due.event_id
		RETURNING e.payload, e.deliveries, due.previous, e.received_at`,
		now, now.Add(-staleAfter), lim)
	if err != nil {
		return nil, fmt.Errorf("postgres: claim stale inbound events: %w", err)
	}
	type claimed struct {
		entry              ports.InboxEntry
		previous, received time.Time
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (claimed, error) {
		var (
			c       claimed
			payload []byte
		)
		if err := row.Scan(&payload, &c.entry.Deliveries, &c.previous, &c.received); err != nil {
			return c, err
		}
		if err := json.Unmarshal(payload, &c.entry.Event); err != nil {
			return c, fmt.Errorf("decode payload: %w", err)
		}
		return c, nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: claim stale inbound events: %w", err)
	}
	// RETURNING has no defined order: restore the claim order.
	slices.SortFunc(got, func(x, y claimed) int {
		return cmp.Or(x.previous.Compare(y.previous), x.received.Compare(y.received),
			cmp.Compare(x.entry.Event.Channel, y.entry.Event.Channel), cmp.Compare(x.entry.Event.ID, y.entry.Event.ID))
	})
	out := make([]ports.InboxEntry, len(got))
	for i, c := range got {
		out[i] = c.entry
	}
	return out, nil
}

// Purge implements ports.EventInbox. Platforms stop redelivering a webhook
// after a while, so a periodic purge with a generous horizon (days) keeps
// the table small without weakening de-duplication. Payload-less rows of
// the previous version count as processed.
func (b *EventInbox) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := b.pool.Exec(ctx, `
		DELETE FROM inbound_events
		WHERE received_at < $1 AND (processed_at IS NOT NULL OR payload IS NULL)`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("postgres: purge inbox: %w", err)
	}
	return tag.RowsAffected(), nil
}
