package line

import (
	"context"
	"errors"
	"fmt"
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
// When msg.ReplyToken is set a reply is tried first and any failure falls
// back to a push, which carries a fresh retry key so that LINE de-duplicates
// platform-level retries of the same push.
func (a *Adapter) SendMessage(ctx context.Context, recipientExternalID string, msg domain.OutboundMessage) error {
	if recipientExternalID == "" {
		return errors.New("line: send message: empty recipient")
	}
	messages, err := buildMessages(msg)
	if err != nil {
		return fmt.Errorf("line: send message: %w", err)
	}
	log := a.log.With("kind", string(msg.Kind), "messages", len(messages))

	if msg.ReplyToken != "" {
		err := a.reply(ctx, msg.ReplyToken, messages)
		if err == nil {
			log.DebugContext(ctx, "line reply sent")
			return nil
		}
		log.WarnContext(ctx, "line reply failed, falling back to push", "status", statusOf(err), "error", err)
	}

	retryKey := domain.NewID()
	if err := a.push(ctx, recipientExternalID, retryKey, messages); err != nil {
		return fmt.Errorf("line: send message: %w", err)
	}
	log.DebugContext(ctx, "line push sent", "retry_key", retryKey)
	return nil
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

func (a *Adapter) push(ctx context.Context, to, retryKey string, messages []messaging_api.MessageInterface) error {
	client, err := a.api(ctx)
	if err != nil {
		return err
	}
	res, _, err := client.PushMessageWithHttpInfo(&messaging_api.PushMessageRequest{
		To:       to,
		Messages: messages,
	}, retryKey)
	if err != nil {
		return newAPIError("push", res, err)
	}
	return nil
}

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
