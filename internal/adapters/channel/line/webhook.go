package line

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/webhook"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// User-facing notices attached to EventUnsupported events.
const (
	NoticeUnsupportedMessage = "目前僅支援文字與語音訊息，請改用文字或語音告訴我。"
	NoticeVoiceDisabled      = "目前尚未開放語音辨識，請直接輸入文字訊息。"
	NoticeVoiceDownload      = "語音訊息下載失敗，請稍後再傳一次，或直接輸入文字。"
	NoticeVoiceTooLarge      = "語音訊息太長，超過可處理的上限，請分段錄製後再傳，或直接輸入文字。"
	NoticeVoiceFailed        = "語音辨識暫時發生問題，請稍後再試一次，或直接輸入文字。"
	NoticeVoiceEmpty         = "沒有聽清楚這段語音，請再錄一次，或直接輸入文字。"
	NoticeInvalidAction      = "無法辨識這個按鈕操作，請使用最新的審批卡片再試一次。"
)

const (
	voiceFilename      = "voice.m4a"
	defaultAudioType   = "audio/m4a"
	contentProviderAPI = webhook.ContentProviderTYPE_LINE
)

var errAudioTooLarge = errors.New("audio exceeds size limit")

// ParseWebhook implements ports.ChannelAdapter. It verifies X-Line-Signature
// over the raw body, then converts every event it understands. A problem with
// one event never fails the webhook: that event becomes EventUnsupported.
func (a *Adapter) ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error) {
	signature := r.Header.Get(SignatureHeader)
	if signature == "" {
		return nil, fmt.Errorf("line: missing %s header: %w", SignatureHeader, ports.ErrInvalidSignature)
	}
	if r.Body == nil {
		return nil, fmt.Errorf("line: empty request body: %w", ports.ErrBadWebhook)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("line: read webhook body: %w: %w", ports.ErrBadWebhook, err)
	}
	if int64(len(body)) > MaxWebhookBodyBytes {
		return nil, fmt.Errorf("line: webhook body exceeds %d bytes: %w", MaxWebhookBodyBytes, ports.ErrBadWebhook)
	}
	if !webhook.ValidateSignature(a.secret, signature, body) {
		return nil, fmt.Errorf("line: %w", ports.ErrInvalidSignature)
	}

	var cb webhook.CallbackRequest
	if err := json.Unmarshal(body, &cb); err != nil {
		// The SDK error is safe to wrap; never echo the body itself.
		return nil, fmt.Errorf("line: decode webhook: %w: %w", ports.ErrBadWebhook, err)
	}

	// LINE may give up on the HTTP request before a voice message has been
	// downloaded and transcribed. The events are ours to process either way,
	// so that work is detached from the request's cancellation and bounded
	// by its own deadline instead.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), a.voiceTimeout)
	defer cancel()
	events := make([]domain.IncomingEvent, 0, len(cb.Events))
	for _, raw := range cb.Events {
		ev, ok := a.convertEvent(ctx, raw)
		if !ok {
			continue
		}
		events = append(events, ev)
	}
	a.log.DebugContext(ctx, "line webhook parsed", "received", len(cb.Events), "accepted", len(events))
	return events, nil
}

// convertEvent turns one LINE event into an IncomingEvent. It reports false
// for events the core does not care about.
func (a *Adapter) convertEvent(ctx context.Context, raw webhook.EventInterface) (domain.IncomingEvent, bool) {
	switch e := raw.(type) {
	case webhook.MessageEvent:
		ev, ok := a.baseEvent(raw.GetType(), e.WebhookEventId, e.Source, e.ReplyToken, e.Timestamp)
		if !ok {
			return ev, false
		}
		a.convertMessage(ctx, &ev, e.Message)
		return ev, true

	case webhook.PostbackEvent:
		ev, ok := a.baseEvent(raw.GetType(), e.WebhookEventId, e.Source, e.ReplyToken, e.Timestamp)
		if !ok {
			return ev, false
		}
		if e.Postback == nil {
			a.unsupported(ctx, &ev, slog.LevelWarn, NoticeInvalidAction, "postback without data")
			return ev, true
		}
		action, err := domain.ParseCardAction(e.Postback.Data)
		if err != nil {
			a.unsupported(ctx, &ev, slog.LevelWarn, NoticeInvalidAction, "invalid postback data", "error", err)
			return ev, true
		}
		ev.Kind = domain.EventAction
		ev.Action = &action
		return ev, true

	case webhook.FollowEvent:
		ev, ok := a.baseEvent(raw.GetType(), e.WebhookEventId, e.Source, e.ReplyToken, e.Timestamp)
		if !ok {
			return ev, false
		}
		ev.Kind = domain.EventFollow
		return ev, true

	default:
		a.log.DebugContext(ctx, "line event skipped", "type", raw.GetType())
		return domain.IncomingEvent{}, false
	}
}

// baseEvent fills the fields every converted event shares. It reports false
// when the event has no sender user ID (e.g. a group event from a user who
// has not agreed to share their profile).
func (a *Adapter) baseEvent(typ, id string, src webhook.SourceInterface, replyToken string, tsMillis int64) (domain.IncomingEvent, bool) {
	userID := sourceUserID(src)
	if userID == "" {
		a.log.Debug("line event without user id skipped", "type", typ, "event_id", id)
		return domain.IncomingEvent{}, false
	}
	occurred := a.clock.Now()
	if tsMillis > 0 {
		occurred = time.UnixMilli(tsMillis).UTC()
	}
	return domain.IncomingEvent{
		ID:             id,
		Channel:        domain.ChannelLINE,
		ExternalUserID: userID,
		ReplyToken:     replyToken,
		OccurredAt:     occurred,
	}, true
}

// sourceUserID returns the sending user's ID for user, group and room
// sources, or "" when there is none.
func sourceUserID(src webhook.SourceInterface) string {
	switch s := src.(type) {
	case webhook.UserSource:
		return s.UserId
	case *webhook.UserSource:
		return s.UserId
	case webhook.GroupSource:
		return s.UserId
	case *webhook.GroupSource:
		return s.UserId
	case webhook.RoomSource:
		return s.UserId
	case *webhook.RoomSource:
		return s.UserId
	default:
		return ""
	}
}

// convertMessage fills ev from a message event's content.
func (a *Adapter) convertMessage(ctx context.Context, ev *domain.IncomingEvent, msg webhook.MessageContentInterface) {
	switch m := msg.(type) {
	case webhook.TextMessageContent:
		ev.Kind = domain.EventText
		ev.Text = stripFeedbackFillIn(m.Text)
	case webhook.AudioMessageContent:
		a.convertAudio(ctx, ev, m)
	default:
		typ := "none"
		if msg != nil {
			typ = msg.GetType()
		}
		a.unsupported(ctx, ev, slog.LevelInfo, NoticeUnsupportedMessage, "unsupported message type", "message_type", typ)
	}
}

// convertAudio downloads and transcribes a voice message.
func (a *Adapter) convertAudio(ctx context.Context, ev *domain.IncomingEvent, m webhook.AudioMessageContent) {
	if a.transcriber == nil {
		a.unsupported(ctx, ev, slog.LevelWarn, NoticeVoiceDisabled, "voice message received but no transcriber is configured")
		return
	}
	if m.ContentProvider != nil && m.ContentProvider.Type != "" && m.ContentProvider.Type != contentProviderAPI {
		// External content is hosted elsewhere and not served by the
		// content API; fetching arbitrary URLs is deliberately not done.
		a.unsupported(ctx, ev, slog.LevelWarn, NoticeVoiceDownload, "voice message has external content provider")
		return
	}
	audio, contentType, err := a.downloadContent(ctx, m.Id)
	switch {
	case errors.Is(err, errAudioTooLarge):
		a.unsupported(ctx, ev, slog.LevelInfo, NoticeVoiceTooLarge, "voice message too large", "message_id", m.Id, "limit_bytes", a.maxAudioBytes)
		return
	case err != nil:
		a.unsupported(ctx, ev, slog.LevelWarn, NoticeVoiceDownload, "voice message download failed", "message_id", m.Id, "error", err)
		return
	}
	text, err := a.transcriber.Transcribe(ctx, ports.TranscribeRequest{
		Audio:       bytes.NewReader(audio),
		Filename:    voiceFilename,
		ContentType: contentType,
		Language:    a.sttLanguage,
		Prompt:      a.sttPrompt,
	})
	if err != nil {
		a.unsupported(ctx, ev, slog.LevelWarn, NoticeVoiceFailed, "voice transcription failed", "message_id", m.Id, "error", err)
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		a.unsupported(ctx, ev, slog.LevelInfo, NoticeVoiceEmpty, "voice transcription returned no text", "message_id", m.Id)
		return
	}
	ev.Kind = domain.EventText
	ev.Text = text
	ev.Transcribed = true
	a.log.DebugContext(ctx, "voice message transcribed", "message_id", m.Id, "audio_bytes", len(audio), "text_runes", len([]rune(text)))
}

// downloadContent fetches a message's binary content, refusing anything
// larger than maxAudioBytes. It returns the bytes and their content type.
func (a *Adapter) downloadContent(ctx context.Context, messageID string) ([]byte, string, error) {
	client, err := a.blob(ctx)
	if err != nil {
		return nil, "", err
	}
	_, res, err := client.GetMessageContentWithHttpInfo(messageID)
	if err != nil {
		// On a non-2xx status the SDK has already drained the body and
		// returns the response only for its status code.
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		return nil, "", newAPIError("content", res, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.ContentLength > a.maxAudioBytes {
		return nil, "", errAudioTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, a.maxAudioBytes+1))
	if err != nil {
		return nil, "", newAPIError("content", res, fmt.Errorf("read body: %w", err))
	}
	if int64(len(data)) > a.maxAudioBytes {
		return nil, "", errAudioTooLarge
	}
	return data, audioContentType(res.Header.Get("Content-Type")), nil
}

// audioContentType normalises a response Content-Type, defaulting to
// audio/m4a (LINE voice messages are m4a) when it is missing or generic.
func audioContentType(header string) string {
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil || mediaType == "" || mediaType == "application/octet-stream" {
		return defaultAudioType
	}
	return mediaType
}

// unsupported turns ev into EventUnsupported with a user-facing notice and
// logs why at the given level (never with message content).
func (a *Adapter) unsupported(ctx context.Context, ev *domain.IncomingEvent, level slog.Level, notice, reason string, attrs ...any) {
	ev.Kind = domain.EventUnsupported
	ev.Text = ""
	ev.Transcribed = false
	ev.Action = nil
	ev.Notice = notice
	args := append([]any{"event_id", ev.ID, "reason", reason}, attrs...)
	a.log.Log(ctx, level, "line event converted to unsupported", args...)
}

// stripFeedbackFillIn removes the prompt this adapter pre-fills into the
// keyboard when the reviewer taps the reject button (see feedbackFillIn), so
// the core receives only what the reviewer typed. A message that consists of
// nothing but the prompt is passed through unchanged.
func stripFeedbackFillIn(text string) string {
	trimmed := strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(trimmed, feedbackFillIn); ok {
		if rest = strings.TrimSpace(rest); rest != "" {
			return rest
		}
	}
	return text
}
