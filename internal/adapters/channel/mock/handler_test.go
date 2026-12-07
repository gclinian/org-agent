package mock

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

func getOutbox(t *testing.T, h http.Handler, target string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decodeOutbox(t *testing.T, w *httptest.ResponseRecorder) OutboxResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var resp OutboxResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
	return resp
}

func TestOutboxHandlerListsMessages(t *testing.T) {
	a := newTestAdapter(t, Config{})
	h := a.OutboxHandler()

	// Empty outbox: an empty list, never null.
	w := getOutbox(t, h, "/debug/mock/outbox", nil)
	if !strings.Contains(w.Body.String(), `"messages":[]`) {
		t.Fatalf("empty body = %s", w.Body)
	}

	card := sampleCard()
	send(t, a, "mock-boss", domain.TextMessage("已交辦給王小明"))
	send(t, a, "mock-xiaoming", domain.CardMessage(card))
	send(t, a, "mock-boss", domain.ReportMessage(domain.TaskReport{TaskID: card.TaskID, Title: "結案", Status: domain.StatusCompleted}))

	resp := decodeOutbox(t, getOutbox(t, h, "/debug/mock/outbox", nil))
	if resp.LastSeq != 3 || len(resp.Messages) != 3 {
		t.Fatalf("resp = %+v", resp)
	}
	text := resp.Messages[0]
	if text.Seq != 1 || text.Recipient != "mock-boss" || text.Kind != domain.MessageText ||
		text.Text != "已交辦給王小明" || text.Card != nil || text.Report != nil || len(text.Actions) != 0 {
		t.Fatalf("text message = %+v", text)
	}
	if sent, err := time.Parse(time.RFC3339, text.SentAt); err != nil || !sent.Equal(testNow) {
		t.Fatalf("sent_at %q: %v", text.SentAt, err)
	}

	cm := resp.Messages[1]
	if cm.Kind != domain.MessageApprovalCard || cm.Card == nil || cm.Card.Title != card.Title ||
		cm.Text != domain.CardMessage(card).PlainText() {
		t.Fatalf("card message = %+v", cm)
	}
	if len(cm.Actions) != 2 {
		t.Fatalf("actions = %+v", cm.Actions)
	}
	approve, reject := cm.Actions[0], cm.Actions[1]
	if approve.Type != domain.ActionApprove || approve.Label != domain.LabelApprove ||
		approve.TaskID != card.TaskID || approve.Revision != 1 || approve.Data != card.Actions[0].Encode() {
		t.Fatalf("approve action = %+v", approve)
	}
	if reject.Label != domain.LabelReject { // default caption when the card has none
		t.Fatalf("reject label = %q", reject.Label)
	}
	if parsed, err := domain.ParseCardAction(reject.Data); err != nil || parsed.Type != domain.ActionReject {
		t.Fatalf("reject data %q: %+v %v", reject.Data, parsed, err)
	}

	if rm := resp.Messages[2]; rm.Kind != domain.MessageTaskReport || rm.Report == nil || rm.Report.Title != "結案" {
		t.Fatalf("report message = %+v", rm)
	}

	// The raw JSON uses the documented field names.
	raw := getOutbox(t, h, "/debug/mock/outbox?user_id=mock-xiaoming", nil).Body.String()
	for _, key := range []string{`"seq":2`, `"recipient":"mock-xiaoming"`, `"kind":"approval_card"`, `"card":{`, `"actions":[`, `"data":"`, `"sent_at":"`, `"last_seq":3`} {
		if !strings.Contains(raw, key) {
			t.Errorf("response lacks %s: %s", key, raw)
		}
	}
}

func TestOutboxHandlerFilters(t *testing.T) {
	a := newTestAdapter(t, Config{})
	h := a.OutboxHandler()
	for _, to := range []string{"a", "b", "a", "b", "a"} {
		send(t, a, to, domain.TextMessage(to))
	}
	tests := []struct {
		query string
		want  []int64
	}{
		{"", []int64{1, 2, 3, 4, 5}},
		{"?user_id=a", []int64{1, 3, 5}},
		{"?after=2", []int64{3, 4, 5}},
		{"?user_id=b&after=2", []int64{4}},
		{"?user_id=c", nil},
		{"?after=5&wait=0", nil},
	}
	for _, tc := range tests {
		resp := decodeOutbox(t, getOutbox(t, h, "/outbox"+tc.query, nil))
		var got []int64
		for _, m := range resp.Messages {
			got = append(got, m.Seq)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%q: seqs = %v, want %v", tc.query, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%q: seqs = %v, want %v", tc.query, got, tc.want)
			}
		}
		if resp.LastSeq != 5 {
			t.Fatalf("%q: last_seq = %d", tc.query, resp.LastSeq)
		}
	}
}

func TestOutboxHandlerBadRequests(t *testing.T) {
	h := newTestAdapter(t, Config{}).OutboxHandler()
	for _, q := range []string{"?after=-1", "?after=x", "?wait=31", "?wait=-1", "?wait=1.5", "?wait=abc"} {
		if w := getOutbox(t, h, "/outbox"+q, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d", q, w.Code)
		}
	}
}

func TestOutboxHandlerMethod(t *testing.T) {
	h := newTestAdapter(t, Config{}).OutboxHandler()
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(m, "/outbox", nil))
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodGet {
			t.Errorf("%s: status %d, Allow %q", m, w.Code, w.Header().Get("Allow"))
		}
	}
}

func TestOutboxHandlerToken(t *testing.T) {
	a := newTestAdapter(t, Config{Token: "s3cret"})
	send(t, a, "u", domain.TextMessage("secret plan"))
	h := a.OutboxHandler()

	for name, hdr := range map[string]http.Header{
		"missing": nil,
		"wrong":   {TokenHeader: {"guess"}},
	} {
		w := getOutbox(t, h, "/outbox", hdr)
		if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "secret plan") {
			t.Errorf("%s: status %d body %s", name, w.Code, w.Body)
		}
	}
	resp := decodeOutbox(t, getOutbox(t, h, "/outbox", http.Header{TokenHeader: {"s3cret"}}))
	if len(resp.Messages) != 1 {
		t.Fatalf("authorised response = %+v", resp)
	}
}

func TestOutboxHandlerLongPollReturnsEarly(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	h := a.OutboxHandler()
	send(t, a, "mock-boss", domain.TextMessage("old"))

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- getOutbox(t, h, "/outbox?user_id=mock-boss&after=1&wait=30", nil)
	}()
	recv(t, blocked)
	send(t, a, "mock-other", domain.TextMessage("not for boss"))
	recv(t, blocked) // still waiting: wrong recipient
	send(t, a, "mock-boss", domain.TextMessage("新訊息"))

	resp := decodeOutbox(t, recv(t, done))
	if len(resp.Messages) != 1 || resp.Messages[0].Seq != 3 || resp.Messages[0].Text != "新訊息" || resp.LastSeq != 3 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestOutboxHandlerLongPollImmediateWhenAvailable(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	send(t, a, "u", domain.TextMessage("ready"))
	resp := decodeOutbox(t, getOutbox(t, a.OutboxHandler(), "/outbox?wait=30", nil))
	if len(resp.Messages) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	select {
	case <-blocked:
		t.Fatal("handler blocked although a record was available")
	default:
	}
}

func TestOutboxHandlerLongPollTimeout(t *testing.T) {
	a := newTestAdapter(t, Config{})
	send(t, a, "u", domain.TextMessage("old"))
	resp := decodeOutbox(t, getOutbox(t, a.OutboxHandler(), "/outbox?after=1&wait=1", nil))
	if len(resp.Messages) != 0 || resp.LastSeq != 1 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestOutboxHandlerClientGone(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/outbox?wait=30", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.OutboxHandler().ServeHTTP(w, r)
	}()
	recv(t, blocked)
	cancel()
	recv(t, done)
	if w.Body.Len() != 0 {
		t.Fatalf("wrote %q to a departed client", w.Body)
	}
}

func TestOutboxHandlerIdempotencyKey(t *testing.T) {
	a := newTestAdapter(t, Config{})
	send(t, a, "mock-boss", domain.ReportMessage(domain.TaskReport{TaskID: "t1", Title: "結案"}).WithIdempotencyKey("t1:report"))
	send(t, a, "mock-boss", domain.TextMessage("收到"))

	w := getOutbox(t, a.OutboxHandler(), "/debug/mock/outbox", nil)
	if raw := w.Body.String(); !strings.Contains(raw, `"idempotency_key":"t1:report"`) {
		t.Fatalf("response lacks idempotency_key: %s", raw)
	}
	resp := decodeOutbox(t, w)
	if resp.Messages[0].IdempotencyKey != "t1:report" || resp.Messages[1].IdempotencyKey != "" {
		t.Fatalf("messages = %+v", resp.Messages)
	}
}
