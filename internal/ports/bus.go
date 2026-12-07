package ports

import (
	"context"
	"errors"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// Topics used by the service.
const (
	// TopicIncomingEvent carries a JSON IncomingEventPayload, keyed by
	// "<channel>:<external user id>" so one user's events stay in order.
	TopicIncomingEvent = "channel.incoming"
	// TopicTaskAdvance carries a JSON TaskAdvancePayload, keyed by task ID.
	// It means "look at this task and do whatever its state requires".
	TopicTaskAdvance = "task.advance"
)

// IncomingEventPayload is the payload of TopicIncomingEvent: one queued copy
// of an inbound event.
type IncomingEventPayload struct {
	Event domain.IncomingEvent `json:"event"`
	// Delivery numbers the copy: 1 for the copy queued when the event was
	// accepted, InboxEntry.Deliveries for a copy the reconciler handed out
	// again. The worker passes it to EventInbox.StartProcessing, which
	// refuses the copy while another copy is handling the event. Zero means
	// the copy did not come from the inbox.
	Delivery int `json:"delivery,omitempty"`
}

// TaskAdvancePayload is the payload of TopicTaskAdvance.
type TaskAdvancePayload struct {
	TaskID string `json:"task_id"`
}

// BusMessage is one delivery of a published message.
type BusMessage struct {
	ID    string
	Topic string
	// Key selects the ordering lane: messages with the same key are handled
	// one at a time, in publish order (like a Kafka partition key).
	Key     string
	Payload []byte
	// Attempt starts at 1 and increases with each redelivery.
	Attempt     int
	PublishedAt time.Time
}

// BusHandler processes one message. Returning an error asks for redelivery.
// Handlers must be idempotent: delivery is at-least-once.
type BusHandler func(ctx context.Context, msg BusMessage) error

// Errors returned by EventBus.Publish.
var (
	ErrBusFull   = errors.New("event bus queue is full")
	ErrBusClosed = errors.New("event bus is closed")
)

// EventBus decouples accepting work from doing it. The first implementation
// is an in-process partitioned worker pool; NATS JetStream or Kafka can
// replace it without touching the core because handlers are idempotent and
// every message is just a pointer to state stored in PostgreSQL.
type EventBus interface {
	// Publish enqueues a message without blocking on the handler. It returns
	// ErrBusFull when the lane for key has no room and ErrBusClosed after
	// Close has been called.
	Publish(ctx context.Context, topic, key string, payload []byte) error

	// Subscribe registers the single handler of a topic. It must be called
	// before Start; a second handler for the same topic is an error.
	Subscribe(topic string, handler BusHandler) error

	// Start launches the workers. They stop when Close is called.
	Start(ctx context.Context) error

	// Close stops accepting new messages and waits for queued and in-flight
	// messages to finish, or for ctx to be done, whichever comes first.
	Close(ctx context.Context) error
}
