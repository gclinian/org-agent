package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// fakeAdapter is a ChannelAdapter whose webhook body is "event-id,event-id"
// or a keyword selecting an error.
type fakeAdapter struct{ kind domain.ChannelType }

func (a fakeAdapter) Type() domain.ChannelType { return a.kind }

func (a fakeAdapter) ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	switch s := string(body); s {
	case "bad-signature":
		return nil, ports.ErrInvalidSignature
	case "bad-payload":
		return nil, fmt.Errorf("%w: not json", ports.ErrBadWebhook)
	case "boom":
		return nil, errors.New("adapter exploded")
	case "panic":
		panic("adapter panicked")
	case "":
		return nil, nil
	default:
		var evs []domain.IncomingEvent
		for _, id := range strings.Split(s, ",") {
			evs = append(evs, domain.IncomingEvent{ID: id, Channel: a.kind, ExternalUserID: "u1", Kind: domain.EventText, Text: "hi"})
		}
		return evs, nil
	}
}

func (a fakeAdapter) SendMessage(context.Context, string, domain.OutboundMessage) error { return nil }

type fakeRegistry map[domain.ChannelType]ports.ChannelAdapter

func (f fakeRegistry) Register(a ports.ChannelAdapter) error { f[a.Type()] = a; return nil }
func (f fakeRegistry) Get(c domain.ChannelType) (ports.ChannelAdapter, bool) {
	a, ok := f[c]
	return a, ok
}
func (f fakeRegistry) Types() []domain.ChannelType {
	out := make([]domain.ChannelType, 0, len(f))
	for c := range f {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

type fakeSink struct {
	mu     sync.Mutex
	events []domain.IncomingEvent
	failOn map[string]error
}

func (s *fakeSink) Accept(ctx context.Context, ev domain.IncomingEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failOn[ev.ID]; err != nil {
		return err
	}
	s.events = append(s.events, ev)
	return nil
}

func (s *fakeSink) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.events))
	for i, e := range s.events {
		out[i] = e.ID
	}
	return out
}

type fakePinger struct{ err error }

func (p fakePinger) Ping(context.Context) error { return p.err }

func newTestHandler(t *testing.T, sink *fakeSink, checks map[string]ports.Pinger) *Handler {
	t.Helper()
	reg := fakeRegistry{}
	_ = reg.Register(fakeAdapter{kind: domain.ChannelLINE})
	_ = reg.Register(fakeAdapter{kind: domain.ChannelMock})
	h, err := NewHandler(Options{
		Channels: reg, Sink: sink, Checks: checks,
		Routes: map[string]http.Handler{"GET /mock/outbox": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "outbox")
		})},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestWebhookDispatchesByChannel(t *testing.T) {
	sink := &fakeSink{}
	h := newTestHandler(t, sink, nil)

	rec := do(h, http.MethodPost, "/webhooks/line", "e1,e2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	var out map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["accepted"] != 2 {
		t.Fatalf("body = %s (%v)", rec.Body, err)
	}
	if rec := do(h, http.MethodPost, "/webhooks/mock", "e3"); rec.Code != http.StatusOK {
		t.Fatalf("mock status = %d", rec.Code)
	}
	if got := strings.Join(sink.ids(), ","); got != "e1,e2,e3" {
		t.Fatalf("accepted = %s", got)
	}
	if sink.events[0].Channel != domain.ChannelLINE || sink.events[2].Channel != domain.ChannelMock {
		t.Fatalf("events routed to the wrong adapter: %+v", sink.events)
	}
	if rec.Header().Get(RequestIDHeader) == "" {
		t.Error("response has no request id")
	}
}

func TestWebhookStatusMapping(t *testing.T) {
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"unknown channel", "/webhooks/slack", "e1", http.StatusNotFound},
		{"invalid signature", "/webhooks/line", "bad-signature", http.StatusUnauthorized},
		{"malformed payload", "/webhooks/line", "bad-payload", http.StatusBadRequest},
		{"adapter failure", "/webhooks/line", "boom", http.StatusInternalServerError},
		{"adapter panic", "/webhooks/line", "panic", http.StatusInternalServerError},
		{"verification ping with no events", "/webhooks/line", "", http.StatusOK},
		{"oversized body", "/webhooks/line", strings.Repeat("x", MaxWebhookBytes+1), http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &fakeSink{}
			rec := do(newTestHandler(t, sink, nil), http.MethodPost, tc.path, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
			}
			if tc.want != http.StatusOK && len(sink.ids()) != 0 {
				t.Fatalf("events accepted despite failure: %v", sink.ids())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("content type = %q", ct)
			}
		})
	}
}

func TestWebhookRejectsOtherMethods(t *testing.T) {
	rec := do(newTestHandler(t, &fakeSink{}, nil), http.MethodGet, "/webhooks/line", "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestWebhookBackpressure(t *testing.T) {
	sink := &fakeSink{failOn: map[string]error{"e2": fmt.Errorf("publish: %w", ports.ErrBusFull)}}
	rec := do(newTestHandler(t, sink, nil), http.MethodPost, "/webhooks/line", "e1,e2,e3")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d, Retry-After = %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if got := strings.Join(sink.ids(), ","); got != "e1" {
		t.Fatalf("accepted = %q, want only e1 (processing stops at the failure)", got)
	}

	sink = &fakeSink{failOn: map[string]error{"e1": errors.New("database down")}}
	if rec := do(newTestHandler(t, sink, nil), http.MethodPost, "/webhooks/line", "e1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestWebhookAcceptsEvenIfClientDisconnects(t *testing.T) {
	sink := &fakeSink{}
	h := newTestHandler(t, sink, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client is already gone
	req := httptest.NewRequest(http.MethodPost, "/webhooks/line", bytes.NewBufferString("e1")).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := sink.ids(); len(got) != 1 {
		t.Fatalf("event must still be accepted, got %v (status %d)", got, rec.Code)
	}
}

func TestProbes(t *testing.T) {
	h := newTestHandler(t, &fakeSink{}, map[string]ports.Pinger{"postgres": fakePinger{}})

	if rec := do(h, http.MethodGet, "/healthz", ""); rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/readyz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz before SetReady = %d", rec.Code)
	}
	h.SetReady(true)
	rec := do(h, http.MethodGet, "/readyz", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"postgres":"ok"`) || !strings.Contains(rec.Body.String(), `"line"`) {
		t.Fatalf("readyz = %d %s", rec.Code, rec.Body)
	}
	h.SetReady(false)
	if rec := do(h, http.MethodGet, "/readyz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz during shutdown = %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/healthz", ""); rec.Code != http.StatusOK {
		t.Fatalf("healthz must stay 200 during shutdown, got %d", rec.Code)
	}

	down := newTestHandler(t, &fakeSink{}, map[string]ports.Pinger{"postgres": fakePinger{err: errors.New("connection refused")}})
	down.SetReady(true)
	rec = do(down, http.MethodGet, "/readyz", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"postgres":"unavailable"`) {
		t.Fatalf("readyz with database down = %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Error("readyz must not leak internal error details")
	}
}

func TestExtraRoutesAndRequestID(t *testing.T) {
	h := newTestHandler(t, &fakeSink{}, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/mock/outbox", nil)
	req.Header.Set(RequestIDHeader, "trace-123")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "outbox" {
		t.Fatalf("extra route = %d %q", rec.Code, rec.Body)
	}
	if got := rec.Header().Get(RequestIDHeader); got != "trace-123" {
		t.Errorf("request id = %q, want the caller's", got)
	}
	if rec := do(h, http.MethodGet, "/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d", rec.Code)
	}
}

func TestNewHandlerValidation(t *testing.T) {
	if _, err := NewHandler(Options{Sink: &fakeSink{}}); err == nil {
		t.Error("missing Channels must be rejected")
	}
	if _, err := NewHandler(Options{Channels: fakeRegistry{}}); err == nil {
		t.Error("missing Sink must be rejected")
	}
}

// slackLikeAdapter performs a Slack-style url_verification handshake: after
// checking its token it answers {"type":"url_verification","challenge":...}
// with the challenge, and turns anything else into one event. A body of
// "plain" returns a reply with the zero status and content type.
type slackLikeAdapter struct{ token string }

func (slackLikeAdapter) Type() domain.ChannelType { return "slack" }

func (a slackLikeAdapter) ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error) {
	if r.Header.Get("X-Test-Token") != a.token {
		return nil, ports.ErrInvalidSignature
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if string(body) == "plain" {
		return nil, fmt.Errorf("handshake: %w", &ports.WebhookReply{Body: []byte("pong")})
	}
	var in struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("%w: %v", ports.ErrBadWebhook, err)
	}
	if in.Type == "url_verification" {
		out, _ := json.Marshal(map[string]string{"challenge": in.Challenge})
		return nil, &ports.WebhookReply{Status: http.StatusOK, ContentType: "application/json", Body: out}
	}
	return []domain.IncomingEvent{{ID: "s1", Channel: "slack", ExternalUserID: "U1", Kind: domain.EventText, Text: "hi"}}, nil
}

func (slackLikeAdapter) SendMessage(context.Context, string, domain.OutboundMessage) error {
	return nil
}

func TestWebhookHandshakeReply(t *testing.T) {
	sink := &fakeSink{}
	reg := fakeRegistry{}
	_ = reg.Register(slackLikeAdapter{token: "secret"})
	h, err := NewHandler(Options{Channels: reg, Sink: sink, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	post := func(body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/slack", strings.NewReader(body))
		req.Header.Set("X-Test-Token", token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := post(`{"token":"x","challenge":"3eZbrw1aBm2rZgRNFdxV2595E9CY3gmdALWMmHkvFXO7tYXAYM8P","type":"url_verification"}`, "secret")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, content type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if got := rec.Body.String(); got != `{"challenge":"3eZbrw1aBm2rZgRNFdxV2595E9CY3gmdALWMmHkvFXO7tYXAYM8P"}` {
		t.Fatalf("body = %s", got)
	}
	if ids := sink.ids(); len(ids) != 0 {
		t.Fatalf("handshake produced events %v", ids)
	}

	// Defaults: status 0 is 200, empty content type is plain text; the
	// reply is found through wrapping.
	rec = post("plain", "secret")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" || rec.Body.String() != "pong" {
		t.Fatalf("status %d, content type %q, body %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}

	// Authentication still comes first, and ordinary events still flow.
	if rec := post(`{"type":"url_verification","challenge":"c"}`, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated handshake: status %d", rec.Code)
	}
	if rec := post(`{"type":"event_callback"}`, "secret"); rec.Code != http.StatusOK {
		t.Fatalf("event: status %d", rec.Code)
	}
	if ids := sink.ids(); len(ids) != 1 || ids[0] != "s1" {
		t.Fatalf("events = %v", ids)
	}
}
