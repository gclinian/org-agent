package line

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// panicOnceTranscriber panics on its first call, after signalling entered
// and waiting for release (when set), and succeeds afterwards.
type panicOnceTranscriber struct {
	n       atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (p *panicOnceTranscriber) Transcribe(_ context.Context, req ports.TranscribeRequest) (string, error) {
	_, _ = io.ReadAll(req.Audio)
	if p.n.Add(1) == 1 {
		if p.entered != nil {
			close(p.entered)
		}
		if p.release != nil {
			<-p.release
		}
		panic("transcriber exploded")
	}
	return "第二次", nil
}

// parseRecovering runs ParseWebhook and reports whether it panicked.
func parseRecovering(t *testing.T, a *Adapter, body string) (panicked bool) {
	t.Helper()
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	_, _ = a.ParseWebhook(signedRequest(t, callback(body)))
	return false
}

// A panic while the owner transcribes must not leave the cache entry
// unfinished: a redelivery of the same event is transcribed again at once
// instead of waiting out the voice timeout and reporting a failure.
func TestParseWebhookAudioRedeliveryAfterOwnerPanic(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &panicOnceTranscriber{}
	a := newTestAdapter(t, func(c *Config) {
		c.Transcriber = tr
		c.DataEndpoint = blob.URL
		c.VoiceTimeout = 2 * time.Second
	})
	if !parseRecovering(t, a, audioEvent("01PANIC", "100001")) {
		t.Fatal("first delivery did not panic")
	}
	start := time.Now()
	ev := parseOne(t, a, redelivered(audioEvent("01PANIC", "100001")))
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("redelivery took %s, want it not to wait for the abandoned entry", waited)
	}
	if ev.Kind != domain.EventText || ev.Text != "第二次" || !ev.Transcribed {
		t.Fatalf("redelivery = %+v, want it transcribed afresh", ev)
	}
	if n := tr.n.Load(); n != 2 {
		t.Fatalf("transcriber calls = %d, want 2", n)
	}
	if n := a.voices.len(); n != 1 {
		t.Fatalf("cache entries = %d, want only the redelivery's result", n)
	}
}

// A redelivery already waiting on the owner's entry when the owner panics
// is woken and transcribes for itself.
func TestParseWebhookAudioWaiterWokenByOwnerPanic(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &panicOnceTranscriber{entered: make(chan struct{}), release: make(chan struct{})}
	a := newTestAdapter(t, func(c *Config) {
		c.Transcriber = tr
		c.DataEndpoint = blob.URL
		c.VoiceTimeout = 5 * time.Second
	})

	panicked := make(chan bool, 1)
	go func() { panicked <- parseRecovering(t, a, audioEvent("01PANICW", "100001")) }()
	<-tr.entered

	type result struct {
		ev     domain.IncomingEvent
		waited time.Duration
	}
	results := make(chan result, 1)
	go func() {
		start := time.Now()
		events, err := a.ParseWebhook(signedRequest(t, callback(redelivered(audioEvent("01PANICW", "100001")))))
		if err != nil || len(events) != 1 {
			t.Errorf("events=%+v err=%v", events, err)
			results <- result{}
			return
		}
		results <- result{events[0], time.Since(start)}
	}()
	// Let the redelivery reach the wait; should it arrive after the panic
	// it finds no entry and transcribes directly, which passes too.
	time.Sleep(50 * time.Millisecond)
	close(tr.release)
	if !<-panicked {
		t.Fatal("first delivery did not panic")
	}
	select {
	case r := <-results:
		if r.ev.Kind != domain.EventText || r.ev.Text != "第二次" {
			t.Fatalf("waiter = %+v, want it transcribed afresh", r.ev)
		}
		if r.waited > 3*time.Second {
			t.Fatalf("waiter took %s", r.waited)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiter still blocked after the owner panicked")
	}
}

func TestVoiceCacheReleaseWakesWaiters(t *testing.T) {
	c := newVoiceCache(time.Minute, 8, fixedClock{testNow})
	e, owner := c.claim("ev")
	if !owner {
		t.Fatal("not owner of a new id")
	}
	w, owner := c.claim("ev")
	if owner || w != e {
		t.Fatal("second claim did not share the entry")
	}
	c.release(e)
	c.release(e) // idempotent
	if _, outcome := c.wait(context.Background(), w); outcome != waitReleased {
		t.Fatalf("outcome = %v, want waitReleased", outcome)
	}
	if n := c.len(); n != 0 {
		t.Fatalf("entries = %d after release, want 0", n)
	}
	if _, owner := c.claim("ev"); !owner {
		t.Fatal("released id was not claimable afresh")
	}
	// Releasing a finished entry changes nothing.
	f, _ := c.claim("done")
	c.finish(f, voiceResult{kind: domain.EventText, text: "x"})
	c.release(f)
	if r, outcome := c.wait(context.Background(), f); outcome != waitDone || r.text != "x" {
		t.Fatalf("finished entry after release = %+v, %v", r, outcome)
	}
	if _, owner := c.claim("done"); owner {
		t.Fatal("release forgot a finished entry")
	}
}
