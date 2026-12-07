package line

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/gclinian/org-agent/internal/domain"
)

// LINE Messaging API limits.
const (
	// MaxTextUnits is the character limit of one text message.
	MaxTextUnits = 5000
	// MaxMessagesPerRequest is how many messages one reply or push may carry.
	MaxMessagesPerRequest = 5
	// MaxAltTextUnits is the character limit of a Flex Message's altText.
	MaxAltTextUnits = 400
)

const fallbackAltText = "您有一則新訊息"

// SendMessage implements ports.ChannelAdapter. Approval cards and task
// reports become one Flex Message each; everything else is sent as text.
//
// Delivery rules:
//   - When msg.IdempotencyKey is set the message is always pushed, with an
//     X-Line-Retry-Key derived from the recipient and the key (see
//     retryKeyFor), and msg.ReplyToken is ignored: LINE de-duplicates pushes
//     by retry key but has no such guarantee for replies, so a reply whose
//     response was lost could otherwise be followed by a second copy. A push
//     LINE answers with 409 ("the retry key is already accepted") was
//     delivered earlier and counts as success.
//   - Otherwise, when msg.ReplyToken is set a reply is tried first. It falls
//     back to a push whenever LINE answered the reply with an error status
//     (any 4xx or 5xx: an invalid, expired or used reply token, rate
//     limiting, a server error): LINE's reference states that the messages
//     aren't sent if an error is returned. When no error response came back
//     (a transport error, a timeout, or a 2xx body that failed to decode) the
//     reply may have been delivered, so the error is returned instead of
//     risking a second copy.
//   - A push without an IdempotencyKey carries a random retry key: LINE
//     cannot de-duplicate it across SendMessage calls.
func (a *Adapter) SendMessage(ctx context.Context, recipientExternalID string, msg domain.OutboundMessage) error {
	if recipientExternalID == "" {
		return errors.New("line: send message: empty recipient")
	}
	messages, err := buildMessages(msg)
	if err != nil {
		return fmt.Errorf("line: send message: %w", err)
	}
	log := a.log.With("kind", string(msg.Kind), "messages", len(messages))

	if msg.ReplyToken != "" && msg.IdempotencyKey == "" {
		err := a.reply(ctx, msg.ReplyToken, messages)
		if err == nil {
			log.DebugContext(ctx, "line reply sent")
			return nil
		}
		status := statusOf(err)
		if status < http.StatusBadRequest {
			// No response, or a success response the SDK could not
			// decode: the reply may have been delivered.
			return fmt.Errorf("line: send message: %w", err)
		}
		log.InfoContext(ctx, "line reply refused, falling back to push", "status", status, "error", err)
	}

	retryKey := retryKeyFor(recipientExternalID, msg.IdempotencyKey)
	accepted, err := a.push(ctx, recipientExternalID, retryKey, messages)
	if err != nil {
		return fmt.Errorf("line: send message: %w", err)
	}
	if accepted != "" {
		log.InfoContext(ctx, "line push already accepted under this retry key",
			"retry_key", retryKey, "accepted_request_id", accepted)
		return nil
	}
	log.DebugContext(ctx, "line push sent", "retry_key", retryKey, "keyed", msg.IdempotencyKey != "")
	return nil
}

// retryKeyNamespace is the UUID namespace of derived X-Line-Retry-Keys. It
// is an arbitrary constant; changing it changes every derived key.
var retryKeyNamespace = [16]byte{
	0x6f, 0x72, 0x67, 0x2d, 0x61, 0x67, 0x65, 0x6e,
	0x74, 0x2e, 0x6c, 0x69, 0x6e, 0x65, 0x2e, 0x72,
}

// retryKeyFor returns the X-Line-Retry-Key of a push. LINE requires a
// hexadecimal UUID. For an idempotency key it is a name-based (version 5,
// RFC 9562) UUID of the recipient and the key, so every attempt at the same
// logical delivery carries the same retry key, while the same key sent to two
// recipients never collides. Without an idempotency key it is random.
func retryKeyFor(recipient, idempotencyKey string) string {
	if idempotencyKey == "" {
		return domain.NewID()
	}
	h := sha1.New()
	h.Write(retryKeyNamespace[:])
	h.Write([]byte(recipient))
	h.Write([]byte{0})
	h.Write([]byte(idempotencyKey))
	var u [16]byte
	copy(u[:], h.Sum(nil))
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 9562 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func (a *Adapter) reply(ctx context.Context, token string, messages []messaging_api.MessageInterface) error {
	client, err := a.api(ctx)
	if err != nil {
		return err
	}
	res, _, err := client.ReplyMessageWithHttpInfo(&messaging_api.ReplyMessageRequest{
		ReplyToken: token,
		Messages:   messages,
	})
	if err != nil {
		return newAPIError("reply", res, err)
	}
	return nil
}

// push sends messages under retryKey. When LINE answers 409 because a
// request with this retry key was already accepted, push returns that
// request's ID (header x-line-accepted-request-id, or "unknown") and no
// error; it returns "" for a fresh delivery.
func (a *Adapter) push(ctx context.Context, to, retryKey string, messages []messaging_api.MessageInterface) (string, error) {
	client, err := a.api(ctx)
	if err != nil {
		return "", err
	}
	res, _, err := client.PushMessageWithHttpInfo(&messaging_api.PushMessageRequest{
		To:       to,
		Messages: messages,
	}, retryKey)
	if err != nil {
		if res != nil && res.StatusCode == http.StatusConflict {
			accepted := res.Header.Get(acceptedRequestIDHeader)
			if accepted == "" {
				accepted = "unknown"
			}
			return accepted, nil
		}
		return "", newAPIError("push", res, err)
	}
	return "", nil
}

// acceptedRequestIDHeader names the request LINE accepted earlier under the
// same retry key (sent with a 409).
const acceptedRequestIDHeader = "X-Line-Accepted-Request-Id"

// statusOf extracts the HTTP status of a failed call, or 0.
func statusOf(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// buildMessages renders msg as the LINE messages of one request.
func buildMessages(msg domain.OutboundMessage) ([]messaging_api.MessageInterface, error) {
	switch {
	case msg.Kind == domain.MessageApprovalCard && msg.Card != nil:
		return []messaging_api.MessageInterface{flexMessage(BuildApprovalFlex(*msg.Card), msg.PlainText())}, nil
	case msg.Kind == domain.MessageTaskReport && msg.Report != nil:
		return []messaging_api.MessageInterface{flexMessage(BuildReportFlex(*msg.Report), msg.PlainText())}, nil
	default:
		return textMessages(msg.PlainText())
	}
}

// textMessages splits text into LINE text messages.
func textMessages(text string) ([]messaging_api.MessageInterface, error) {
	chunks := splitText(text, MaxTextUnits, MaxMessagesPerRequest)
	if len(chunks) == 0 {
		return nil, errors.New("message has no text to send")
	}
	out := make([]messaging_api.MessageInterface, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, &messaging_api.TextMessage{Text: c})
	}
	return out, nil
}

// flexMessage wraps a bubble with an alt text derived from the plain-text
// rendering of the message.
func flexMessage(bubble *messaging_api.FlexBubble, plain string) *messaging_api.FlexMessage {
	return &messaging_api.FlexMessage{AltText: AltText(plain), Contents: bubble}
}

// AltText turns a plain-text rendering into a Flex Message altText: trimmed,
// never empty and within LINE's 400-character limit.
func AltText(plain string) string {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return fallbackAltText
	}
	return truncateUnits(plain, MaxAltTextUnits)
}
