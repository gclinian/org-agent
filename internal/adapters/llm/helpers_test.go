package llm

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitRecorder replaces Client.wait: it records each requested delay and
// returns immediately (unless ctx is already done), keeping tests fast and
// deterministic.
type waitRecorder struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (w *waitRecorder) wait(ctx context.Context, d time.Duration) error {
	w.mu.Lock()
	w.delays = append(w.delays, d)
	w.mu.Unlock()
	return ctx.Err()
}

func (w *waitRecorder) recorded() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Duration(nil), w.delays...)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// newTestClient builds a client against baseURL with fast, recorded backoff.
func newTestClient(t *testing.T, cfg Config) (*Client, *waitRecorder) {
	t.Helper()
	if cfg.Model == "" {
		cfg.Model = "test-model"
	}
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := &waitRecorder{}
	c.baseBackoff = time.Millisecond
	c.maxBackoff = 4 * time.Millisecond
	c.wait = rec.wait
	return c, rec
}

// captured is one request a test server received.
type captured struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// scriptedServer answers the i-th request with handlers[i] (the last handler
// repeats) and records every request.
type scriptedServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []captured
	hits     atomic.Int32
}

func newScriptedServer(t *testing.T, handlers ...http.HandlerFunc) *scriptedServer {
	t.Helper()
	s := &scriptedServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("server: read body: %v", err)
		}
		n := int(s.hits.Add(1)) - 1
		s.mu.Lock()
		s.requests = append(s.requests, captured{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
		s.mu.Unlock()
		h := handlers[min(n, len(handlers)-1)]
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *scriptedServer) request(t *testing.T, i int) captured {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.requests) {
		t.Fatalf("request %d not received (got %d)", i, len(s.requests))
	}
	return s.requests[i]
}

func respondJSON(status int, body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const okChatBody = `{"id":"x","object":"chat.completion","model":"served-model",
 "choices":[{"index":0,"message":{"role":"assistant","content":"好的"},"finish_reason":"stop"}],
 "usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`

// assertJSONEqual compares two JSON documents structurally.
func assertJSONEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("JSON mismatch\n got: %s\nwant: %s", got, want)
	}
}

func ptr[T any](v T) *T { return &v }
