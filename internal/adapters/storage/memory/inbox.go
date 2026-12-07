package memory

import (
	"context"
	"sync"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// EventInbox is an in-memory ports.EventInbox. It is safe for concurrent
// use. Records are kept for the lifetime of the value.
type EventInbox struct {
	mu   sync.Mutex
	seen map[inboxKey]struct{}
}

type inboxKey struct {
	channel domain.ChannelType
	eventID string
}

var _ ports.EventInbox = (*EventInbox)(nil)

// NewEventInbox returns an empty inbox.
func NewEventInbox() *EventInbox {
	return &EventInbox{seen: make(map[inboxKey]struct{})}
}

// MarkSeen implements ports.EventInbox.
func (b *EventInbox) MarkSeen(ctx context.Context, channel domain.ChannelType, eventID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if eventID == "" {
		return true, nil
	}
	k := inboxKey{channel, eventID}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.seen[k]; ok {
		return false, nil
	}
	b.seen[k] = struct{}{}
	return true, nil
}

// Forget implements ports.EventInbox. Forgetting an unknown event is a no-op.
func (b *EventInbox) Forget(ctx context.Context, channel domain.ChannelType, eventID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.seen, inboxKey{channel, eventID})
	return nil
}
