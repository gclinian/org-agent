package line

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/webhook"

	"github.com/gclinian/org-agent/internal/adapters/channel"
	"github.com/gclinian/org-agent/internal/adapters/httpapi"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const otherUserID = "U0000000000000000000000000000beef"

// delayTranscriber takes as long as delays says for the message whose
// content it is given (the fake blob server serves the message ID as the
// audio bytes) and answers "voice:<message ID>".
type delayTranscriber struct{ delays map[string]time.Duration }

func (d delayTranscriber) Transcribe(ctx context.Context, req ports.TranscribeRequest) (string, error) {
	b, err := io.ReadAll(req.Audio)
	if err != nil {
		return "", err
	}
	id := string(b)
	select {
	case <-time.After(d.delays[id]):
		return "voice:" + id, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// serveMessageID serves a message's ID as its audio content.
func serveMessageID(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(r.URL.Path, "/") // /v2/bot/message/{id}/content
	if len(parts) < 5 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/m4a")
	_, _ = io.WriteString(w, parts[4])
}

// acceptance is one event the core received, and when.
type acceptance struct {
	id string
	at time.Time
}

// orderSink records the order of Accept calls. hold, when set, is called
// inside Accept and may block it.
type orderSink struct {
	hold func(ev domain.IncomingEvent)

	mu   sync.Mutex
	evs  []acceptance
	seen chan string
}

func newOrderSink() *orderSink { return &orderSink{seen: make(chan string, 16)} }

func (s *orderSink) Accept(_ context.Context, ev domain.IncomingEvent) error {
	if s.hold != nil {
		s.hold(ev)
	}
	s.mu.Lock()
	s.evs = append(s.evs, acceptance{id: ev.ID, at: time.Now()})
	s.mu.Unlock()
	s.seen <- ev.ID
	return nil
}

func (s *orderSink) accepted() []acceptance {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]acceptance(nil), s.evs...)
}

func (s *orderSink) ids() []string {
	var ids []string
	for _, a := range s.accepted() {
		ids = append(ids, a.id)
	}
	return ids
}

// orderRig is the real HTTP handler in front of a real LINE adapter.
type orderRig struct {
	a    *Adapter
	sink *orderSink
	srv  *httptest.Server
}

func newOrderRig(t *testing.T, delays map[string]time.Duration, mutate func(*Config)) *orderRig {
	t.Helper()
	blob := newBlobServer(t, serveMessageID)
	a := newTestAdapter(t, func(c *Config) {
		c.Transcriber = delayTranscriber{delays: delays}
		c.DataEndpoint = blob.URL
		if mutate != nil {
			mutate(c)
		}
	})
	reg, err := channel.NewRegistry(a)
	if err != nil {
		t.Fatal(err)
	}
	sink := newOrderSink()
	h, err := httpapi.NewHandler(httpapi.Options{Channels: reg, Sink: sink, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &orderRig{a: a, sink: sink, srv: srv}
}

// post sends one signed webhook; client may be nil.
func (r *orderRig) post(client *http.Client, body string) {
	if client == nil {
		client = http.DefaultClient
	}
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/webhooks/line", strings.NewReader(body))
	req.Header.Set(SignatureHeader, sign(testSecret, []byte(body)))
	res, err := client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
}

// postAfter sends body in the background after delay.
func (r *orderRig) postAfter(wg *sync.WaitGroup, delay time.Duration, client *http.Client, body string) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(delay)
		r.post(client, body)
	}()
}

func userMessage(id, user, message string) string {
	return fmt.Sprintf(`{"type":"message","message":%s,"webhookEventId":%q,"deliveryContext":{"isRedelivery":false},
		"timestamp":%d,"source":{"type":"user","userId":%q},"replyToken":"reply-%s","mode":"active"}`,
		message, id, fixtureTimestamp, user, id)
}

func userAudio(id, user, messageID string) string {
	return userMessage(id, user, fmt.Sprintf(`{"type":"audio","id":%q,"duration":3000,"contentProvider":{"type":"line"}}`, messageID))
}

func userText(id, user, text string) string {
	return userMessage(id, user, fmt.Sprintf(`{"type":"text","id":"t-%s","text":%q}`, id, text))
}

// waitGateDrained fails unless the gate's queues drain within a few seconds.
func waitGateDrained(t *testing.T, a *Adapter) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for a.order.queuedUsers() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("order gate still holds %d user queues", a.order.queuedUsers())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func equalIDs(got []string, want ...string) bool {
	return strings.Join(got, ",") == strings.Join(want, ",")
}

// A text typed right after a voice message must reach the core after it,
// although the voice webhook takes longer to parse.
func TestOrderVoiceThenTextReachesCoreInOrder(t *testing.T) {
	rig := newOrderRig(t, map[string]time.Duration{"m-voice": 600 * time.Millisecond}, nil)
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, nil, callback(userAudio("01VOICE", testUserID, "m-voice")))
	rig.postAfter(&wg, 150*time.Millisecond, nil, callback(userText("01TEXT", testUserID, "順便約下週三下午跟他們開檢討會")))
	wg.Wait()
	if got := rig.sink.ids(); !equalIDs(got, "01VOICE", "01TEXT") {
		t.Fatalf("core received %v, want the voice message first", got)
	}
	waitGateDrained(t, rig.a)
}

// Texts typed while a voice message is being transcribed reach the core
// after it and in the order they were sent, not all at once when the voice
// message is handed over.
func TestOrderVoiceThenTextsKeepTheirOrder(t *testing.T) {
	rig := newOrderRig(t, map[string]time.Duration{"m-voice": 1200 * time.Millisecond}, nil)
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, nil, callback(userAudio("01VOICE", testUserID, "m-voice")))
	rig.postAfter(&wg, 300*time.Millisecond, nil, callback(userText("02FIRST", testUserID, "順便約下週三下午")))
	rig.postAfter(&wg, 600*time.Millisecond, nil, callback(userText("03SECOND", testUserID, "改成下週四早上")))
	rig.postAfter(&wg, 900*time.Millisecond, nil, callback(userText("04THIRD", testUserID, "謝謝")))
	wg.Wait()
	if got := rig.sink.ids(); !equalIDs(got, "01VOICE", "02FIRST", "03SECOND", "04THIRD") {
		t.Fatalf("core received %v, want the voice message, then the texts in the order sent", got)
	}
	waitGateDrained(t, rig.a)
}

// A text-only request queued behind a voice ticket takes a ticket of its
// own, so the next text waits for it; once every ticket is released the
// gate is empty again.
func TestOrderJoinQueuesTextsBehindVoice(t *testing.T) {
	g := newOrderGate(discardLogger())
	earlier, voice := g.join([]string{testUserID}, []string{testUserID})
	if len(earlier) != 0 || voice == nil {
		t.Fatalf("voice join: earlier=%v mine=%v, want no earlier ticket and a ticket", earlier, voice)
	}
	earlier, first := g.join([]string{testUserID}, nil)
	if first == nil {
		t.Fatal("a text queued behind a voice ticket got no ticket of its own")
	}
	if len(earlier) != 1 || earlier[0] != voice {
		t.Fatalf("first text waits for %v, want only the voice ticket", earlier)
	}
	earlier, second := g.join([]string{testUserID}, nil)
	if second == nil {
		t.Fatal("the second queued text got no ticket of its own")
	}
	if len(earlier) != 2 || earlier[0] != voice || earlier[1] != first {
		t.Fatalf("second text waits for %v, want the voice ticket and the first text's ticket", earlier)
	}
	// Another user with nothing in flight is not affected.
	if earlier, mine := g.join([]string{otherUserID}, nil); len(earlier) != 0 || mine != nil {
		t.Fatalf("other user's text: earlier=%v mine=%v, want neither", earlier, mine)
	}
	for _, tk := range []*orderTicket{voice, first, second} {
		g.release(tk)
	}
	if n := g.queuedUsers(); n != 0 {
		t.Fatalf("gate still holds %d user queues after every ticket was released", n)
	}
	if earlier, mine := g.join([]string{testUserID}, nil); len(earlier) != 0 || mine != nil {
		t.Fatalf("text after the gate drained: earlier=%v mine=%v, want neither", earlier, mine)
	}
}

// One webhook carries texts of two users while a voice message of the first
// is transcribed. The second user's own later text must not overtake their
// text held in that batch.
func TestOrderBatchKeepsTheOtherUsersOrder(t *testing.T) {
	rig := newOrderRig(t, map[string]time.Duration{"m-voice": 800 * time.Millisecond}, nil)
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, nil, callback(userAudio("01AVOICE", testUserID, "m-voice")))
	rig.postAfter(&wg, 100*time.Millisecond, nil,
		callback(userText("02ATEXT", testUserID, "順便約下週三下午"), userText("03BFIRST", otherUserID, "改成週三")))
	rig.postAfter(&wg, 300*time.Millisecond, nil, callback(userText("04BSECOND", otherUserID, "改成週四")))
	wg.Wait()
	if got := rig.sink.ids(); !equalIDs(got, "01AVOICE", "02ATEXT", "03BFIRST", "04BSECOND") {
		t.Fatalf("core received %v, want every user's messages in the order sent", got)
	}
	waitGateDrained(t, rig.a)
}

// A held request takes its ticket in the queue of every one of its users,
// also of a user who had nothing in flight; so does a request that carries
// the voice of one user and a text of another.
func TestOrderJoinHoldsEveryUserOfAHeldRequest(t *testing.T) {
	g := newOrderGate(discardLogger())
	_, voice := g.join([]string{testUserID}, []string{testUserID})
	earlier, batch := g.join([]string{testUserID, otherUserID}, nil)
	if batch == nil || len(earlier) != 1 || earlier[0] != voice {
		t.Fatalf("batch join: earlier=%v mine=%v, want the voice ticket and a ticket", earlier, batch)
	}
	earlier, later := g.join([]string{otherUserID}, nil)
	if later == nil || len(earlier) != 1 || earlier[0] != batch {
		t.Fatalf("the other user's later text: earlier=%v mine=%v, want it behind the batch", earlier, later)
	}
	for _, tk := range []*orderTicket{voice, batch, later} {
		g.release(tk)
	}
	if n := g.queuedUsers(); n != 0 {
		t.Fatalf("gate still holds %d user queues after every ticket was released", n)
	}

	_, mixed := g.join([]string{testUserID, otherUserID}, []string{testUserID})
	earlier, text := g.join([]string{otherUserID}, nil)
	if text == nil || len(earlier) != 1 || earlier[0] != mixed {
		t.Fatalf("text of the user batched with a voice message: earlier=%v mine=%v, want it behind that request", earlier, text)
	}
	g.release(mixed)
	g.release(text)
	if n := g.queuedUsers(); n != 0 {
		t.Fatalf("gate still holds %d user queues after every ticket was released", n)
	}
}

// A later voice message is transcribed at once (not serialised) but is
// handed over only after the earlier, slower one.
func TestOrderVoiceThenVoiceKeepsOrder(t *testing.T) {
	rig := newOrderRig(t, map[string]time.Duration{"m-slow": 800 * time.Millisecond, "m-fast": 400 * time.Millisecond}, nil)
	start := time.Now()
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, nil, callback(userAudio("01SLOW", testUserID, "m-slow")))
	rig.postAfter(&wg, 100*time.Millisecond, nil, callback(userAudio("01FAST", testUserID, "m-fast")))
	wg.Wait()
	if got := rig.sink.ids(); !equalIDs(got, "01SLOW", "01FAST") {
		t.Fatalf("core received %v, want the first voice message first", got)
	}
	// Serialised transcription would take 800+400ms before the second
	// hand-off; in parallel both are done shortly after 800ms.
	if last := rig.sink.accepted()[1].at.Sub(start); last > 1100*time.Millisecond {
		t.Fatalf("second voice message accepted after %s; transcriptions seem serialised", last)
	}
	waitGateDrained(t, rig.a)
}

// One user's slow voice message does not hold another user's text.
func TestOrderDifferentUsersDoNotBlockEachOther(t *testing.T) {
	rig := newOrderRig(t, map[string]time.Duration{"m-voice": 800 * time.Millisecond}, nil)
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, nil, callback(userAudio("01AVOICE", testUserID, "m-voice")))
	rig.postAfter(&wg, 100*time.Millisecond, nil, callback(userText("01BTEXT", otherUserID, "另一位使用者")))
	select {
	case id := <-rig.sink.seen:
		if id != "01BTEXT" {
			t.Fatalf("first accepted %s, want the other user's text", id)
		}
	case <-time.After(600 * time.Millisecond):
		t.Fatal("the other user's text waited for the voice message")
	}
	wg.Wait()
	waitGateDrained(t, rig.a)
}

// When the earlier request never finishes its hand-off, the later one is
// not held forever: it proceeds once the bound has passed.
func TestOrderBoundReleasesStuckGate(t *testing.T) {
	unblock := make(chan struct{})
	var unblockOnce sync.Once
	t.Cleanup(func() { unblockOnce.Do(func() { close(unblock) }) })
	rig := newOrderRig(t, map[string]time.Duration{"m-voice": 10 * time.Millisecond}, func(c *Config) {
		c.VoiceTimeout = 200 * time.Millisecond
	})
	rig.a.order.margin = 300 * time.Millisecond
	rig.sink.hold = func(ev domain.IncomingEvent) {
		if ev.ID == "01STUCK" {
			<-unblock
		}
	}
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, nil, callback(userAudio("01STUCK", testUserID, "m-voice")))
	start := time.Now()
	rig.postAfter(&wg, 50*time.Millisecond, nil, callback(userText("01LATER", testUserID, "後來的文字")))
	select {
	case id := <-rig.sink.seen:
		if id != "01LATER" {
			t.Fatalf("first accepted %s, want 01LATER", id)
		}
		if waited := time.Since(start); waited < 250*time.Millisecond {
			t.Fatalf("later request released after %s, before the bound", waited)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a stuck earlier request held the later one beyond the bound")
	}
	unblockOnce.Do(func() { close(unblock) })
	wg.Wait()
	waitGateDrained(t, rig.a)
}

// When the platform hung up on the voice request before transcription
// finished, its request context is already done when ParseWebhook returns;
// the later text is then released only after the settle delay, so it is
// still accepted after the voice message.
func TestOrderClientDisconnectReleasesAfterSettle(t *testing.T) {
	rig := newOrderRig(t, map[string]time.Duration{"m-voice": 500 * time.Millisecond}, nil)
	impatient := &http.Client{Timeout: 100 * time.Millisecond}
	var wg sync.WaitGroup
	rig.postAfter(&wg, 0, impatient, callback(userAudio("01GONE", testUserID, "m-voice")))
	rig.postAfter(&wg, 250*time.Millisecond, nil, callback(userText("01AFTER", testUserID, "後來的文字")))
	wg.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for len(rig.sink.accepted()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rig.sink.accepted()
	if len(got) != 2 || got[0].id != "01GONE" || got[1].id != "01AFTER" {
		t.Fatalf("core received %v, want 01GONE then 01AFTER", rig.sink.ids())
	}
	if gap := got[1].at.Sub(got[0].at); gap < orderSettleDelay-50*time.Millisecond {
		t.Fatalf("text accepted %s after the voice message, want about the settle delay %s", gap, orderSettleDelay)
	}
	waitGateDrained(t, rig.a)
}

// A text from a user with no voice message in flight pays nothing.
func TestOrderTextWithoutVoiceDoesNotWait(t *testing.T) {
	a := newTestAdapter(t, nil)
	start := time.Now()
	for i := range 3 {
		parseOne(t, a, userText(fmt.Sprintf("01T%d", i), testUserID, "文字"))
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("three text webhooks took %s", d)
	}
	if n := a.order.queuedUsers(); n != 0 {
		t.Fatalf("text-only requests left %d queues", n)
	}
}

// A panic while converting a voice-carrying request releases its ticket at
// once, so the user's next request is not held.
func TestOrderPanicReleasesGate(t *testing.T) {
	blob := newBlobServer(t, serveFakeAudio)
	a := newTestAdapter(t, func(c *Config) { c.Transcriber = &panicOnceTranscriber{}; c.DataEndpoint = blob.URL })
	if !parseRecovering(t, a, audioEvent("01PANICGATE", "100001")) {
		t.Fatal("conversion did not panic")
	}
	if n := a.order.queuedUsers(); n != 0 {
		t.Fatalf("panicked request left %d queues", n)
	}
	start := time.Now()
	parseOne(t, a, userText("01NEXT", testUserID, "下一則"))
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("next request held for %s after the panic", d)
	}
}

func TestOrderUsers(t *testing.T) {
	body := callback(userText("1", testUserID, "x"), groupTextEvent, userAudio("2", otherUserID, "m"), userAudio("3", otherUserID, "n"), followEvent)
	var cb webhook.CallbackRequest
	if err := json.Unmarshal([]byte(body), &cb); err != nil {
		t.Fatal(err)
	}
	users, voice := orderUsers(cb.Events)
	if !equalIDs(users, testUserID, otherUserID) || !equalIDs(voice, otherUserID) {
		t.Fatalf("users=%v voice=%v", users, voice)
	}
}
