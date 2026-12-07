package mock

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// A long-poll blocked in the outbox answers at once with what it has when
// the adapter shuts down.
func TestShutdownEndsPendingLongPoll(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	send(t, a, "u", domain.TextMessage("old"))

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- getOutbox(t, a.OutboxHandler(), "/outbox?after=1&wait=30", nil) }()
	recv(t, blocked)

	start := time.Now()
	a.Shutdown()
	w := recv(t, done)
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("long-poll returned %s after Shutdown", waited)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body)
	}
	if resp := decodeOutbox(t, w); len(resp.Messages) != 0 || resp.LastSeq != 1 {
		t.Fatalf("resp = %+v", resp)
	}
}

// After Shutdown a long-poll does not wait, but still returns the records
// that are there.
func TestShutdownLaterLongPollsDoNotWait(t *testing.T) {
	a := newTestAdapter(t, Config{})
	a.Shutdown()
	a.Shutdown() // idempotent
	start := time.Now()
	resp := decodeOutbox(t, getOutbox(t, a.OutboxHandler(), "/outbox?wait=30", nil))
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("long-poll after Shutdown waited %s", waited)
	}
	if len(resp.Messages) != 0 || resp.LastSeq != 0 {
		t.Fatalf("resp = %+v", resp)
	}

	// The adapter keeps recording, and the outbox keeps serving.
	send(t, a, "u", domain.TextMessage("still works"))
	resp = decodeOutbox(t, getOutbox(t, a.OutboxHandler(), "/outbox?wait=30", nil))
	if len(resp.Messages) != 1 || resp.Messages[0].Text != "still works" {
		t.Fatalf("resp = %+v", resp)
	}
	// WaitFor, the in-process API, is not affected by Shutdown.
	if _, err := a.WaitFor(context.Background(), "u", 0, nil); err != nil {
		t.Fatalf("WaitFor: %v", err)
	}
}

func TestShutdownConcurrent(t *testing.T) {
	a := newTestAdapter(t, Config{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() { defer wg.Done(); a.Shutdown() }()
		go func() { defer wg.Done(); _ = getOutbox(t, a.OutboxHandler(), "/outbox?wait=30", nil) }()
	}
	wg.Wait()
}

// The point of Shutdown: http.Server.Shutdown waits for active requests, so
// an idle outbox long-poll would otherwise hold it for up to 30 seconds.
func TestShutdownReleasesHTTPServerShutdown(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	srv := httptest.NewServer(a.OutboxHandler())
	t.Cleanup(srv.Close)

	type result struct {
		status int
		resp   OutboxResponse
		err    error
	}
	got := make(chan result, 1)
	go func() {
		res, err := srv.Client().Get(srv.URL + "/outbox?wait=30")
		if err != nil {
			got <- result{err: err}
			return
		}
		defer res.Body.Close()
		var body OutboxResponse
		err = json.NewDecoder(res.Body).Decode(&body)
		got <- result{status: res.StatusCode, resp: body, err: err}
	}()
	recv(t, blocked)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	a.Shutdown()
	if err := srv.Config.Shutdown(ctx); err != nil {
		t.Fatalf("server shutdown: %v", err)
	}
	if waited := time.Since(start); waited > 3*time.Second {
		t.Fatalf("server shutdown took %s", waited)
	}
	r := recv(t, got)
	if r.err != nil || r.status != http.StatusOK || r.resp.Messages == nil {
		t.Fatalf("long-poll result = %+v", r)
	}
}
