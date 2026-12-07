package mock

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func webhookRequest(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/webhooks/mock", strings.NewReader(body))
}

func parse(t *testing.T, a *Adapter, body string) []domain.IncomingEvent {
	t.Helper()
	events, err := a.ParseWebhook(webhookRequest(body))
	if err != nil {
		t.Fatalf("ParseWebhook(%s): %v", body, err)
	}
	return events
}

func parseOne(t *testing.T, a *Adapter, body string) domain.IncomingEvent {
	t.Helper()
	events := parse(t, a, body)
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1: %+v", len(events), events)
	}
	return events[0]
}

func TestTypeIsMock(t *testing.T) {
	if got := New(Config{}).Type(); got != domain.ChannelMock {
		t.Fatalf("Type() = %q", got)
	}
}

func TestParseWebhookSingleText(t *testing.T) {
	a := newTestAdapter(t, Config{})
	ev := parseOne(t, a, `{"event_id":"e1","user_id":"mock-boss","type":"text","text":"  請小明整理報價  ","reply_token":"rt-1"}`)
	want := domain.IncomingEvent{
		ID:             "e1",
		Channel:        domain.ChannelMock,
		ExternalUserID: "mock-boss",
		Kind:           domain.EventText,
		Text:           "請小明整理報價",
		ReplyToken:     "rt-1",
		OccurredAt:     testNow,
	}
	if ev != want {
		t.Fatalf("event = %+v, want %+v", ev, want)
	}
}

func TestParseWebhookDefaultsToText(t *testing.T) {
	a := newTestAdapter(t, Config{})
	ev := parseOne(t, a, `{"user_id":"mock-boss","text":"你好"}`)
	if ev.Kind != domain.EventText || ev.Text != "你好" {
		t.Fatalf("event = %+v", ev)
	}
}

func TestParseWebhookGeneratesUniqueIDs(t *testing.T) {
	a := newTestAdapter(t, Config{})
	events := parse(t, a, `{"events":[{"user_id":"u","text":"a"},{"user_id":"u","text":"a"}]}`)
	if len(events) != 2 {
		t.Fatalf("got %d events", len(events))
	}
	if events[0].ID == "" || events[1].ID == "" || events[0].ID == events[1].ID {
		t.Fatalf("ids not unique: %q %q", events[0].ID, events[1].ID)
	}
	again := parseOne(t, a, `{"user_id":"u","text":"a"}`)
	if again.ID == events[0].ID || again.ID == events[1].ID {
		t.Fatalf("id reused across webhooks: %q", again.ID)
	}
}

func TestParseWebhookEnvelopeAllTypes(t *testing.T) {
	a := newTestAdapter(t, Config{})
	data := domain.CardAction{Type: domain.ActionReject, TaskID: "task-2", Revision: 3}.Encode()
	body := `{"events":[
		{"event_id":"1","user_id":"mock-boss","type":"text","text":"文字"},
		{"event_id":"2","user_id":"mock-boss","type":"voice","text":"語音內容"},
		{"event_id":"3","user_id":"mock-xiaoming","type":"action","action":{"type":"approve","task_id":"task-1","revision":2,"comment":"好"}},
		{"event_id":"4","user_id":"mock-xiaoming","action_data":"` + data + `","comment":"請補上交期"},
		{"event_id":"5","user_id":"mock-new","type":"follow"}
	]}`
	events := parse(t, a, body)
	if len(events) != 5 {
		t.Fatalf("got %d events", len(events))
	}
	for i, ev := range events {
		if ev.Channel != domain.ChannelMock || !ev.OccurredAt.Equal(testNow) {
			t.Errorf("event %d: channel %q occurred %v", i, ev.Channel, ev.OccurredAt)
		}
	}
	if e := events[0]; e.Kind != domain.EventText || e.Text != "文字" || e.Transcribed {
		t.Errorf("text event = %+v", e)
	}
	if e := events[1]; e.Kind != domain.EventText || e.Text != "語音內容" || !e.Transcribed {
		t.Errorf("voice event = %+v", e)
	}
	if e := events[2]; e.Kind != domain.EventAction || e.Action == nil ||
		*e.Action != (domain.CardAction{Type: domain.ActionApprove, TaskID: "task-1", Revision: 2, Comment: "好"}) {
		t.Errorf("action event = %+v (action %+v)", e, e.Action)
	}
	if e := events[3]; e.Kind != domain.EventAction || e.Action == nil ||
		*e.Action != (domain.CardAction{Type: domain.ActionReject, TaskID: "task-2", Revision: 3, Comment: "請補上交期"}) {
		t.Errorf("action_data event = %+v (action %+v)", e, e.Action)
	}
	if e := events[4]; e.Kind != domain.EventFollow || e.ExternalUserID != "mock-new" || e.ID != "5" {
		t.Errorf("follow event = %+v", e)
	}
}

func TestParseWebhookActionDefaults(t *testing.T) {
	a := newTestAdapter(t, Config{})
	// No type: an action object implies "action"; an event-level comment is
	// used when the action carries none.
	ev := parseOne(t, a, `{"user_id":"u","action":{"type":"reject","task_id":"t","revision":1},"comment":"價格太高"}`)
	if ev.Kind != domain.EventAction || ev.Action == nil || ev.Action.Comment != "價格太高" || ev.Action.Type != domain.ActionReject {
		t.Fatalf("event = %+v (action %+v)", ev, ev.Action)
	}
}

func TestParseWebhookEmptyEvents(t *testing.T) {
	a := newTestAdapter(t, Config{})
	events, err := a.ParseWebhook(webhookRequest(`{"events":[]}`))
	if err != nil || len(events) != 0 {
		t.Fatalf("got %v, %v; want no events and no error", events, err)
	}
}

func TestParseWebhookValidationErrors(t *testing.T) {
	tests := []struct {
		name, body, wantMsg string
	}{
		{"empty body", ``, "empty body"},
		{"not json", `hello`, "JSON object"},
		{"array top level", `[{"user_id":"u","text":"x"}]`, "JSON object"},
		{"trailing garbage", `{"user_id":"u","text":"x"} {}`, "JSON object"},
		{"events not array", `{"events":{"user_id":"u"}}`, "events"},
		{"events null", `{"events":null}`, "events"},
		{"missing user_id", `{"text":"x"}`, "user_id is required"},
		{"blank user_id", `{"user_id":"  ","text":"x"}`, "user_id is required"},
		{"missing text without type", `{"user_id":"u"}`, "text is required"},
		{"blank text without type", `{"user_id":"u","text":"   "}`, "text is required"},
		{"unknown type", `{"user_id":"u","type":"sticker"}`, `unknown event type "sticker"`},
		{"wrong field type", `{"user_id":123}`, "invalid event"},
		{"action missing", `{"user_id":"u","type":"action"}`, "needs action or action_data"},
		{"action bad type", `{"user_id":"u","action":{"type":"maybe","task_id":"t","revision":1}}`, "action.type"},
		{"action missing task", `{"user_id":"u","action":{"type":"approve","revision":1}}`, "action.task_id"},
		{"action negative revision", `{"user_id":"u","action":{"type":"approve","task_id":"t","revision":-1}}`, "action.revision"},
		{"action_data invalid", `{"user_id":"u","action_data":"garbage"}`, "action_data"},
		{"action and action_data", `{"user_id":"u","action":{"type":"approve","task_id":"t"},"action_data":"v=1&a=approve&t=t&r=1"}`, "not both"},
		{"voice without content", `{"user_id":"u","type":"voice"}`, "voice event needs"},
		{"voice bad base64", `{"user_id":"u","type":"voice","audio_base64":"***"}`, "base64"},
		{"bad event in envelope", `{"events":[{"user_id":"u","text":"ok"},{"user_id":"u"}]}`, "events[1]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAdapter(t, Config{})
			events, err := a.ParseWebhook(webhookRequest(tc.body))
			if !errors.Is(err, ports.ErrBadWebhook) {
				t.Fatalf("error = %v, want ErrBadWebhook", err)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error %q does not mention %q", err, tc.wantMsg)
			}
			if events != nil {
				t.Fatalf("events = %+v, want nil", events)
			}
		})
	}
}

func TestParseWebhookInvalidActionDataKeepsCause(t *testing.T) {
	a := newTestAdapter(t, Config{})
	_, err := a.ParseWebhook(webhookRequest(`{"user_id":"u","action_data":"v=9"}`))
	if !errors.Is(err, ports.ErrBadWebhook) || !errors.Is(err, domain.ErrInvalidAction) {
		t.Fatalf("error = %v, want ErrBadWebhook wrapping domain.ErrInvalidAction", err)
	}
}

func TestParseWebhookNilBody(t *testing.T) {
	a := newTestAdapter(t, Config{})
	r := webhookRequest("")
	r.Body = nil
	if _, err := a.ParseWebhook(r); !errors.Is(err, ports.ErrBadWebhook) {
		t.Fatalf("error = %v, want ErrBadWebhook", err)
	}
}

func TestParseWebhookBodyLimit(t *testing.T) {
	a := newTestAdapter(t, Config{})
	pad := strings.Repeat("x", MaxWebhookBytes)
	_, err := a.ParseWebhook(webhookRequest(`{"user_id":"u","text":"` + pad + `"}`))
	if !errors.Is(err, ports.ErrBadWebhook) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error = %v, want body-size ErrBadWebhook", err)
	}

	// Exactly at the limit is accepted.
	prefix, suffix := `{"user_id":"u","text":"`, `"}`
	body := prefix + strings.Repeat("y", MaxWebhookBytes-len(prefix)-len(suffix)) + suffix
	if _, err := a.ParseWebhook(webhookRequest(body)); err != nil {
		t.Fatalf("body of exactly %d bytes: %v", len(body), err)
	}
}

func TestParseWebhookToken(t *testing.T) {
	a := newTestAdapter(t, Config{Token: "s3cret"})
	body := `{"user_id":"u","text":"hi"}`

	for name, header := range map[string]string{"missing": "", "wrong": "nope", "prefix": "s3cre"} {
		t.Run(name, func(t *testing.T) {
			r := webhookRequest(body)
			if header != "" {
				r.Header.Set(TokenHeader, header)
			}
			if _, err := a.ParseWebhook(r); !errors.Is(err, ports.ErrInvalidSignature) {
				t.Fatalf("error = %v, want ErrInvalidSignature", err)
			}
		})
	}
	t.Run("auth checked before body", func(t *testing.T) {
		r := webhookRequest(`not json`)
		if _, err := a.ParseWebhook(r); !errors.Is(err, ports.ErrInvalidSignature) {
			t.Fatalf("error = %v, want ErrInvalidSignature", err)
		}
	})
	t.Run("correct", func(t *testing.T) {
		r := webhookRequest(body)
		r.Header.Set(TokenHeader, "s3cret")
		if events, err := a.ParseWebhook(r); err != nil || len(events) != 1 {
			t.Fatalf("got %v, %v", events, err)
		}
	})
}

func TestParseWebhookVoice(t *testing.T) {
	audio := []byte("fake m4a bytes")
	body := `{"event_id":"v1","user_id":"mock-boss","type":"voice","text":"ignored when audio is present","audio_base64":"` +
		base64.StdEncoding.EncodeToString(audio) + `"}`

	t.Run("success", func(t *testing.T) {
		tr := &fakeTranscriber{text: "  幫我約客戶下週開會  "}
		a := newTestAdapter(t, Config{Transcriber: tr})
		ev := parseOne(t, a, body)
		if ev.Kind != domain.EventText || ev.Text != "幫我約客戶下週開會" || !ev.Transcribed || ev.ID != "v1" {
			t.Fatalf("event = %+v", ev)
		}
		if tr.calls != 1 || tr.filename != VoiceFilename || string(tr.audio) != string(audio) {
			t.Fatalf("transcriber got calls=%d filename=%q audio=%q", tr.calls, tr.filename, tr.audio)
		}
	})
	t.Run("failure", func(t *testing.T) {
		a := newTestAdapter(t, Config{Transcriber: &fakeTranscriber{err: errors.New("provider down")}})
		ev := parseOne(t, a, body)
		if ev.Kind != domain.EventUnsupported || ev.Notice != noticeTranscribeFailed || ev.Text != "" || ev.Transcribed {
			t.Fatalf("event = %+v", ev)
		}
	})
	t.Run("no text", func(t *testing.T) {
		a := newTestAdapter(t, Config{Transcriber: &fakeTranscriber{text: "   "}})
		ev := parseOne(t, a, body)
		if ev.Kind != domain.EventUnsupported || ev.Notice != noticeNoSpeech {
			t.Fatalf("event = %+v", ev)
		}
	})
	t.Run("no transcriber", func(t *testing.T) {
		a := newTestAdapter(t, Config{})
		ev := parseOne(t, a, body)
		if ev.Kind != domain.EventUnsupported || ev.Notice != noticeNoTranscriber || ev.ExternalUserID != "mock-boss" {
			t.Fatalf("event = %+v", ev)
		}
	})
	t.Run("text only without transcriber", func(t *testing.T) {
		tr := &fakeTranscriber{text: "unused"}
		a := newTestAdapter(t, Config{Transcriber: tr})
		ev := parseOne(t, a, `{"user_id":"u","type":"voice","text":"我說的話"}`)
		if ev.Kind != domain.EventText || ev.Text != "我說的話" || !ev.Transcribed {
			t.Fatalf("event = %+v", ev)
		}
		if tr.calls != 0 {
			t.Fatalf("transcriber called %d times, want 0", tr.calls)
		}
	})
	t.Run("transcription unavailable", func(t *testing.T) {
		err := fmt.Errorf("llm: %w", ports.ErrTranscriptionUnavailable)
		a := newTestAdapter(t, Config{Transcriber: &fakeTranscriber{err: err}})
		ev := parseOne(t, a, body)
		if ev.Kind != domain.EventUnsupported || ev.Notice != noticeNoTranscriber {
			t.Fatalf("event = %+v, want the voice-not-available notice", ev)
		}
	})
	t.Run("one failed voice does not fail the webhook", func(t *testing.T) {
		a := newTestAdapter(t, Config{Transcriber: &fakeTranscriber{err: errors.New("boom")}})
		events := parse(t, a, `{"events":[`+body+`,{"user_id":"u","text":"後續文字"}]}`)
		if len(events) != 2 || events[0].Kind != domain.EventUnsupported || events[1].Kind != domain.EventText {
			t.Fatalf("events = %+v", events)
		}
	})
}

// cancellingTranscriber cancels the request context and then fails, like a
// provider call aborted because the client went away.
type cancellingTranscriber struct{ cancel context.CancelFunc }

func (c cancellingTranscriber) Transcribe(ctx context.Context, _ ports.TranscribeRequest) (string, error) {
	c.cancel()
	return "", ctx.Err()
}

func TestParseWebhookVoiceContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newTestAdapter(t, Config{Transcriber: cancellingTranscriber{cancel: cancel}})
	r := webhookRequest(`{"user_id":"u","type":"voice","audio_base64":"` + base64.StdEncoding.EncodeToString([]byte("a")) + `"}`).WithContext(ctx)
	_, err := a.ParseWebhook(r)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ports.ErrBadWebhook) {
		t.Fatalf("error = %v, want context.Canceled and not ErrBadWebhook", err)
	}
}

func TestNewDefaults(t *testing.T) {
	a := New(Config{Logger: discardLogger()})
	if a.capacity != DefaultCapacity {
		t.Fatalf("capacity = %d", a.capacity)
	}
	if _, ok := a.clock.(ports.SystemClock); !ok {
		t.Fatalf("clock = %T, want ports.SystemClock", a.clock)
	}
	if New(Config{}).log == nil {
		t.Fatal("nil logger not defaulted")
	}
}

// An explicit text event may be empty: it simulates a message that held
// nothing but a stripped prompt, which the core answers by asking again.
func TestParseWebhookExplicitEmptyText(t *testing.T) {
	a := newTestAdapter(t, Config{})
	for _, body := range []string{`{"user_id":"u","type":"text"}`, `{"user_id":"u","type":"text","text":"  "}`} {
		ev := parseOne(t, a, body)
		if ev.Kind != domain.EventText || ev.Text != "" || ev.ExternalUserID != "u" {
			t.Fatalf("%s: event = %+v", body, ev)
		}
	}
}

// "explicit_feedback" marks text typed through the platform's feedback
// affordance; it defaults to false and applies to text and voice only.
func TestParseWebhookExplicitFeedback(t *testing.T) {
	audio := base64.StdEncoding.EncodeToString([]byte("fake m4a bytes"))
	a := newTestAdapter(t, Config{Transcriber: &fakeTranscriber{text: "改成週四"}})
	cases := []struct {
		name, body string
		want       bool
		text       string
	}{
		{"text", `{"user_id":"u","type":"text","text":"改成週四","explicit_feedback":true}`, true, "改成週四"},
		{"empty explicit text", `{"user_id":"u","type":"text","explicit_feedback":true}`, true, ""},
		{"untyped text", `{"user_id":"u","text":"改成週四","explicit_feedback":true}`, true, "改成週四"},
		{"text without the field", `{"user_id":"u","text":"改成週四"}`, false, "改成週四"},
		{"text with false", `{"user_id":"u","text":"改成週四","explicit_feedback":false}`, false, "改成週四"},
		{"voice as text", `{"user_id":"u","type":"voice","text":"改成週四","explicit_feedback":true}`, true, "改成週四"},
		{"voice with audio", `{"user_id":"u","type":"voice","audio_base64":"` + audio + `","explicit_feedback":true}`, true, "改成週四"},
		{"voice without the field", `{"user_id":"u","type":"voice","audio_base64":"` + audio + `"}`, false, "改成週四"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := parseOne(t, a, tc.body)
			if ev.Kind != domain.EventText || ev.Text != tc.text || ev.ExplicitFeedback != tc.want {
				t.Fatalf("event = %+v, want text %q with ExplicitFeedback %v", ev, tc.text, tc.want)
			}
		})
	}
	for _, body := range []string{
		`{"user_id":"u","type":"follow","explicit_feedback":true}`,
		`{"user_id":"u","action_data":"v=1&a=approve&t=T1&r=1","explicit_feedback":true}`,
	} {
		if _, err := a.ParseWebhook(webhookRequest(body)); !errors.Is(err, ports.ErrBadWebhook) || !strings.Contains(err.Error(), "explicit_feedback") {
			t.Fatalf("%s: err = %v, want a validation error about explicit_feedback", body, err)
		}
	}
}
