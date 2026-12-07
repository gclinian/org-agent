package line

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Webhook fixtures in the shape LINE delivers them (see the Messaging API
// reference and the SDK's own webhook tests).
const (
	fixtureTimestamp = int64(1765159200123) // 2025-12-08T02:00:00.123Z

	textEvent = `{
		"type": "message",
		"message": {"type": "text", "id": "468789577898262530", "quoteToken": "q3Plxr4AgKd", "text": "幫我查大安科技上季的報價"},
		"webhookEventId": "01HJ7Q1V8XEXAMPLETEXT0001",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "user", "userId": "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"},
		"replyToken": "38ef843bde154d9b91c21320ffd17a0f",
		"mode": "active"
	}`

	groupTextEvent = `{
		"type": "message",
		"message": {"type": "text", "id": "468789577898262531", "quoteToken": "q3Plxr4AgKe", "text": "群組裡的指示"},
		"webhookEventId": "01HJ7Q1V8XEXAMPLEGROUP001",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "group", "groupId": "Ca56f94637cc4347f90a25382909b24b9", "userId": "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"},
		"replyToken": "group-reply-token",
		"mode": "active"
	}`

	roomTextEvent = `{
		"type": "message",
		"message": {"type": "text", "id": "468789577898262532", "quoteToken": "q3Plxr4AgKf", "text": "聊天室裡的指示"},
		"webhookEventId": "01HJ7Q1V8XEXAMPLEROOM0001",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "room", "roomId": "Ra8dbf4673c4c812cd491258042226c99", "userId": "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"},
		"replyToken": "room-reply-token",
		"mode": "active"
	}`

	groupNoUserEvent = `{
		"type": "message",
		"message": {"type": "text", "id": "468789577898262533", "quoteToken": "q3", "text": "無使用者 ID"},
		"webhookEventId": "01HJ7Q1V8XEXAMPLENOUSER01",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "group", "groupId": "Ca56f94637cc4347f90a25382909b24b9"},
		"replyToken": "no-user-reply-token",
		"mode": "active"
	}`

	followEvent = `{
		"type": "follow",
		"webhookEventId": "01HJ7Q1V8XEXAMPLEFOLLOW01",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "user", "userId": "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"},
		"replyToken": "follow-reply-token",
		"mode": "active",
		"follow": {"isUnblocked": false}
	}`

	unfollowEvent = `{
		"type": "unfollow",
		"webhookEventId": "01HJ7Q1V8XEXAMPLEUNFOLLOW",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "user", "userId": "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"},
		"mode": "active"
	}`

	joinEvent = `{
		"type": "join",
		"webhookEventId": "01HJ7Q1V8XEXAMPLEJOIN0001",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "group", "groupId": "Ca56f94637cc4347f90a25382909b24b9"},
		"replyToken": "join-reply-token",
		"mode": "active"
	}`

	leaveEvent = `{
		"type": "leave",
		"webhookEventId": "01HJ7Q1V8XEXAMPLELEAVE001",
		"deliveryContext": {"isRedelivery": false},
		"timestamp": 1765159200123,
		"source": {"type": "group", "groupId": "Ca56f94637cc4347f90a25382909b24b9"},
		"mode": "active"
	}`

	unknownEvent = `{"type": "somethingNew", "webhookEventId": "01HJ7Q1V8XEXAMPLEUNKNOWN", "timestamp": 1765159200123}`
)

func messageEvent(id string, message string) string {
	return fmt.Sprintf(`{
		"type": "message",
		"message": %s,
		"webhookEventId": %q,
		"deliveryContext": {"isRedelivery": false},
		"timestamp": %d,
		"source": {"type": "user", "userId": %q},
		"replyToken": "reply-%s",
		"mode": "active"
	}`, message, id, fixtureTimestamp, testUserID, id)
}

func audioEvent(id, messageID string) string {
	return messageEvent(id, fmt.Sprintf(`{"type": "audio", "id": %q, "duration": 4200, "contentProvider": {"type": "line"}}`, messageID))
}

func postbackEvent(id, data string) string {
	return fmt.Sprintf(`{
		"type": "postback",
		"postback": {"data": %q},
		"webhookEventId": %q,
		"deliveryContext": {"isRedelivery": false},
		"timestamp": %d,
		"source": {"type": "user", "userId": %q},
		"replyToken": "reply-%s",
		"mode": "active"
	}`, data, id, fixtureTimestamp, testUserID, id)
}

func callback(events ...string) string {
	return `{"destination": "Uaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "events": [` + strings.Join(events, ",") + `]}`
}

func parseOne(t *testing.T, a *Adapter, event string) domain.IncomingEvent {
	t.Helper()
	events, err := a.ParseWebhook(signedRequest(t, callback(event)))
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1: %+v", len(events), events)
	}
	return events[0]
}

func TestNewValidatesConfig(t *testing.T) {
	cases := map[string]Config{
		"missing secret":  {ChannelAccessToken: testToken},
		"missing token":   {ChannelSecret: testSecret},
		"bad endpoint":    {ChannelSecret: testSecret, ChannelAccessToken: testToken, APIEndpoint: "::not a url"},
		"bad data domain": {ChannelSecret: testSecret, ChannelAccessToken: testToken, DataEndpoint: "relative/path"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New(cfg); err == nil {
				t.Fatal("New succeeded, want error")
			}
		})
	}
	a := newTestAdapter(t, nil)
	if a.Type() != domain.ChannelLINE {
		t.Fatalf("Type() = %q", a.Type())
	}
	if a.maxAudioBytes != DefaultMaxAudioBytes {
		t.Fatalf("default max audio = %d", a.maxAudioBytes)
	}
}

func TestParseWebhookSignature(t *testing.T) {
	a := newTestAdapter(t, nil)
	body := callback(textEvent)

	t.Run("valid", func(t *testing.T) {
		events, err := a.ParseWebhook(signedRequest(t, body))
		if err != nil || len(events) != 1 {
			t.Fatalf("events=%v err=%v", events, err)
		}
	})
	t.Run("tampered body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/line", strings.NewReader(strings.Replace(body, "上季", "本季", 1)))
		req.Header.Set(SignatureHeader, sign(testSecret, []byte(body)))
		if _, err := a.ParseWebhook(req); !errors.Is(err, ports.ErrInvalidSignature) {
			t.Fatalf("err = %v, want ErrInvalidSignature", err)
		}
	})
	t.Run("wrong secret", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/line", strings.NewReader(body))
		req.Header.Set(SignatureHeader, sign("another-secret", []byte(body)))
		if _, err := a.ParseWebhook(req); !errors.Is(err, ports.ErrInvalidSignature) {
			t.Fatalf("err = %v, want ErrInvalidSignature", err)
		}
	})
	t.Run("missing header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/line", strings.NewReader(body))
		if _, err := a.ParseWebhook(req); !errors.Is(err, ports.ErrInvalidSignature) {
			t.Fatalf("err = %v, want ErrInvalidSignature", err)
		}
	})
	t.Run("not base64", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/line", strings.NewReader(body))
		req.Header.Set(SignatureHeader, "%%%not-base64%%%")
		if _, err := a.ParseWebhook(req); !errors.Is(err, ports.ErrInvalidSignature) {
			t.Fatalf("err = %v, want ErrInvalidSignature", err)
		}
	})
}

func TestParseWebhookBadBodies(t *testing.T) {
	a := newTestAdapter(t, nil)
	t.Run("malformed JSON", func(t *testing.T) {
		_, err := a.ParseWebhook(signedRequest(t, `{"events": [`))
		if !errors.Is(err, ports.ErrBadWebhook) {
			t.Fatalf("err = %v, want ErrBadWebhook", err)
		}
	})
	t.Run("event without type", func(t *testing.T) {
		_, err := a.ParseWebhook(signedRequest(t, `{"destination":"U1","events":[{"timestamp":1}]}`))
		if !errors.Is(err, ports.ErrBadWebhook) {
			t.Fatalf("err = %v, want ErrBadWebhook", err)
		}
	})
	t.Run("oversized body", func(t *testing.T) {
		big := `{"destination":"` + strings.Repeat("a", int(MaxWebhookBodyBytes)) + `","events":[]}`
		_, err := a.ParseWebhook(signedRequest(t, big))
		if !errors.Is(err, ports.ErrBadWebhook) {
			t.Fatalf("err = %v, want ErrBadWebhook", err)
		}
	})
}

func TestParseWebhookVerifyPing(t *testing.T) {
	a := newTestAdapter(t, nil)
	events, err := a.ParseWebhook(signedRequest(t, `{"destination":"Uaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","events":[]}`))
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	if events == nil || len(events) != 0 {
		t.Fatalf("events = %#v, want empty non-nil slice", events)
	}
}

func TestParseWebhookText(t *testing.T) {
	a := newTestAdapter(t, nil)
	ev := parseOne(t, a, textEvent)
	want := domain.IncomingEvent{
		ID:             "01HJ7Q1V8XEXAMPLETEXT0001",
		Channel:        domain.ChannelLINE,
		ExternalUserID: testUserID,
		Kind:           domain.EventText,
		Text:           "幫我查大安科技上季的報價",
		ReplyToken:     "38ef843bde154d9b91c21320ffd17a0f",
		OccurredAt:     time.UnixMilli(fixtureTimestamp).UTC(),
	}
	if ev != want {
		t.Fatalf("got  %+v\nwant %+v", ev, want)
	}
	if ev.OccurredAt.UnixMilli() != fixtureTimestamp {
		t.Fatalf("OccurredAt lost milliseconds: %v", ev.OccurredAt)
	}
}

// Only one-to-one chats are handled: group and multi-person chat events
// are dropped without any event (so nothing is answered in the group).
func TestParseWebhookSources(t *testing.T) {
	a := newTestAdapter(t, nil)
	groupPostback := strings.Replace(postbackEvent("01PBGROUP", "v=1&a=approve&t=t1&r=1"),
		`"source": {"type": "user", "userId": "`+testUserID+`"}`,
		`"source": {"type": "group", "groupId": "Ca56f94637cc4347f90a25382909b24b9", "userId": "`+testUserID+`"}`, 1)
	if !strings.Contains(groupPostback, `"group"`) {
		t.Fatal("fixture rewrite failed")
	}
	for name, fixture := range map[string]string{
		"group":                 groupTextEvent,
		"room":                  roomTextEvent,
		"group without user id": groupNoUserEvent,
		"group postback":        groupPostback,
		"unknown source":        strings.Replace(textEvent, `"type": "user"`, `"type": "somethingNew"`, 1),
		"user without user id":  strings.Replace(textEvent, `"userId": "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"`, `"userId": ""`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			events, err := a.ParseWebhook(signedRequest(t, callback(fixture, textEvent)))
			if err != nil {
				t.Fatalf("ParseWebhook: %v", err)
			}
			if len(events) != 1 || events[0].ID != "01HJ7Q1V8XEXAMPLETEXT0001" {
				t.Fatalf("events = %+v, want only the one-to-one text event", events)
			}
		})
	}
}

// LINE: a bot that receives an event in standby mode shouldn't send any
// messages, so such events never reach the core.
func TestParseWebhookSkipsStandbyEvents(t *testing.T) {
	tr := &fakeTranscriber{text: "x"}
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = "http://127.0.0.1:1" })
	standby := func(ev string) string { return strings.Replace(ev, `"mode": "active"`, `"mode": "standby"`, 1) }
	body := callback(
		standby(textEvent),
		standby(followEvent),
		standby(postbackEvent("01PBSTANDBY", "v=1&a=approve&t=t1&r=1")),
		standby(audioEvent("01AUDIOSTANDBY", "100001")),
		postbackEvent("01PBACTIVE", "v=1&a=approve&t=t1&r=1"),
	)
	if !strings.Contains(body, `"mode": "standby"`) {
		t.Fatal("fixture rewrite failed")
	}
	events, err := a.ParseWebhook(signedRequest(t, body))
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	if len(events) != 1 || events[0].ID != "01PBACTIVE" {
		t.Fatalf("events = %+v, want only the active postback", events)
	}
	if n := len(tr.Calls()); n != 0 {
		t.Fatalf("standby voice message transcribed %d times", n)
	}
}

func TestParseWebhookMissingTimestampUsesClock(t *testing.T) {
	a := newTestAdapter(t, nil)
	ev := parseOne(t, a, `{"type":"follow","webhookEventId":"01NOTS","source":{"type":"user","userId":"`+testUserID+`"},"replyToken":"r","mode":"active"}`)
	if !ev.OccurredAt.Equal(testNow) {
		t.Fatalf("OccurredAt = %v, want clock time %v", ev.OccurredAt, testNow)
	}
}

func TestParseWebhookPostback(t *testing.T) {
	a := newTestAdapter(t, nil)
	action := domain.CardAction{Type: domain.ActionReject, TaskID: "7f3a2b00-0000-4000-8000-000000000000", Revision: 2}

	t.Run("valid", func(t *testing.T) {
		ev := parseOne(t, a, postbackEvent("01PB0001", action.Encode()))
		if ev.Kind != domain.EventAction || ev.Action == nil {
			t.Fatalf("got %+v", ev)
		}
		if *ev.Action != action {
			t.Fatalf("action = %+v, want %+v", *ev.Action, action)
		}
		if ev.ReplyToken != "reply-01PB0001" || ev.ID != "01PB0001" {
			t.Fatalf("got %+v", ev)
		}
	})
	t.Run("invalid data", func(t *testing.T) {
		ev := parseOne(t, a, postbackEvent("01PB0002", "action=buy&itemid=111"))
		if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeInvalidAction || ev.Action != nil {
			t.Fatalf("got %+v", ev)
		}
	})
}

func TestParseWebhookFollow(t *testing.T) {
	a := newTestAdapter(t, nil)
	ev := parseOne(t, a, followEvent)
	if ev.Kind != domain.EventFollow || ev.ReplyToken != "follow-reply-token" || ev.ExternalUserID != testUserID {
		t.Fatalf("got %+v", ev)
	}
}

func TestParseWebhookUnsupportedMessages(t *testing.T) {
	a := newTestAdapter(t, nil)
	messages := map[string]string{
		"sticker":  `{"type":"sticker","id":"1501597916","quoteToken":"q","stickerId":"52002738","packageId":"11537","stickerResourceType":"ANIMATION","keywords":["cony"]}`,
		"image":    `{"type":"image","id":"354718705033693859","quoteToken":"q","contentProvider":{"type":"line"},"imageSet":{"id":"E005D41A7288F41B65593ED38FF6E9834B046AB36A37921A56BC236F13A91855","index":1,"total":2}}`,
		"video":    `{"type":"video","id":"325708","quoteToken":"q","duration":60000,"contentProvider":{"type":"line"}}`,
		"file":     `{"type":"file","id":"325708","fileName":"報價單.pdf","fileSize":2138}`,
		"location": `{"type":"location","id":"325708","title":"台北101","address":"台北市信義區信義路五段7號","latitude":25.033964,"longitude":121.564468}`,
	}
	for typ, msg := range messages {
		t.Run(typ, func(t *testing.T) {
			ev := parseOne(t, a, messageEvent("01MSG"+typ, msg))
			if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeUnsupportedMessage {
				t.Fatalf("got %+v", ev)
			}
			if ev.ID != "01MSG"+typ || ev.ReplyToken == "" || ev.ExternalUserID != testUserID {
				t.Fatalf("base fields missing: %+v", ev)
			}
		})
	}
}

func TestParseWebhookSkipsOtherEvents(t *testing.T) {
	a := newTestAdapter(t, nil)
	events, err := a.ParseWebhook(signedRequest(t, callback(unfollowEvent, joinEvent, leaveEvent, unknownEvent, textEvent)))
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	if len(events) != 1 || events[0].Kind != domain.EventText {
		t.Fatalf("events = %+v, want only the text event", events)
	}
}

func TestParseWebhookRedeliveryKeepsID(t *testing.T) {
	a := newTestAdapter(t, nil)
	first := parseOne(t, a, textEvent)
	redelivered := strings.Replace(textEvent, `"isRedelivery": false`, `"isRedelivery": true`, 1)
	second := parseOne(t, a, redelivered)
	if first.ID == "" || first.ID != second.ID {
		t.Fatalf("IDs differ: %q vs %q", first.ID, second.ID)
	}
}

// blobServer stands in for api-data.line.me.
type blobServer struct {
	*httptest.Server
	rec *recorder
}

func newBlobServer(t *testing.T, handler http.HandlerFunc) *blobServer {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.requests = append(rec.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone()})
		rec.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return &blobServer{Server: srv, rec: rec}
}

type ctxKey struct{}

func TestParseWebhookAudio(t *testing.T) {
	audio := []byte("\x00\x00\x00\x1cftypM4A fake audio payload")
	serveAudio := func(contentType string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/bot/message/100001/content" {
				http.NotFound(w, r)
				return
			}
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(audio)))
			_, _ = w.Write(audio)
		}
	}

	t.Run("success", func(t *testing.T) {
		blob := newBlobServer(t, serveAudio("audio/x-m4a"))
		tr := &fakeTranscriber{text: "  幫我約大安科技下週開會  "}
		a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })

		req := signedRequest(t, callback(audioEvent("01AUDIO1", "100001")))
		req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, "request-ctx"))
		events, err := a.ParseWebhook(req)
		if err != nil || len(events) != 1 {
			t.Fatalf("events=%+v err=%v", events, err)
		}
		ev := events[0]
		if ev.Kind != domain.EventText || !ev.Transcribed || ev.Text != "幫我約大安科技下週開會" || ev.Notice != "" {
			t.Fatalf("got %+v", ev)
		}
		calls := tr.Calls()
		if len(calls) != 1 {
			t.Fatalf("transcriber calls = %d", len(calls))
		}
		c := calls[0]
		if string(c.audio) != string(audio) {
			t.Fatalf("audio = %q", c.audio)
		}
		if c.req.Filename != "voice.m4a" || c.req.ContentType != "audio/x-m4a" || c.req.Language != "zh" || c.req.Prompt != "以下是繁體中文的語音訊息。" {
			t.Fatalf("request = %+v", c.req)
		}
		if c.ctx.Value(ctxKey{}) != "request-ctx" {
			t.Fatal("transcriber did not receive the request context")
		}
		reqs := blob.rec.Requests()
		if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer "+testToken {
			t.Fatalf("blob requests = %+v", reqs)
		}
	})

	t.Run("default content type", func(t *testing.T) {
		blob := newBlobServer(t, serveAudio("application/octet-stream"))
		tr := &fakeTranscriber{text: "好"}
		a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })
		parseOne(t, a, audioEvent("01AUDIO2", "100001"))
		if calls := tr.Calls(); len(calls) != 1 || calls[0].req.ContentType != "audio/m4a" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	notices := []struct {
		name    string
		handler http.HandlerFunc
		tr      *fakeTranscriber
		noTr    bool
		max     int64
		notice  string
		calls   int
	}{
		{name: "no transcriber", handler: serveAudio("audio/x-m4a"), noTr: true, notice: NoticeVoiceDisabled},
		{name: "transcriber error", handler: serveAudio("audio/x-m4a"), tr: &fakeTranscriber{err: errors.New("stt backend down")}, notice: NoticeVoiceFailed, calls: 1},
		{name: "empty transcript", handler: serveAudio("audio/x-m4a"), tr: &fakeTranscriber{text: " \n "}, notice: NoticeVoiceEmpty, calls: 1},
		{name: "oversize by content length", handler: serveAudio("audio/x-m4a"), tr: &fakeTranscriber{text: "x"}, max: 8, notice: NoticeVoiceTooLarge},
		{name: "oversize while streaming", handler: func(w http.ResponseWriter, r *http.Request) {
			// No Content-Length: the response is chunked and the limit is
			// only discovered while reading.
			w.Header().Set("Content-Type", "audio/x-m4a")
			for range 4 {
				_, _ = w.Write(audio)
				w.(http.Flusher).Flush()
			}
		}, tr: &fakeTranscriber{text: "x"}, max: int64(len(audio)) + 1, notice: NoticeVoiceTooLarge},
		{name: "download fails", handler: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not found"}`)
		}, tr: &fakeTranscriber{text: "x"}, notice: NoticeVoiceDownload},
	}
	for _, tc := range notices {
		t.Run(tc.name, func(t *testing.T) {
			blob := newBlobServer(t, tc.handler)
			a := newTestAdapter(t, func(c *Config) {
				if !tc.noTr {
					c.Transcriber = tc.tr
				}
				c.DataEndpoint = blob.URL
				c.MaxAudioBytes = tc.max
			})
			ev := parseOne(t, a, audioEvent("01AUDIOX", "100001"))
			if ev.Kind != domain.EventUnsupported || ev.Notice != tc.notice || ev.Text != "" || ev.Transcribed {
				t.Fatalf("got %+v, want notice %q", ev, tc.notice)
			}
			if ev.ID != "01AUDIOX" || ev.ExternalUserID != testUserID || ev.ReplyToken != "reply-01AUDIOX" {
				t.Fatalf("base fields missing: %+v", ev)
			}
			if tc.tr != nil {
				if got := len(tc.tr.Calls()); got != tc.calls {
					t.Fatalf("transcriber calls = %d, want %d", got, tc.calls)
				}
			}
		})
	}

	t.Run("external content provider", func(t *testing.T) {
		tr := &fakeTranscriber{text: "x"}
		a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr })
		ev := parseOne(t, a, messageEvent("01AUDIOE", `{"type":"audio","id":"100002","duration":1000,"contentProvider":{"type":"external","originalContentUrl":"https://example.com/a.m4a"}}`))
		if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeVoiceDownload || len(tr.Calls()) != 0 {
			t.Fatalf("got %+v", ev)
		}
	})
}

func TestParseWebhookBadEventDoesNotFailBatch(t *testing.T) {
	blob := newBlobServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = &fakeTranscriber{text: "x"}; c.DataEndpoint = blob.URL })
	body := callback(audioEvent("01A", "1"), postbackEvent("01B", "garbage"), textEvent, followEvent)
	events, err := a.ParseWebhook(signedRequest(t, body))
	if err != nil {
		t.Fatalf("ParseWebhook: %v", err)
	}
	kinds := make([]domain.EventKind, 0, len(events))
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	want := []domain.EventKind{domain.EventUnsupported, domain.EventUnsupported, domain.EventText, domain.EventFollow}
	if fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
}
