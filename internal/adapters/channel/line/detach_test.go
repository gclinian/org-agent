package line

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ctxTranscriber reports how the context it was called with looked at the
// time of the call, and can block until that context ends.
type ctxTranscriber struct {
	text  string
	block bool

	mu          sync.Mutex
	errAtCall   error
	hasDeadline bool
	called      bool
}

func (c *ctxTranscriber) Transcribe(ctx context.Context, req ports.TranscribeRequest) (string, error) {
	if _, err := io.ReadAll(req.Audio); err != nil {
		return "", err
	}
	_, hasDeadline := ctx.Deadline()
	c.mu.Lock()
	c.called, c.errAtCall, c.hasDeadline = true, ctx.Err(), hasDeadline
	c.mu.Unlock()
	if c.block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return c.text, nil
}

func serveFakeAudio(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "audio/x-m4a")
	_, _ = w.Write([]byte("fake m4a bytes"))
}

// LINE may close the webhook connection before transcription finishes; the
// voice message must still be transcribed.
func TestParseWebhookVoiceSurvivesClientDisconnect(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &ctxTranscriber{text: "幫我叫小明查一下大安科技上季的報價"}
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = tr; c.DataEndpoint = blob.URL })

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the platform already hung up
	req := signedRequest(t, callback(audioEvent("01AUDIODETACH", "100001"))).WithContext(ctx)

	events, err := a.ParseWebhook(req)
	if err != nil || len(events) != 1 {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	if ev := events[0]; ev.Kind != domain.EventText || !ev.Transcribed || ev.Text != tr.text {
		t.Fatalf("voice message was not transcribed after the client disconnected: %+v", ev)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.called || tr.errAtCall != nil {
		t.Fatalf("transcriber called=%v with ctx error %v; want a live context", tr.called, tr.errAtCall)
	}
	if !tr.hasDeadline {
		t.Fatal("detached work must still be bounded by a deadline")
	}
}

// A transcription that never returns is cut off by VoiceTimeout and reported
// to the user, without failing the webhook.
func TestParseWebhookVoiceTimeout(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	tr := &ctxTranscriber{block: true}
	a := newTestAdapter(t, func(c *Config) {
		c.Transcriber = tr
		c.DataEndpoint = blob.URL
		c.VoiceTimeout = 30 * time.Millisecond
	})

	done := make(chan struct{})
	var events []domain.IncomingEvent
	var err error
	go func() {
		defer close(done)
		events, err = a.ParseWebhook(signedRequest(t, callback(audioEvent("01AUDIOSLOW", "100001"))))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ParseWebhook did not return after VoiceTimeout")
	}
	if err != nil || len(events) != 1 {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	if ev := events[0]; ev.Kind != domain.EventUnsupported || ev.Notice == "" || ev.Text != "" {
		t.Fatalf("got %+v, want an unsupported event with a notice", ev)
	}
}

func TestNewDefaultsVoiceTimeout(t *testing.T) {
	if a := newTestAdapter(t, nil); a.voiceTimeout != DefaultVoiceTimeout {
		t.Fatalf("voiceTimeout = %s, want %s", a.voiceTimeout, DefaultVoiceTimeout)
	}
}

// The reject button pre-fills the keyboard with a prompt; the core must see
// only what the reviewer typed after it.
func TestParseWebhookStripsFeedbackFillIn(t *testing.T) {
	cases := []struct {
		name, sent, want string
		explicit         bool
	}{
		{"prompt then feedback", feedbackFillIn + "改成下週四早上", "改成下週四早上", true},
		{"with surrounding space", "  " + feedbackFillIn + "  改成下週四早上  ", "改成下週四早上", true},
		// The bare prompt is not feedback: the core receives an empty text
		// event, still marked as explicit feedback, and asks again.
		{"prompt only becomes empty", feedbackFillIn, "", true},
		{"prompt and spaces only becomes empty", " " + feedbackFillIn + " \n ", "", true},
		{"ordinary text is untouched", "幫我叫小明查報價", "幫我叫小明查報價", false},
		{"prompt in the middle is untouched", "我的" + feedbackFillIn + "沒有", "我的" + feedbackFillIn + "沒有", false},
	}
	a := newTestAdapter(t, nil)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, err := json.Marshal(tc.sent)
			if err != nil {
				t.Fatal(err)
			}
			message := fmt.Sprintf(`{"type": "text", "id": "50000%d", "text": %s}`, i, text)
			ev := parseOne(t, a, messageEvent(fmt.Sprintf("01FILLIN%d", i), message))
			if ev.Kind != domain.EventText || ev.Text != tc.want {
				t.Fatalf("text = %q (kind %s), want %q", ev.Text, ev.Kind, tc.want)
			}
			if ev.ExplicitFeedback != tc.explicit {
				t.Fatalf("ExplicitFeedback = %v, want %v", ev.ExplicitFeedback, tc.explicit)
			}
		})
	}
}
