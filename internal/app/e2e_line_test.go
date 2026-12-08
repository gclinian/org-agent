package app_test

// A voice message followed by a text message through the real LINE adapter
// and HTTP handler, with a fake Messaging API and a slow speech-to-text: the
// core must receive the boss's messages in the order they were sent.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/line"
	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/ports"
)

// slowTranscriber answers every transcription with text after delay.
type slowTranscriber struct {
	ports.LLMProvider
	delay time.Duration
	text  string
}

func (s slowTranscriber) Transcribe(ctx context.Context, _ ports.TranscribeRequest) (string, error) {
	select {
	case <-time.After(s.delay):
		return s.text, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// fakeMessagingAPI serves voice content for any message and accepts every
// other call; contentAsked counts content downloads.
func fakeMessagingAPI(t *testing.T, contentAsked *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/content") {
			contentAsked.Add(1)
			w.Header().Set("Content-Type", "audio/m4a")
			_, _ = w.Write(bytes.Repeat([]byte{0x42}, 256))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// lineWebhook posts one signed LINE webhook carrying event.
func (h *harness) lineWebhook(secret string, event map[string]any) {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"destination": "Ubot", "events": []any{event}})
	if err != nil {
		h.t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req, err := http.NewRequest(http.MethodPost, h.url+"/webhooks/line", bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Line-Signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Errorf("LINE webhook: %v", err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Errorf("LINE webhook = %d", resp.StatusCode)
	}
}

// TestLINEVoiceThenTextKeepsTheirOrder: the boss records a voice message
// and types a follow-up a moment later. Transcription takes longer than the
// text needs, yet the core records the voice message first.
func TestLINEVoiceThenTextKeepsTheirOrder(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		const (
			secret   = "line-channel-secret-for-tests"
			bossLINE = "U0123456789abcdef0123456789abcdef"
			followUp = "順便約下週三下午跟他們開檢討會"
		)
		var contentAsked atomic.Int32
		api := fakeMessagingAPI(t, &contentAsked)
		inbox := newInboxLog()
		h := newHarness(t, backend,
			withLLM(slowTranscriber{LLMProvider: mockllm.NewBrain(), delay: 1500 * time.Millisecond, text: "幫我叫小明查一下大安科技上季的報價"}),
			withEnv(map[string]string{
				"LINE_CHANNEL_SECRET": secret, "LINE_CHANNEL_ACCESS_TOKEN": "line-access-token-for-tests",
				"SEED_BOSS_LINE_ID": bossLINE, "MOCK_CHANNEL_TOKEN": "mock-token-for-the-line-test",
			}),
			withLINE(func(c *line.Config) { c.APIEndpoint, c.DataEndpoint = api.URL, api.URL }),
			inbox.wrap("A"))

		event := func(id string, message map[string]any) map[string]any {
			return map[string]any{
				"type": "message", "mode": "active", "timestamp": h.clock.Now().UnixMilli(),
				"source": map[string]any{"type": "user", "userId": bossLINE}, "replyToken": "rt-" + id,
				"webhookEventId": id, "deliveryContext": map[string]any{"isRedelivery": false}, "message": message,
			}
		}
		voiceDone := make(chan struct{})
		go func() {
			defer close(voiceDone)
			h.lineWebhook(secret, event("01VOICE", map[string]any{
				"type": "audio", "id": "m-voice-1", "duration": 3000, "contentProvider": map[string]any{"type": "line"},
			}))
		}()
		// The voice request is downloading its audio, so it has entered the
		// adapter; the text is sent now.
		deadline := time.Now().Add(stepTimeout)
		for contentAsked.Load() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the voice content was never downloaded")
			}
			time.Sleep(5 * time.Millisecond)
		}
		h.lineWebhook(secret, event("01TEXT", map[string]any{"type": "text", "id": "m-text-1", "text": followUp, "quoteToken": "q"}))
		<-voiceDone

		inbox.mu.Lock()
		recorded := append([]string(nil), inbox.recorded...)
		inbox.mu.Unlock()
		if len(recorded) != 2 || !strings.Contains(recorded[0], "大安科技") || recorded[1] != followUp {
			t.Fatalf("the core recorded %q, want the voice transcript first, then %q", recorded, followUp)
		}
	})
}

// TestLINEVoiceThenTwoTextsKeepTheirOrder: the boss records a voice message
// and types two follow-ups while it is still being transcribed. The core
// records the voice message first and then the texts in the order they were
// typed, although both texts wait for the same transcription.
func TestLINEVoiceThenTwoTextsKeepTheirOrder(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		const (
			secret     = "line-channel-secret-for-tests"
			bossLINE   = "U0123456789abcdef0123456789abcdef"
			firstText  = "順便約下週三下午跟他們開檢討會"
			secondText = "改成下週四早上"
		)
		var contentAsked atomic.Int32
		api := fakeMessagingAPI(t, &contentAsked)
		inbox := newInboxLog()
		h := newHarness(t, backend,
			withLLM(slowTranscriber{LLMProvider: mockllm.NewBrain(), delay: 1500 * time.Millisecond, text: "幫我叫小明查一下大安科技上季的報價"}),
			withEnv(map[string]string{
				"LINE_CHANNEL_SECRET": secret, "LINE_CHANNEL_ACCESS_TOKEN": "line-access-token-for-tests",
				"SEED_BOSS_LINE_ID": bossLINE, "MOCK_CHANNEL_TOKEN": "mock-token-for-the-line-test",
			}),
			withLINE(func(c *line.Config) { c.APIEndpoint, c.DataEndpoint = api.URL, api.URL }),
			inbox.wrap("A"))

		event := func(id string, message map[string]any) map[string]any {
			return map[string]any{
				"type": "message", "mode": "active", "timestamp": h.clock.Now().UnixMilli(),
				"source": map[string]any{"type": "user", "userId": bossLINE}, "replyToken": "rt-" + id,
				"webhookEventId": id, "deliveryContext": map[string]any{"isRedelivery": false}, "message": message,
			}
		}
		var wg sync.WaitGroup
		send := func(ev map[string]any) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h.lineWebhook(secret, ev)
			}()
		}
		send(event("01VOICE", map[string]any{
			"type": "audio", "id": "m-voice-1", "duration": 3000, "contentProvider": map[string]any{"type": "line"},
		}))
		// The voice request is downloading its audio, so it has entered the
		// adapter; the two texts follow it, 300 ms apart.
		deadline := time.Now().Add(stepTimeout)
		for contentAsked.Load() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the voice content was never downloaded")
			}
			time.Sleep(5 * time.Millisecond)
		}
		send(event("02TEXT", map[string]any{"type": "text", "id": "m-text-1", "text": firstText, "quoteToken": "q1"}))
		time.Sleep(300 * time.Millisecond)
		send(event("03TEXT", map[string]any{"type": "text", "id": "m-text-2", "text": secondText, "quoteToken": "q2"}))
		wg.Wait()

		inbox.mu.Lock()
		recorded := append([]string(nil), inbox.recorded...)
		inbox.mu.Unlock()
		if len(recorded) != 3 || !strings.Contains(recorded[0], "大安科技") || recorded[1] != firstText || recorded[2] != secondText {
			t.Fatalf("the core recorded %q, want the voice transcript, then %q, then %q", recorded, firstText, secondText)
		}
	})
}
