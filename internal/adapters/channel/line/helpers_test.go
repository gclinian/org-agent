package line

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

const (
	testSecret = "test-channel-secret"
	testToken  = "test-access-token"
	testUserID = "U4af4980629f0c3f5a0e0e2d6c6e0b6d1"
)

// fixedClock is a deterministic ports.Clock.
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

var testNow = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// sign returns the X-Line-Signature for body under secret.
func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// signedRequest builds a webhook request whose signature matches body.
func signedRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/line", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, sign(testSecret, []byte(body)))
	return req
}

// newTestAdapter builds an adapter with test defaults; mutate adjusts cfg.
func newTestAdapter(t *testing.T, mutate func(*Config)) *Adapter {
	t.Helper()
	cfg := Config{
		ChannelSecret:      testSecret,
		ChannelAccessToken: testToken,
		STTLanguage:        "zh",
		STTPrompt:          "以下是繁體中文的語音訊息。",
		Clock:              fixedClock{testNow},
		Logger:             discardLogger(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// fakeTranscriber records Transcribe calls and returns a canned answer.
type fakeTranscriber struct {
	text string
	err  error

	mu    sync.Mutex
	calls []transcribeCall
}

type transcribeCall struct {
	req   ports.TranscribeRequest
	audio []byte
	ctx   context.Context
}

func (f *fakeTranscriber) Transcribe(ctx context.Context, req ports.TranscribeRequest) (string, error) {
	audio, err := io.ReadAll(req.Audio)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	f.calls = append(f.calls, transcribeCall{req: req, audio: audio, ctx: ctx})
	f.mu.Unlock()
	return f.text, f.err
}

func (f *fakeTranscriber) Calls() []transcribeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]transcribeCall(nil), f.calls...)
}

// recordedRequest is one request an httptest server received.
type recordedRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// recorder is an http.Handler that records requests and answers with a
// status chosen per path.
type recorder struct {
	mu       sync.Mutex
	requests []recordedRequest
	// respond picks the status and body for a request path.
	respond func(path string) (int, string)
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec.mu.Lock()
	rec.requests = append(rec.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
	rec.mu.Unlock()
	status, resp := http.StatusOK, `{}`
	if rec.respond != nil {
		status, resp = rec.respond(r.URL.Path)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, resp)
}

func (rec *recorder) Requests() []recordedRequest {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]recordedRequest(nil), rec.requests...)
}

// decodeJSON unmarshals b into a generic map, failing the test on error.
func decodeJSON(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return m
}
