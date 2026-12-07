package mock

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// MaxWebhookBytes is the largest webhook body ParseWebhook accepts.
const MaxWebhookBytes = 1 << 20

// Event types accepted in the "type" field of a webhook event.
const (
	TypeText   = "text"
	TypeVoice  = "voice"
	TypeAction = "action"
	TypeFollow = "follow"
)

// VoiceFilename is the file name handed to the Transcriber for simulated
// voice messages.
const VoiceFilename = "voice.m4a"

// User-facing notices for voice messages that could not be turned into text.
const (
	noticeTranscribeFailed = "抱歉，語音辨識失敗，請再試一次或改用文字訊息。"
	noticeNoSpeech         = "抱歉，這則語音訊息沒有辨識出任何文字，請再說一次或改用文字訊息。"
	noticeNoTranscriber    = "抱歉，目前無法處理語音訊息，請改用文字訊息。"
)

// WebhookEvent is one simulated platform event as posted to the webhook.
// A webhook body is either {"events":[...]} or a single WebhookEvent.
type WebhookEvent struct {
	// EventID de-duplicates redelivery; a unique ID is generated when empty.
	EventID string `json:"event_id,omitempty"`
	// UserID is the mock platform account, e.g. "mock-boss". Required.
	UserID string `json:"user_id"`
	// Type is text, voice, action or follow. When empty it is action if
	// Action or ActionData is present, else text.
	Type string `json:"type,omitempty"`
	// Text is the message; for voice it is what the user "said" when no
	// audio is supplied. An explicit "type":"text" may carry empty text, the
	// way a chat platform can deliver a message that holds nothing but a
	// stripped prompt; an event without a type needs text.
	Text string `json:"text,omitempty"`
	// AudioBase64 is optional voice audio, transcribed with Config.Transcriber.
	AudioBase64 string `json:"audio_base64,omitempty"`
	// Action is a card-button click given field by field.
	Action *WebhookAction `json:"action,omitempty"`
	// ActionData is a click given as domain.CardAction.Encode() output.
	ActionData string `json:"action_data,omitempty"`
	// Comment is reviewer feedback accompanying ActionData (or Action).
	Comment string `json:"comment,omitempty"`
	// ReplyToken is passed through to domain.IncomingEvent.ReplyToken.
	ReplyToken string `json:"reply_token,omitempty"`
	// ExplicitFeedback simulates text typed through the platform's "give
	// revision feedback" affordance (on LINE, the keyboard the reject button
	// opens): it sets domain.IncomingEvent.ExplicitFeedback. Optional,
	// default false. It applies to text and voice events (for voice, to the
	// transcribed text) and is rejected on action and follow events.
	ExplicitFeedback bool `json:"explicit_feedback,omitempty"`
}

// WebhookAction is the explicit form of a card-button click.
type WebhookAction struct {
	Type     domain.ActionType `json:"type"`
	TaskID   string            `json:"task_id"`
	Revision int               `json:"revision"`
	Comment  string            `json:"comment,omitempty"`
}

// ParseWebhook implements ports.ChannelAdapter. See WebhookEvent for the
// accepted body.
func (a *Adapter) ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error) {
	if !a.authorized(r) {
		return nil, ports.ErrInvalidSignature
	}
	if r.Body == nil {
		return nil, fmt.Errorf("%w: empty body", ports.ErrBadWebhook)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBytes+1))
	if err != nil {
		return nil, fmt.Errorf("mock webhook: read body: %w", err)
	}
	if len(body) > MaxWebhookBytes {
		return nil, fmt.Errorf("%w: body exceeds %d bytes", ports.ErrBadWebhook, MaxWebhookBytes)
	}
	events, err := decodeEvents(body)
	if err != nil {
		return nil, err
	}

	now := a.clock.Now()
	out := make([]domain.IncomingEvent, 0, len(events))
	for i, we := range events {
		ev, err := a.convert(r.Context(), we, now)
		if err != nil {
			if ctxErr := r.Context().Err(); ctxErr != nil {
				return nil, fmt.Errorf("mock webhook: %w", ctxErr)
			}
			return nil, fmt.Errorf("%w: events[%d]: %w", ports.ErrBadWebhook, i, err)
		}
		out = append(out, ev)
	}
	a.log.Debug("mock webhook parsed", slog.Int("events", len(out)))
	return out, nil
}

// decodeEvents accepts {"events":[...]} or a single event object.
func decodeEvents(body []byte) ([]WebhookEvent, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, fmt.Errorf("%w: empty body", ports.ErrBadWebhook)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("%w: body must be a JSON object: %v", ports.ErrBadWebhook, err)
	}
	if raw, ok := probe["events"]; ok {
		var events []WebhookEvent
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, fmt.Errorf("%w: \"events\" must be an array of event objects, got null", ports.ErrBadWebhook)
		}
		if err := json.Unmarshal(raw, &events); err != nil {
			return nil, fmt.Errorf("%w: \"events\" must be an array of event objects: %v", ports.ErrBadWebhook, err)
		}
		return events, nil
	}
	var ev WebhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("%w: invalid event object: %v", ports.ErrBadWebhook, err)
	}
	return []WebhookEvent{ev}, nil
}

// errNoSpeech is returned by transcribe when the transcriber produced no text.
var errNoSpeech = errors.New("transcription produced no text")

// convert maps one webhook event to a domain event. Errors it returns are
// validation messages; the caller wraps them in ports.ErrBadWebhook.
func (a *Adapter) convert(ctx context.Context, we WebhookEvent, now time.Time) (domain.IncomingEvent, error) {
	userID := strings.TrimSpace(we.UserID)
	if userID == "" {
		return domain.IncomingEvent{}, errors.New("user_id is required")
	}
	id := we.EventID
	if id == "" {
		id = "mock-" + domain.NewID()
	}
	ev := domain.IncomingEvent{
		ID:             id,
		Channel:        domain.ChannelMock,
		ExternalUserID: userID,
		ReplyToken:     we.ReplyToken,
		OccurredAt:     now,
	}

	typ := we.Type
	explicitText := typ == TypeText
	if typ == "" {
		typ = TypeText
		if we.Action != nil || we.ActionData != "" {
			typ = TypeAction
		}
	}

	if we.ExplicitFeedback && typ != TypeText && typ != TypeVoice {
		return domain.IncomingEvent{}, fmt.Errorf("explicit_feedback applies only to text and voice events, not %q", typ)
	}

	switch typ {
	case TypeText:
		text := strings.TrimSpace(we.Text)
		if text == "" && !explicitText {
			return domain.IncomingEvent{}, errors.New(`text is required (send "type":"text" to simulate an empty message)`)
		}
		ev.Kind = domain.EventText
		ev.Text = text
		ev.ExplicitFeedback = we.ExplicitFeedback

	case TypeVoice:
		return a.convertVoice(ctx, ev, we)

	case TypeAction:
		action, err := parseAction(we)
		if err != nil {
			return domain.IncomingEvent{}, err
		}
		ev.Kind = domain.EventAction
		ev.Action = &action

	case TypeFollow:
		ev.Kind = domain.EventFollow

	default:
		return domain.IncomingEvent{}, fmt.Errorf("unknown event type %q (want text, voice, action or follow)", typ)
	}
	return ev, nil
}

// convertVoice turns a simulated voice message into transcribed text. A
// transcription problem yields EventUnsupported with a Notice, never an
// error; only a malformed payload is an error.
func (a *Adapter) convertVoice(ctx context.Context, ev domain.IncomingEvent, we WebhookEvent) (domain.IncomingEvent, error) {
	if we.AudioBase64 == "" {
		text := strings.TrimSpace(we.Text)
		if text == "" {
			return domain.IncomingEvent{}, errors.New("a voice event needs text (what the user said) or audio_base64")
		}
		ev.Kind = domain.EventText
		ev.Text = text
		ev.Transcribed = true
		ev.ExplicitFeedback = we.ExplicitFeedback
		return ev, nil
	}

	audio, err := base64.StdEncoding.DecodeString(we.AudioBase64)
	if err != nil {
		return domain.IncomingEvent{}, fmt.Errorf("audio_base64 is not valid base64: %v", err)
	}
	if len(audio) == 0 {
		return domain.IncomingEvent{}, errors.New("audio_base64 decodes to no audio")
	}

	text, err := a.transcribe(ctx, audio)
	if err != nil && ctx.Err() != nil {
		// The request itself was abandoned: that is not the user's fault and
		// must not be answered with a notice.
		return domain.IncomingEvent{}, err
	}
	if err != nil {
		ev.Kind = domain.EventUnsupported
		switch {
		case a.transcriber == nil:
			ev.Notice = noticeNoTranscriber
			a.log.Warn("mock voice message dropped: no transcriber configured",
				slog.String("user_id", ev.ExternalUserID), slog.String("event_id", ev.ID))
		case errors.Is(err, ports.ErrTranscriptionUnavailable):
			// Retrying cannot help, so do not ask the user to try again.
			ev.Notice = noticeNoTranscriber
			a.log.Error("mock voice message dropped: speech-to-text is not available",
				slog.String("user_id", ev.ExternalUserID), slog.String("event_id", ev.ID),
				slog.Any("error", err))
		case errors.Is(err, errNoSpeech):
			ev.Notice = noticeNoSpeech
			a.log.Info("mock voice message produced no text",
				slog.String("user_id", ev.ExternalUserID), slog.String("event_id", ev.ID))
		default:
			ev.Notice = noticeTranscribeFailed
			a.log.Warn("mock voice transcription failed",
				slog.String("user_id", ev.ExternalUserID), slog.String("event_id", ev.ID),
				slog.Any("error", err))
		}
		return ev, nil
	}
	ev.Kind = domain.EventText
	ev.Text = text
	ev.Transcribed = true
	ev.ExplicitFeedback = we.ExplicitFeedback
	return ev, nil
}

// transcribe runs audio through the configured Transcriber.
func (a *Adapter) transcribe(ctx context.Context, audio []byte) (string, error) {
	if a.transcriber == nil {
		return "", errors.New("no transcriber configured")
	}
	text, err := a.transcriber.Transcribe(ctx, ports.TranscribeRequest{
		Audio:       bytes.NewReader(audio),
		Filename:    VoiceFilename,
		ContentType: "audio/m4a",
	})
	if err != nil {
		return "", fmt.Errorf("transcribe: %w", err)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errNoSpeech
	}
	return text, nil
}

// parseAction builds the clicked CardAction from either the explicit action
// object or the encoded action_data string.
func parseAction(we WebhookEvent) (domain.CardAction, error) {
	switch {
	case we.Action != nil && we.ActionData != "":
		return domain.CardAction{}, errors.New("give either action or action_data, not both")
	case we.ActionData != "":
		action, err := domain.ParseCardAction(we.ActionData)
		if err != nil {
			return domain.CardAction{}, fmt.Errorf("action_data: %w", err)
		}
		action.Comment = strings.TrimSpace(we.Comment)
		return action, nil
	case we.Action != nil:
		act := we.Action
		if act.Type != domain.ActionApprove && act.Type != domain.ActionReject {
			return domain.CardAction{}, fmt.Errorf("action.type must be %q or %q, got %q",
				domain.ActionApprove, domain.ActionReject, act.Type)
		}
		if strings.TrimSpace(act.TaskID) == "" {
			return domain.CardAction{}, errors.New("action.task_id is required")
		}
		if act.Revision < 0 {
			return domain.CardAction{}, fmt.Errorf("action.revision must not be negative, got %d", act.Revision)
		}
		comment := act.Comment
		if comment == "" {
			comment = we.Comment
		}
		return domain.CardAction{
			Type:     act.Type,
			TaskID:   strings.TrimSpace(act.TaskID),
			Revision: act.Revision,
			Comment:  strings.TrimSpace(comment),
		}, nil
	default:
		return domain.CardAction{}, errors.New("an action event needs action or action_data")
	}
}
