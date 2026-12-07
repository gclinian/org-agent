package line

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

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
	if reqs[0].Header.Get("X-Line-Retry-Key") == reqs[1].Header.Get("X-Line-Retry-Key") {
		t.Fatal("two sends reused the same retry key")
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
	a, _ := newAPIServer(t, func(string) (int, string) {
		return http.StatusInternalServerError, `{"message":"internal error"}`
	})
	err := a.SendMessage(context.Background(), testUserID, domain.TextMessage("hi").WithReplyToken("tok"))
	if err == nil {
		t.Fatal("SendMessage succeeded, want error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Op != "push" {
		t.Fatalf("err = %v (%#v), want push APIError with HTTP 500", err, apiErr)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error text lacks status: %v", err)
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
