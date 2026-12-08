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

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"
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
// Events in standby mode and events from group or multi-person chats are
// dropped.
//
// Voice messages are transcribed here, which can take longer than the 2
// seconds LINE waits for a webhook response before it records a
// request_timeout. When webhook redelivery is enabled LINE may then send the
// same event again (same webhookEventId, isRedelivery true); voiceCache
// keeps this process from transcribing it a second time.
//
// Because of that delay, a text a user types right after a voice message
// would otherwise overtake it (LINE sends the two as separate, concurrent
// webhooks). A request therefore returns only after every earlier request of
// the same user that carried a voice message, or was queued behind one, has
// been handed to the core, waiting at most the voice timeout plus a margin
// (see orderGate). The gate is per process: with several replicas behind a
// load balancer the two webhooks can reach different replicas and the order
// is then not guaranteed.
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

	// Keep this request behind the same users' earlier voice-carrying
	// requests and the requests queued behind them (see orderGate). If
	// conversion panics the ticket is released at once, so later requests
	// are not held for nothing.
	entered := time.Now()
	users, voiceUsers := orderUsers(cb.Events)
	earlier, ticket := a.order.join(users, voiceUsers)
	handedOff := false
	defer func() {
		if !handedOff {
			a.order.release(ticket)
		}
	}()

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
	a.order.wait(ctx, earlier, entered.Add(a.voiceTimeout+a.order.margin))
	a.order.handOff(r.Context(), ticket)
	handedOff = true
	a.log.DebugContext(ctx, "line webhook parsed", "received", len(cb.Events), "accepted", len(events))
	return events, nil
}

// eventMeta holds the properties every LINE webhook event shares.
type eventMeta struct {
	typ        string
	id         string
	source     webhook.SourceInterface
	replyToken string
	tsMillis   int64
	mode       webhook.EventMode
	redelivery bool
}

func metaOf(typ, id string, src webhook.SourceInterface, replyToken string, ts int64, mode webhook.EventMode, dc *webhook.DeliveryContext) eventMeta {
	return eventMeta{
		typ: typ, id: id, source: src, replyToken: replyToken, tsMillis: ts, mode: mode,
		redelivery: dc != nil && dc.IsRedelivery,
	}
}

// convertEvent turns one LINE event into an IncomingEvent. It reports false
// for events the core does not care about.
func (a *Adapter) convertEvent(ctx context.Context, raw webhook.EventInterface) (domain.IncomingEvent, bool) {
	switch e := raw.(type) {
	case webhook.MessageEvent:
		m := metaOf(raw.GetType(), e.WebhookEventId, e.Source, e.ReplyToken, e.Timestamp, e.Mode, e.DeliveryContext)
		ev, ok := a.baseEvent(ctx, m)
		if !ok {
			return ev, false
		}
		a.convertMessage(ctx, &ev, m, e.Message)
		return ev, true

	case webhook.PostbackEvent:
		ev, ok := a.baseEvent(ctx, metaOf(raw.GetType(), e.WebhookEventId, e.Source, e.ReplyToken, e.Timestamp, e.Mode, e.DeliveryContext))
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
		ev, ok := a.baseEvent(ctx, metaOf(raw.GetType(), e.WebhookEventId, e.Source, e.ReplyToken, e.Timestamp, e.Mode, e.DeliveryContext))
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
// for events the bot must not act on:
//   - standby mode: another module owns the chat, and LINE says a bot that
//     receives a standby event shouldn't send any messages;
//   - anything but a one-to-one chat (groups and multi-person chats): the
//     product is a personal assistant, and treating group chatter as
//     commands or feedback (or answering it in the group) would be wrong.
//     Such events are ignored silently.
func (a *Adapter) baseEvent(ctx context.Context, m eventMeta) (domain.IncomingEvent, bool) {
	if m.mode == webhook.EventMode_STANDBY {
		a.log.DebugContext(ctx, "line event skipped: channel in standby mode", "type", m.typ, "event_id", m.id)
		return domain.IncomingEvent{}, false
	}
	userID, ok := oneToOneUserID(m.source)
	if !ok {
		a.log.DebugContext(ctx, "line event skipped: not a one-to-one chat", "type", m.typ, "event_id", m.id, "source", sourceType(m.source))
		return domain.IncomingEvent{}, false
	}
	occurred := a.clock.Now()
	if m.tsMillis > 0 {
		occurred = time.UnixMilli(m.tsMillis).UTC()
	}
	return domain.IncomingEvent{
		ID:             m.id,
		Channel:        domain.ChannelLINE,
		ExternalUserID: userID,
		ReplyToken:     m.replyToken,
		OccurredAt:     occurred,
	}, true
}

// oneToOneUserID returns the sender of a one-to-one chat event. It reports
// false for group and multi-person chat sources, unknown sources and a user
// source without a user ID.
func oneToOneUserID(src webhook.SourceInterface) (string, bool) {
	switch s := src.(type) {
	case webhook.UserSource:
		return s.UserId, s.UserId != ""
	case *webhook.UserSource:
		return s.UserId, s != nil && s.UserId != ""
	default:
		return "", false
	}
}

// sourceType names a source for logs.
func sourceType(src webhook.SourceInterface) string {
	if src == nil {
		return "none"
	}
	return src.GetType()
}

// convertMessage fills ev from a message event's content.
func (a *Adapter) convertMessage(ctx context.Context, ev *domain.IncomingEvent, meta eventMeta, msg webhook.MessageContentInterface) {
	switch m := msg.(type) {
	case webhook.TextMessageContent:
		ev.Kind = domain.EventText
		ev.Text, ev.ExplicitFeedback = stripFeedbackFillIn(m.Text)
	case webhook.AudioMessageContent:
		a.convertAudio(ctx, ev, meta, m)
	default:
		typ := "none"
		if msg != nil {
			typ = msg.GetType()
		}
		a.unsupported(ctx, ev, slog.LevelInfo, NoticeUnsupportedMessage, "unsupported message type", "message_type", typ)
	}
}

// convertAudio downloads and transcribes a voice message, unless the
// sender is known to be unbound or this process has already transcribed the
// same webhook event (see voiceCache).
func (a *Adapter) convertAudio(ctx context.Context, ev *domain.IncomingEvent, meta eventMeta, m webhook.AudioMessageContent) {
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
	if !a.senderMayUseVoice(ctx, ev.ExternalUserID) {
		a.unsupported(ctx, ev, slog.LevelInfo, NoticeVoiceDisabled, "voice message from an unknown sender not transcribed")
		return
	}

	for {
		entry, owner := a.voices.claim(ev.ID)
		if owner {
			a.transcribeOwned(ctx, ev, m, entry)
			return
		}
		r, outcome := a.voices.wait(ctx, entry)
		switch outcome {
		case waitDone:
			applyVoiceResult(ev, r)
			a.log.InfoContext(ctx, "voice message already transcribed by this process, reusing the result",
				"event_id", ev.ID, "message_id", m.Id, "redelivery", meta.redelivery)
			return
		case waitReleased:
			// The first delivery gave up without a result; try again
			// (this call may now become the owner).
			a.log.InfoContext(ctx, "first delivery's transcription was abandoned, transcribing again",
				"event_id", ev.ID, "message_id", m.Id, "redelivery", meta.redelivery)
			continue
		default:
			a.unsupported(ctx, ev, slog.LevelWarn, NoticeVoiceFailed, "timed out waiting for the first delivery's transcription", "message_id", m.Id, "redelivery", meta.redelivery)
			return
		}
	}
}

// transcribeOwned transcribes m for the cache entry this call owns and
// publishes the result. If transcription panics (or otherwise never gets to
// publish), the entry is released instead, so that waiters and later
// deliveries of the same event transcribe for themselves rather than wait
// for a result that will never come; the panic then continues.
func (a *Adapter) transcribeOwned(ctx context.Context, ev *domain.IncomingEvent, m webhook.AudioMessageContent, entry *voiceEntry) {
	finished := false
	defer func() {
		if !finished {
			a.voices.release(entry)
		}
	}()
	a.transcribeVoice(ctx, ev, m)
	a.voices.finish(entry, voiceResult{kind: ev.Kind, text: ev.Text, transcribed: ev.Transcribed, notice: ev.Notice})
	finished = true
}

// senderMayUseVoice consults Config.KnownSender. It fails open: without the
// hook, or when the hook errors, the voice message is transcribed.
func (a *Adapter) senderMayUseVoice(ctx context.Context, externalUserID string) bool {
	if a.knownSender == nil {
		return true
	}
	known, err := a.knownSender(ctx, externalUserID)
	if err != nil {
		a.log.WarnContext(ctx, "sender lookup failed, transcribing the voice message anyway", "error", err)
		return true
	}
	return known
}

func applyVoiceResult(ev *domain.IncomingEvent, r voiceResult) {
	ev.Kind = r.kind
	ev.Text = r.text
	ev.Transcribed = r.transcribed
	ev.Notice = r.notice
}

// transcribeVoice downloads the audio of m and runs it through the
// transcriber, filling ev with the text or with a notice.
func (a *Adapter) transcribeVoice(ctx context.Context, ev *domain.IncomingEvent, m webhook.AudioMessageContent) {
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
	switch {
	case errors.Is(err, ports.ErrTranscriptionUnavailable):
		// A configuration problem, not a passing one: asking the user to
		// try again would only repeat the failure.
		a.unsupported(ctx, ev, slog.LevelError, NoticeVoiceDisabled, "speech-to-text is not available as configured", "message_id", m.Id, "error", err)
		return
	case err != nil:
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

// defaultContentPoll is the backoff between checks of a voice message's
// preparation status; the last wait repeats until the voice deadline.
var defaultContentPoll = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}

// downloadContent fetches a message's binary content, refusing anything
// larger than maxAudioBytes. It returns the bytes and their content type.
//
// LINE answers 202 with no body while a large audio or video file is still
// being prepared. downloadContent then polls the documented preparation
// status endpoint with backoff, within ctx's deadline (the voice timeout),
// and downloads again once the status is "succeeded".
func (a *Adapter) downloadContent(ctx context.Context, messageID string) ([]byte, string, error) {
	for attempt := 0; ; attempt++ {
		data, contentType, err := a.fetchContent(ctx, messageID)
		if !errors.Is(err, errContentNotReady) {
			return data, contentType, err
		}
		if err := a.waitForContent(ctx, messageID); err != nil {
			return nil, "", err
		}
		if attempt >= maxContentFetches-1 {
			return nil, "", fmt.Errorf("content still not ready after %d downloads: %w", maxContentFetches, errContentNotReady)
		}
	}
}

// maxContentFetches bounds the downloads of one message in case LINE keeps
// answering 202 although the preparation status says "succeeded".
const maxContentFetches = 3

// errContentNotReady is LINE's 202: the content is still being prepared.
var errContentNotReady = errors.New("content is still being prepared")

// errEmptyContent is a 200 without any bytes; it is never transcribed.
var errEmptyContent = errors.New("content is empty")

// fetchContent makes one download attempt.
func (a *Adapter) fetchContent(ctx context.Context, messageID string) ([]byte, string, error) {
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
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusAccepted:
		return nil, "", errContentNotReady
	default:
		return nil, "", newAPIError("content", res, fmt.Errorf("unexpected status %d", res.StatusCode))
	}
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
	if len(data) == 0 {
		return nil, "", errEmptyContent
	}
	return data, audioContentType(res.Header.Get("Content-Type")), nil
}

// waitForContent polls the preparation status until it is "succeeded". It
// fails when preparation failed, the status call fails, or ctx ends.
func (a *Adapter) waitForContent(ctx context.Context, messageID string) error {
	for i := 0; ; i++ {
		delay := a.contentPoll[min(i, len(a.contentPoll)-1)]
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("waiting for content preparation: %w: %w", errContentNotReady, ctx.Err())
		case <-timer.C:
		}
		client, err := a.blob(ctx)
		if err != nil {
			return err
		}
		res, status, err := client.GetMessageContentTranscodingByMessageIdWithHttpInfo(messageID)
		if err != nil {
			if res != nil && res.Body != nil {
				_ = res.Body.Close()
			}
			return newAPIError("transcoding", res, err)
		}
		switch status.Status {
		case messaging_api.GetMessageContentTranscodingResponseSTATUS_SUCCEEDED:
			return nil
		case messaging_api.GetMessageContentTranscodingResponseSTATUS_FAILED:
			return errors.New("LINE failed to prepare the content")
		}
		a.log.DebugContext(ctx, "voice content still being prepared", "message_id", messageID, "status", string(status.Status))
	}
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
// the core receives only what the reviewer typed. explicit reports that the
// text began with the prompt, i.e. that it was typed as revision feedback.
// A message that consists of nothing but the prompt carries no feedback and
// becomes "" (still explicit): the core then asks for the feedback again
// instead of taking the prompt for it.
func stripFeedbackFillIn(text string) (stripped string, explicit bool) {
	trimmed := strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(trimmed, feedbackFillIn); ok {
		return strings.TrimSpace(rest), true
	}
	return text, false
}
