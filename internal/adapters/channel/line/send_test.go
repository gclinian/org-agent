package line

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
)

// uuidPattern matches the random (v4) and name-based (v5) UUIDs used as
// X-Line-Retry-Key.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[45][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

const (
	replyPath = "/v2/bot/message/reply"
	pushPath  = "/v2/bot/message/push"
)

// newAPIServer starts a fake Messaging API and an adapter pointed at it.
func newAPIServer(t *testing.T, respond func(path string) (int, string)) (*Adapter, *recorder) {
	t.Helper()
	rec := &recorder{respond: respond}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	a := newTestAdapter(t, func(c *Config) { c.APIEndpoint = srv.URL; c.HTTPClient = srv.Client() })
	return a, rec
}

func messagesOf(t *testing.T, r recordedRequest) []any {
	t.Helper()
	msgs, ok := decodeJSON(t, r.Body)["messages"].([]any)
	if !ok {
		t.Fatalf("request has no messages: %s", r.Body)
	}
	return msgs
}

func TestSendMessageReplyWhenTokenPresent(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("收到，已交辦給小明。").WithReplyToken("reply-token-1"))
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	reqs := rec.Requests()
	if len(reqs) != 1 || reqs[0].Path != replyPath {
		t.Fatalf("requests = %+v", reqs)
	}
	body := decodeJSON(t, reqs[0].Body)
	if body["replyToken"] != "reply-token-1" {
		t.Fatalf("replyToken = %v", body["replyToken"])
	}
	msgs := messagesOf(t, reqs[0])
	if len(msgs) != 1 {
		t.Fatalf("messages = %v", msgs)
	}
	m := msgs[0].(map[string]any)
	if m["type"] != "text" || m["text"] != "收到，已交辦給小明。" {
		t.Fatalf("message = %v", m)
	}
	if got := reqs[0].Header.Get("Authorization"); got != "Bearer "+testToken {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestSendMessageFallsBackToPush(t *testing.T) {
	a, rec := newAPIServer(t, func(path string) (int, string) {
		if path == replyPath {
			return http.StatusBadRequest, `{"message":"Invalid reply token"}`
		}
		return http.StatusOK, `{"sentMessages":[{"id":"1","quoteToken":"q"}]}`
	})
	err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hello").WithReplyToken("expired"))
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	reqs := rec.Requests()
	if len(reqs) != 2 || reqs[0].Path != replyPath || reqs[1].Path != pushPath {
		t.Fatalf("requests = %+v", reqs)
	}
	assertPush(t, reqs[1], "hello")
}

func TestSendMessagePushWithoutToken(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi")); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi")); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	reqs := rec.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v", reqs)
	}
	assertPush(t, reqs[0], "hi")
	assertPush(t, reqs[1], "hi")
	// Without an IdempotencyKey the two sends are distinct deliveries, so
	// LINE must not de-duplicate them.
	if reqs[0].Header.Get("X-Line-Retry-Key") == reqs[1].Header.Get("X-Line-Retry-Key") {
		t.Fatal("two unkeyed sends reused the same retry key")
	}
}

func assertPush(t *testing.T, r recordedRequest, text string) {
	t.Helper()
	if r.Path != pushPath || r.Method != http.MethodPost {
		t.Fatalf("not a push: %+v", r)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
		t.Fatalf("Authorization = %q", got)
	}
	if key := r.Header.Get("X-Line-Retry-Key"); !uuidPattern.MatchString(key) {
		t.Fatalf("X-Line-Retry-Key = %q, want a UUID", key)
	}
	body := decodeJSON(t, r.Body)
	if body["to"] != testUserID {
		t.Fatalf("to = %v", body["to"])
	}
	msgs := messagesOf(t, r)
	if len(msgs) != 1 || msgs[0].(map[string]any)["text"] != text {
		t.Fatalf("messages = %v", msgs)
	}
}

func TestSendMessageAPIError(t *testing.T) {
	a, rec := newAPIServer(t, func(string) (int, string) {
		return http.StatusInternalServerError, `{"message":"internal error"}`
	})
	err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi").WithReplyToken("tok"))
	if err == nil {
		t.Fatal("SendMessage succeeded, want error")
	}
	// The reply was answered with an error, so it was not delivered and a
	// push was tried; that push failed too and its error is returned.
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Op != "push" {
		t.Fatalf("err = %v (%#v), want push APIError with HTTP 500", err, apiErr)
	}
	if reqs := rec.Requests(); len(reqs) != 2 || reqs[0].Path != replyPath || reqs[1].Path != pushPath {
		t.Fatalf("requests = %+v, want the reply then a push", reqs)
	}
	err = a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi"))
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Op != "push" {
		t.Fatalf("err = %v (%#v), want push APIError with HTTP 500", err, apiErr)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error text lacks status: %v", err)
	}
}

// LINE does not send the messages of a reply it answers with an error
// status, so every 4xx or 5xx reply falls back to a push.
func TestSendMessageReplyErrorStatusFallsBackToPush(t *testing.T) {
	for _, status := range []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			a, rec := newAPIServer(t, func(path string) (int, string) {
				if path == replyPath {
					return status, `{"message":"refused"}`
				}
				return http.StatusOK, `{"sentMessages":[{"id":"1","quoteToken":"q"}]}`
			})
			if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("收到").WithReplyToken("tok")); err != nil {
				t.Fatalf("SendMessage: %v", err)
			}
			reqs := rec.Requests()
			if len(reqs) != 2 || reqs[0].Path != replyPath {
				t.Fatalf("requests = %+v, want the reply then a push", reqs)
			}
			assertPush(t, reqs[1], "收到")
		})
	}
}

// A reply LINE accepted with 200 but whose body the SDK could not decode
// was delivered; it must not be followed by a push.
func TestSendMessageReplyUndecodableSuccessDoesNotPush(t *testing.T) {
	a, rec := newAPIServer(t, func(path string) (int, string) {
		if path == replyPath {
			return http.StatusOK, `not json`
		}
		return http.StatusOK, `{"sentMessages":[]}`
	})
	err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("收到").WithReplyToken("tok"))
	if err == nil {
		t.Fatal("SendMessage succeeded, want the decode error")
	}
	if reqs := rec.Requests(); len(reqs) != 1 || reqs[0].Path != replyPath {
		t.Fatalf("requests = %+v, want the reply only", reqs)
	}
}

func TestSendMessageTransportError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	a := newTestAdapter(t, func(c *Config) { c.APIEndpoint = url })
	err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi"))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 0 {
		t.Fatalf("err = %v, want APIError without status", err)
	}
}

func TestSendMessageRejectsBadInput(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	if err := a.SendMessage(context.Background(), "", domain.TextMessage("hi")); err == nil {
		t.Fatal("empty recipient accepted")
	}
	if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("  \n ")); err == nil {
		t.Fatal("blank text accepted")
	}
	if n := len(rec.Requests()); n != 0 {
		t.Fatalf("%d requests sent for invalid input", n)
	}
}

func TestSendMessageSplitsLongText(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	line := strings.Repeat("報", 99) + "\n" // 100 runes per line
	text := strings.Repeat(line, 120)      // 12,000 runes
	if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage(text)); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	msgs := messagesOf(t, rec.Requests()[0])
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	var joined strings.Builder
	for i, m := range msgs {
		s := m.(map[string]any)["text"].(string)
		if n := utf8.RuneCountInString(s); n > MaxTextUnits {
			t.Fatalf("message %d has %d runes", i, n)
		}
		if strings.HasSuffix(s, "\n") || !strings.HasSuffix(s, "報") {
			t.Fatalf("message %d not cut at a line boundary: ...%q", i, s[len(s)-6:])
		}
		joined.WriteString(s + "\n")
	}
	if joined.String() != text {
		t.Fatal("split text does not reassemble into the original")
	}
}

func TestSendMessageTruncatesBeyondFiveMessages(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	text := strings.Repeat("字", 30000) // one line, six messages' worth
	if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage(text)); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	msgs := messagesOf(t, rec.Requests()[0])
	if len(msgs) != MaxMessagesPerRequest {
		t.Fatalf("got %d messages", len(msgs))
	}
	last := msgs[len(msgs)-1].(map[string]any)["text"].(string)
	if !strings.HasSuffix(last, "…") || utf8.RuneCountInString(last) > MaxTextUnits {
		t.Fatalf("last message not truncated with ellipsis (len %d)", utf8.RuneCountInString(last))
	}
}

func TestSendMessageRichKinds(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	card := fullCard()
	card.Summary = strings.Repeat("很長的摘要內容。", 200)
	if err := a.SendMessage(context.Background(), testUserID, domain.CardMessage(card)); err != nil {
		t.Fatalf("send card: %v", err)
	}
	if err := a.SendMessage(context.Background(), testUserID, domain.ReportMessage(completedReport())); err != nil {
		t.Fatalf("send report: %v", err)
	}
	unknown := domain.OutboundMessage{Kind: "carousel", Text: "純文字備援"}
	if err := a.SendMessage(context.Background(), testUserID, unknown); err != nil {
		t.Fatalf("send unknown kind: %v", err)
	}
	cardWithoutPayload := domain.OutboundMessage{Kind: domain.MessageApprovalCard, Text: "沒有卡片內容"}
	if err := a.SendMessage(context.Background(), testUserID, cardWithoutPayload); err != nil {
		t.Fatalf("send card without payload: %v", err)
	}

	reqs := rec.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d", len(reqs))
	}
	for i, wantPlain := range []string{domain.CardMessage(card).PlainText(), completedReport().PlainText()} {
		msgs := messagesOf(t, reqs[i])
		if len(msgs) != 1 {
			t.Fatalf("request %d: %d messages", i, len(msgs))
		}
		m := msgs[0].(map[string]any)
		if m["type"] != "flex" {
			t.Fatalf("request %d: type %v", i, m["type"])
		}
		alt := m["altText"].(string)
		if utf8.RuneCountInString(alt) > MaxAltTextUnits {
			t.Fatalf("request %d: altText has %d runes", i, utf8.RuneCountInString(alt))
		}
		prefix := strings.TrimSuffix(alt, "…")
		if !strings.HasPrefix(wantPlain, prefix) {
			t.Fatalf("request %d: altText is not the plain text rendering: %q", i, alt)
		}
		if c := m["contents"].(map[string]any); c["type"] != "bubble" {
			t.Fatalf("request %d: contents type %v", i, c["type"])
		}
	}
	for i, want := range []string{"純文字備援", "沒有卡片內容"} {
		msgs := messagesOf(t, reqs[2+i])
		if m := msgs[0].(map[string]any); m["type"] != "text" || m["text"] != want {
			t.Fatalf("fallback message = %v", m)
		}
	}
}

func TestSendMessageConcurrent(t *testing.T) {
	a, rec := newAPIServer(t, nil)
	const n = 16
	errs := make(chan error, n)
	for i := range n {
		go func() {
			ctx := context.WithValue(context.Background(), ctxKey{}, i)
			errs <- a.SendMessage(ctx, testUserID, domain.TextMessage("並行").WithReplyToken("tok"))
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
	}
	if got := len(rec.Requests()); got != n {
		t.Fatalf("requests = %d, want %d", got, n)
	}
}

// dedupServer is a fake Messaging API that de-duplicates pushes by
// X-Line-Retry-Key the way LINE documents it: the first request with a key
// is accepted, later ones get 409 with x-line-accepted-request-id. The first
// accepted push can be made to answer late, so the caller times out after
// LINE has already delivered the message.
type dedupServer struct {
	mu        sync.Mutex
	accepted  map[string]string // retry key -> request id
	delivered int
	pushes    int
	replies   int
	delay     time.Duration
}

func (s *dedupServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	s.mu.Lock()
	if r.URL.Path == replyPath {
		s.replies++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sentMessages":[{"id":"9","quoteToken":"q"}]}`)
		return
	}
	s.pushes++
	key := r.Header.Get("X-Line-Retry-Key")
	if id, ok := s.accepted[key]; ok {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Line-Accepted-Request-Id", id)
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"The retry key is already accepted","sentMessages":[{"id":"1","quoteToken":"q"}]}`)
		return
	}
	id := fmt.Sprintf("req-%d", len(s.accepted)+1)
	s.accepted[key] = id
	s.delivered++
	delay := s.delay
	s.delay = 0 // only the first accepted push answers late
	s.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"sentMessages":[{"id":"1","quoteToken":"q"}]}`)
}

func (s *dedupServer) counts() (delivered, pushes, replies int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delivered, s.pushes, s.replies
}

func newDedupServer(t *testing.T, delay time.Duration) (*Adapter, *dedupServer) {
	t.Helper()
	ds := &dedupServer{accepted: map[string]string{}, delay: delay}
	srv := httptest.NewServer(ds)
	t.Cleanup(srv.Close)
	a := newTestAdapter(t, func(c *Config) { c.APIEndpoint = srv.URL; c.HTTPClient = srv.Client() })
	return a, ds
}

// A keyed push that LINE accepted but whose response was lost is retried by
// the core with the same IdempotencyKey; LINE must see the same retry key,
// answer 409, and SendMessage must report success without a second copy.
func TestSendMessageKeyedRetryIsDeduplicated(t *testing.T) {
	a, ds := newDedupServer(t, 500*time.Millisecond)
	msg := domain.CardMessage(fullCard()).WithIdempotencyKey(fixtureTaskID + ":card:r1")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	err := a.SendMessage(ctx, testUserID, msg)
	cancel()
	if err == nil {
		t.Fatal("first SendMessage succeeded, want a timeout")
	}
	if err := a.SendMessage(context.Background(), testUserID, msg); err != nil {
		t.Fatalf("retried SendMessage: %v, want nil for an already accepted retry key", err)
	}
	if delivered, pushes, _ := ds.counts(); delivered != 1 || pushes != 2 {
		t.Fatalf("delivered=%d pushes=%d, want 1 delivery out of 2 pushes", delivered, pushes)
	}

	// A different logical message is a new delivery.
	if err := a.SendMessage(context.Background(), testUserID, msg.WithIdempotencyKey(fixtureTaskID+":card:r2")); err != nil {
		t.Fatalf("SendMessage r2: %v", err)
	}
	if delivered, _, _ := ds.counts(); delivered != 2 {
		t.Fatalf("delivered=%d, want 2", delivered)
	}
}

// A keyed message is pushed even when it carries a reply token: only a push
// can be de-duplicated by LINE.
func TestSendMessageKeyedIgnoresReplyToken(t *testing.T) {
	a, ds := newDedupServer(t, 0)
	msg := domain.TextMessage("已排定會議").WithReplyToken("tok").WithIdempotencyKey("t1:closing-notice")
	for range 2 {
		if err := a.SendMessage(context.Background(), testUserID, msg); err != nil {
			t.Fatalf("SendMessage: %v", err)
		}
	}
	if delivered, pushes, replies := ds.counts(); delivered != 1 || pushes != 2 || replies != 0 {
		t.Fatalf("delivered=%d pushes=%d replies=%d, want 1/2/0", delivered, pushes, replies)
	}
}

func TestSendMessageConflictWithoutHeaderIsSuccess(t *testing.T) {
	a, rec := newAPIServer(t, func(string) (int, string) {
		return http.StatusConflict, `{"message":"The retry key is already accepted"}`
	})
	if err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi").WithIdempotencyKey("k")); err != nil {
		t.Fatalf("SendMessage: %v, want nil on 409", err)
	}
	if n := len(rec.Requests()); n != 1 {
		t.Fatalf("requests = %d", n)
	}
}

// A reply that times out may have reached the user; it must not be followed
// by a push.
func TestSendMessageReplyTimeoutDoesNotPush(t *testing.T) {
	var pushes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pushPath {
			pushes.Add(1)
			_, _ = io.WriteString(w, `{"sentMessages":[]}`)
			return
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	a := newTestAdapter(t, func(c *Config) { c.APIEndpoint = srv.URL; c.HTTPClient = srv.Client() })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := a.SendMessage(ctx, testUserID, domain.TextMessage("收到").WithReplyToken("tok"))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Op != "reply" || apiErr.StatusCode != 0 {
		t.Fatalf("err = %v, want a reply transport error", err)
	}
	if n := pushes.Load(); n != 0 {
		t.Fatalf("%d pushes after a reply timeout, want 0", n)
	}
}

func TestRetryKeyFor(t *testing.T) {
	k1 := retryKeyFor(testUserID, "t1:card:r1")
	if !uuidPattern.MatchString(k1) || k1[14] != '5' {
		t.Fatalf("derived key %q is not a v5 UUID", k1)
	}
	if k2 := retryKeyFor(testUserID, "t1:card:r1"); k2 != k1 {
		t.Fatalf("derived key not stable: %q vs %q", k1, k2)
	}
	if k := retryKeyFor(testUserID, "t1:card:r2"); k == k1 {
		t.Fatal("different idempotency keys share a retry key")
	}
	if k := retryKeyFor("Uother", "t1:card:r1"); k == k1 {
		t.Fatal("different recipients share a retry key")
	}
	r1, r2 := retryKeyFor(testUserID, ""), retryKeyFor(testUserID, "")
	if r1 == r2 || !uuidPattern.MatchString(r1) {
		t.Fatalf("unkeyed retry keys %q, %q: want distinct UUIDs", r1, r2)
	}
}
