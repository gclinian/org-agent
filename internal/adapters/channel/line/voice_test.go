package line

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const (
	contentPath     = "/v2/bot/message/100001/content"
	transcodingPath = "/v2/bot/message/100001/content/transcoding"
)

var fakeAudio = []byte("\x00\x00\x00\x1cftypM4A fake audio payload")

// preparingBlob simulates LINE's content API for a large voice message:
// content answers 202 (empty body, JSON content type) until the
// transcoding status has been polled readyAfter times, after which it
// reports "succeeded" and content serves the audio. A negative readyAfter
// never becomes ready; finalStatus replaces "succeeded" when set.
type preparingBlob struct {
	readyAfter  int
	finalStatus string

	mu    sync.Mutex
	polls int
}

func (p *preparingBlob) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ready := p.readyAfter >= 0 && p.polls >= p.readyAfter
	switch r.URL.Path {
	case transcodingPath:
		p.polls++
		status := "processing"
		if p.readyAfter >= 0 && p.polls >= p.readyAfter {
			status = "succeeded"
			if p.finalStatus != "" {
				status = p.finalStatus
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":%q}`, status)
	case contentPath:
		if !ready || p.finalStatus != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "audio/x-m4a")
		_, _ = w.Write(fakeAudio)
	default:
		http.NotFound(w, r)
	}
}

func fastPoll(a *Adapter) { a.contentPoll = []time.Duration{time.Millisecond} }

func TestParseWebhookAudioContentBeingPrepared(t *testing.T) {
	t.Run("ready after polling", func(t *testing.T) {
		pb := &preparingBlob{readyAfter: 2}
		blob := newBlobServer(t, pb.ServeHTTP)
		tr := &fakeTranscriber{text: "幫我約大安科技下週開會"}
		a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })
		fastPoll(a)
		ev := parseOne(t, a, audioEvent("01AUDIO202OK", "100001"))
		if ev.Kind != domain.EventText || !ev.Transcribed || ev.Text != tr.text {
			t.Fatalf("got %+v", ev)
		}
		calls := tr.Calls()
		if len(calls) != 1 || string(calls[0].audio) != string(fakeAudio) || calls[0].req.ContentType != "audio/x-m4a" {
			t.Fatalf("calls = %+v", calls)
		}
		var paths []string
		for _, r := range blob.rec.Requests() {
			paths = append(paths, r.Path)
		}
		want := []string{contentPath, transcodingPath, transcodingPath, contentPath}
		if fmt.Sprint(paths) != fmt.Sprint(want) {
			t.Fatalf("blob requests = %v, want %v", paths, want)
		}
	})

	t.Run("never ready within the voice timeout", func(t *testing.T) {
		pb := &preparingBlob{readyAfter: -1}
		blob := newBlobServer(t, pb.ServeHTTP)
		tr := &fakeTranscriber{text: "hallucinated"}
		a := newTestAdapter(t, func(c *Config) {
			c.Transcriber = tr
			c.DataEndpoint = blob.URL
			c.VoiceTimeout = 80 * time.Millisecond
		})
		a.contentPoll = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
		start := time.Now()
		ev := parseOne(t, a, audioEvent("01AUDIO202NEVER", "100001"))
		if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeVoiceDownload {
			t.Fatalf("got %+v, want download notice", ev)
		}
		if n := len(tr.Calls()); n != 0 {
			t.Fatalf("transcriber called %d times with content that was never ready", n)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("polling took %s, not bounded by the voice timeout", d)
		}
	})

	t.Run("preparation failed", func(t *testing.T) {
		pb := &preparingBlob{readyAfter: 1, finalStatus: "failed"}
		blob := newBlobServer(t, pb.ServeHTTP)
		tr := &fakeTranscriber{text: "x"}
		a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })
		fastPoll(a)
		ev := parseOne(t, a, audioEvent("01AUDIO202FAIL", "100001"))
		if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeVoiceDownload || len(tr.Calls()) != 0 {
			t.Fatalf("got %+v (calls %d)", ev, len(tr.Calls()))
		}
	})
}

// Empty audio is never handed to speech-to-text, whatever the status.
func TestParseWebhookAudioEmptyContent(t *testing.T) {
	blob := newBlobServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/x-m4a")
		w.WriteHeader(http.StatusOK)
	})
	tr := &fakeTranscriber{text: "hallucinated"}
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })
	ev := parseOne(t, a, audioEvent("01AUDIOEMPTY", "100001"))
	if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeVoiceDownload {
		t.Fatalf("got %+v", ev)
	}
	if n := len(tr.Calls()); n != 0 {
		t.Fatalf("transcriber called %d times with empty audio", n)
	}
}

func TestParseWebhookAudioTranscriptionUnavailable(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &fakeTranscriber{err: fmt.Errorf("llm: transcribe: %w: provider has no /audio/transcriptions", ports.ErrTranscriptionUnavailable)}
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })
	ev := parseOne(t, a, audioEvent("01AUDIOUNAVAIL", "100001"))
	if ev.Kind != domain.EventUnsupported || ev.Notice != NoticeVoiceDisabled {
		t.Fatalf("got %+v, want notice %q", ev, NoticeVoiceDisabled)
	}
}

func TestParseWebhookAudioKnownSender(t *testing.T) {
	cases := []struct {
		name       string
		known      bool
		err        error
		wantText   bool
		wantBlob   int
		wantNotice string
	}{
		{name: "unknown sender is not transcribed", known: false, wantBlob: 0, wantNotice: NoticeVoiceDisabled},
		{name: "known sender is transcribed", known: true, wantText: true, wantBlob: 1},
		{name: "lookup error fails open", err: errors.New("db down"), wantText: true, wantBlob: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blob := newBlobServer(t, serveFakeAudio)
			tr := &fakeTranscriber{text: "幫我查報價"}
			var asked atomic.Value
			a := newTestAdapter(t, func(c *Config) {
				c.Transcriber = tr
				c.DataEndpoint = blob.URL
				c.KnownSender = func(_ context.Context, id string) (bool, error) {
					asked.Store(id)
					return tc.known, tc.err
				}
			})
			ev := parseOne(t, a, audioEvent("01AUDIOKNOWN", "100001"))
			if got, _ := asked.Load().(string); got != testUserID {
				t.Fatalf("KnownSender asked about %q", got)
			}
			if n := len(blob.rec.Requests()); n != tc.wantBlob {
				t.Fatalf("blob requests = %d, want %d", n, tc.wantBlob)
			}
			if tc.wantText {
				if ev.Kind != domain.EventText || ev.Text != "幫我查報價" || len(tr.Calls()) != 1 {
					t.Fatalf("got %+v", ev)
				}
				return
			}
			if ev.Kind != domain.EventUnsupported || ev.Notice != tc.wantNotice || len(tr.Calls()) != 0 {
				t.Fatalf("got %+v (calls %d)", ev, len(tr.Calls()))
			}
			if ev.ExternalUserID != testUserID || ev.ID != "01AUDIOKNOWN" {
				t.Fatalf("base fields missing: %+v", ev)
			}
		})
	}

	t.Run("text from an unknown sender is untouched", func(t *testing.T) {
		called := false
		a := newTestAdapter(t, func(c *Config) {
			c.KnownSender = func(context.Context, string) (bool, error) { called = true; return false, nil }
		})
		ev := parseOne(t, a, textEvent)
		if ev.Kind != domain.EventText || called {
			t.Fatalf("got %+v, hook called %v", ev, called)
		}
	})
}

func redelivered(ev string) string {
	return strings.Replace(ev, `"isRedelivery": false`, `"isRedelivery": true`, 1)
}

// A redelivered voice webhook reuses this process's transcription instead
// of downloading and transcribing the audio again.
func TestParseWebhookAudioRedeliveryReusesTranscription(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &fakeTranscriber{text: "幫我叫小明查報價"}
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })

	first := parseOne(t, a, audioEvent("01AUDIOREDELIVER", "100001"))
	second := parseOne(t, a, redelivered(audioEvent("01AUDIOREDELIVER", "100001")))
	if first != second || second.Kind != domain.EventText || second.Text != tr.text || !second.Transcribed {
		t.Fatalf("first %+v\nsecond %+v", first, second)
	}
	if n := len(tr.Calls()); n != 1 {
		t.Fatalf("transcriber calls = %d, want 1", n)
	}
	if n := len(blob.rec.Requests()); n != 1 {
		t.Fatalf("blob requests = %d, want 1", n)
	}

	// Another voice message is transcribed normally.
	parseOne(t, a, audioEvent("01AUDIOOTHER", "100001"))
	if n := len(tr.Calls()); n != 2 {
		t.Fatalf("transcriber calls = %d, want 2", n)
	}
}

// gateTranscriber blocks until released and counts its calls.
type gateTranscriber struct {
	release chan struct{}
	entered chan struct{}
	calls   atomic.Int32
}

func (g *gateTranscriber) Transcribe(ctx context.Context, req ports.TranscribeRequest) (string, error) {
	_, _ = io.ReadAll(req.Audio)
	if g.calls.Add(1) == 1 {
		close(g.entered)
	}
	select {
	case <-g.release:
		return "第一次的辨識結果", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// A redelivery that arrives while the first delivery is still being
// transcribed (LINE gave up after 2 seconds) waits for that result.
func TestParseWebhookAudioRedeliveryDuringTranscription(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &gateTranscriber{release: make(chan struct{}), entered: make(chan struct{})}
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })

	results := make(chan domain.IncomingEvent, 2)
	parse := func(body string) {
		events, err := a.ParseWebhook(signedRequest(t, callback(body)))
		if err != nil || len(events) != 1 {
			t.Errorf("events=%+v err=%v", events, err)
			results <- domain.IncomingEvent{}
			return
		}
		results <- events[0]
	}
	go parse(audioEvent("01AUDIOCONC", "100001"))
	<-tr.entered
	go parse(redelivered(audioEvent("01AUDIOCONC", "100001")))
	// Give the redelivery time to reach the wait before releasing the first
	// call. Should it arrive later, it finds the finished entry instead, and
	// the assertions below hold either way.
	time.Sleep(50 * time.Millisecond)
	close(tr.release)
	for range 2 {
		ev := <-results
		if ev.Kind != domain.EventText || ev.Text != "第一次的辨識結果" {
			t.Fatalf("got %+v", ev)
		}
	}
	if n := tr.calls.Load(); n != 1 {
		t.Fatalf("transcriber calls = %d, want 1", n)
	}
}

// mutableClock is a ports.Clock tests can advance.
type mutableClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *mutableClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestVoiceCacheBounds(t *testing.T) {
	clock := &mutableClock{t: testNow}
	c := newVoiceCache(time.Minute, 3, clock)
	for i := range 5 {
		e, owner := c.claim(fmt.Sprintf("ev-%d", i))
		if !owner {
			t.Fatalf("ev-%d: not owner of a new id", i)
		}
		c.finish(e, voiceResult{kind: domain.EventText, text: "x"})
	}
	if n := c.len(); n != 3 {
		t.Fatalf("entries = %d, want the size cap 3", n)
	}
	if _, owner := c.claim("ev-0"); !owner {
		t.Fatal("oldest entry was not evicted")
	}
	if _, owner := c.claim("ev-4"); owner {
		t.Fatal("recent entry was forgotten")
	}
	clock.Advance(2 * time.Minute)
	if _, owner := c.claim("ev-4"); !owner {
		t.Fatal("expired entry was reused")
	}
	if n := c.len(); n != 1 {
		t.Fatalf("entries after expiry = %d, want 1", n)
	}
	// Events without an ID are never remembered.
	if _, owner := c.claim(""); !owner {
		t.Fatal("empty id shared an entry")
	}
	if _, owner := c.claim(""); !owner {
		t.Fatal("empty id shared an entry")
	}
}
