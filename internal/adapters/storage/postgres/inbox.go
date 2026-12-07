package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// EventInbox is the PostgreSQL ports.EventInbox over the inbound_events
// table. Records are kept until Purge removes them.
type EventInbox struct {
	pool  *pgxpool.Pool
	clock ports.Clock
}

var _ ports.EventInbox = (*EventInbox)(nil)

// NewEventInbox returns an inbox on pool. The receive time of a record comes
// from the WithClock option (the system clock by default).
func NewEventInbox(pool *pgxpool.Pool, opts ...Option) *EventInbox {
	o := buildOptions(opts)
	return &EventInbox{pool: pool, clock: o.clock}
}

// MarkSeen implements ports.EventInbox. Concurrent calls for one event are
// arbitrated by the primary key: exactly one of them reports first.
func (b *EventInbox) MarkSeen(ctx context.Context, channel domain.ChannelType, eventID string) (bool, error) {
	if eventID == "" {
		return true, ctx.Err()
	}
	tag, err := b.pool.Exec(ctx, `
		INSERT INTO inbound_events (channel_type, event_id, received_at) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, string(channel), eventID, b.clock.Now())
	if err != nil {
		return false, fmt.Errorf("postgres: mark %s event seen: %w", channel, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Forget implements ports.EventInbox. Forgetting an unknown event is a
// no-op.
func (b *EventInbox) Forget(ctx context.Context, channel domain.ChannelType, eventID string) error {
	if eventID == "" {
		return ctx.Err()
	}
	if _, err := b.pool.Exec(ctx, `DELETE FROM inbound_events WHERE channel_type = $1 AND event_id = $2`,
		string(channel), eventID); err != nil {
		return fmt.Errorf("postgres: forget %s event: %w", channel, err)
	}
	return nil
}

// Purge deletes the records received before olderThan and returns how many
// were removed. Platforms stop redelivering a webhook after a while, so a
// periodic purge with a generous horizon (days) keeps the table small
// without weakening de-duplication.
func (b *EventInbox) Purge(ctx context.Context, olderThan time.Time) (int64, error) {
	tag, err := b.pool.Exec(ctx, `DELETE FROM inbound_events WHERE received_at < $1`, olderThan)
	if err != nil {
		return 0, fmt.Errorf("postgres: purge inbox: %w", err)
	}
	return tag.RowsAffected(), nil
}
