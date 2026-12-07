package ports

import (
	"context"
	"errors"
	"net/http"

	"github.com/gclinian/org-agent/internal/domain"
)

// Errors a ChannelAdapter returns from ParseWebhook. The HTTP layer maps
// ErrInvalidSignature to 401 and ErrBadWebhook to 400, writes a *WebhookReply
// as the response it describes, and answers anything else with 500.
var (
	ErrInvalidSignature = errors.New("webhook signature verification failed")
	ErrBadWebhook       = errors.New("malformed webhook payload")
)

// ChannelAdapter connects one messaging platform (LINE, Slack, Teams, ...) to
// the core. It is the only place that knows the platform's wire format.
type ChannelAdapter interface {
	// Type is the channel this adapter serves; it is also the {channel}
	// path segment of POST /webhooks/{channel}.
	Type() domain.ChannelType

	// ParseWebhook authenticates the request (signature verification), and
	// converts the platform events it carries into unified IncomingEvents.
	// Voice messages are transcribed here, so the core only ever sees text.
	//
	// A problem with a single event (unsupported message type, failed
	// transcription) must not fail the whole webhook: the adapter emits an
	// EventUnsupported event with a Notice instead. An empty slice with a
	// nil error is valid (e.g. a platform's "verify webhook" ping).
	ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error)

	// SendMessage delivers msg to the platform account recipientExternalID.
	// The adapter renders msg.Kind natively (a LINE adapter turns an
	// ApprovalCard into a Flex Message) and falls back to msg.PlainText()
	// for kinds it cannot render. When msg.ReplyToken is set the adapter may
	// use it and must fall back to a normal send if the token is rejected.
	// When msg.IdempotencyKey is set and the platform can de-duplicate
	// sends, sending the same key again must not deliver a second copy and
	// must return nil.
	SendMessage(ctx context.Context, recipientExternalID string, msg domain.OutboundMessage) error
}

// WebhookReply is returned by ParseWebhook, as its error, when the request
// is not a delivery of events but a platform handshake that must be answered
// with a specific response: Slack's url_verification challenge or a Teams
// validation token, for example. The HTTP layer writes Status, ContentType
// and Body as they are and processes no events. An adapter returns it only
// after it has authenticated the request.
type WebhookReply struct {
	// Status is the HTTP status code; 0 means 200.
	Status int
	// ContentType defaults to "text/plain; charset=utf-8" when empty.
	ContentType string
	Body        []byte
}

func (r *WebhookReply) Error() string {
	return "webhook handshake: the adapter answers the request itself"
}

// ErrChannelNotRegistered is returned when no adapter serves a channel type.
var ErrChannelNotRegistered = errors.New("channel adapter not registered")

// ChannelRegistry holds the adapters of every enabled channel and hands out
// the one for a given channel type. Adding Slack or Teams is one Register
// call; no routing code changes.
type ChannelRegistry interface {
	// Register adds an adapter. Registering a second adapter for the same
	// channel type is an error.
	Register(adapter ChannelAdapter) error
	// Get returns the adapter serving channel.
	Get(channel domain.ChannelType) (ChannelAdapter, bool)
	// Types lists the registered channel types in sorted order.
	Types() []domain.ChannelType
}
