package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	demoTaskID      = "0a1b2c3d-4e5f-6789-abcd-ef0123456789"
	closingText     = "已結案。已執行：建立會議。已同步回報給林志豪。"
	duplicateAnswer = "「大安科技報價與檢討會」已經核准過了，不需要重複操作。"
)

// fakeDemoServer plays the server side of `mockcli demo` through the mock
// channel routes. revisedSlot and reportMeeting decide whether the revised
// card proposes a slot and whether the closing report has a scheduled
// meeting. The closing notice is held back until the staff outbox has been
// read once after the report, the way a PostgreSQL-backed server is slower
// to send it than the report.
type fakeDemoServer struct {
	revisedSlot   *meetingSlot
	reportMeeting bool

	mu              sync.Mutex
	msgs            []map[string]any
	seq             int64
	approvals       int
	closingPending  bool
	staffReadsAfter int
}

func (f *fakeDemoServer) add(recipient, kind, text, key string, extra map[string]any) {
	f.seq++
	m := map[string]any{"seq": f.seq, "recipient": recipient, "kind": kind, "text": text,
		"idempotency_key": key, "sent_at": time.Now().Format(time.RFC3339Nano)}
	for k, v := range extra {
		m[k] = v
	}
	f.msgs = append(f.msgs, m)
}

func cardActions(rev int) []map[string]any {
	return []map[string]any{
		{"type": "approve", "label": "核准並回報老闆", "task_id": demoTaskID, "revision": rev, "data": "approve:" + strconv.Itoa(rev)},
		{"type": "reject", "label": "退回修改", "task_id": demoTaskID, "revision": rev, "data": "reject:" + strconv.Itoa(rev)},
	}
}

func (f *fakeDemoServer) addClosing() {
	if f.closingPending {
		f.closingPending = false
		f.add("mock-xiaoming", kindText, closingText, demoTaskID+":closing-notice", nil)
	}
}

func (f *fakeDemoServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/webhooks/mock":
		var ev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ev)
		user, _ := ev["user_id"].(string)
		data, _ := ev["action_data"].(string)
		switch {
		case user == "mock-boss":
			f.add("mock-boss", kindText, "已交辦給王小明。", "", nil)
			wed := meetingSlot{Title: "檢討會", Start: time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)}
			f.add("mock-xiaoming", kindApprovalCard, "審批卡片 r1", demoTaskID+":card:r1",
				map[string]any{"actions": cardActions(1), "card": map[string]any{"meeting": wed}})
		case data == "reject:1":
			f.add("mock-xiaoming", kindText, "請輸入修改意見", "", nil)
		case user == "mock-xiaoming" && ev["type"] == "text":
			card := map[string]any{}
			text := "王小明的行事曆在 12/17（四） 沒有可用的空檔，暫未安排會議"
			if f.revisedSlot != nil {
				card["meeting"] = f.revisedSlot
				text = "審批卡片 r2"
			}
			f.add("mock-xiaoming", kindApprovalCard, text, demoTaskID+":card:r2",
				map[string]any{"actions": cardActions(2), "card": card})
		case strings.HasPrefix(data, "approve:"):
			f.approvals++
			if f.approvals == 1 {
				f.add("mock-xiaoming", kindText, "已核准，正在執行。", "", nil)
				report := map[string]any{"status": "COMPLETED"}
				if f.reportMeeting {
					report["meeting"] = f.revisedSlot
				}
				f.add("mock-boss", kindTaskReport, "【結案回報】", demoTaskID+":report", map[string]any{"report": report})
				f.closingPending = true
			} else {
				f.addClosing()
				f.add("mock-xiaoming", kindText, duplicateAnswer, "", nil)
			}
		}
		_, _ = w.Write([]byte(`{"accepted":1}`))
	case r.Method == http.MethodGet && r.URL.Path == "/mock/outbox":
		user := r.URL.Query().Get("user_id")
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		if user == "mock-xiaoming" && f.closingPending {
			if f.staffReadsAfter++; f.staffReadsAfter > 1 {
				f.addClosing()
			}
		}
		out := []map[string]any{}
		for _, m := range f.msgs {
			if m["seq"].(int64) > after && (user == "" || m["recipient"] == user) {
				out = append(out, m)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": out, "last_seq": f.seq})
	default:
		http.NotFound(w, r)
	}
}

func runFakeDemo(t *testing.T, f *fakeDemoServer) (string, error) {
	t.Helper()
	t.Setenv("APP_TIMEZONE", "Asia/Taipei")
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	var out bytes.Buffer
	err := runDemo(context.Background(), newClient(srv.URL, ""), []string{"-timeout", "3s"}, &out)
	return out.String(), err
}

func thursdayAt(hour int) *meetingSlot {
	start := time.Date(2026, 12, 17, hour-8, 0, 0, 0, time.UTC) // Asia/Taipei is UTC+8
	return &meetingSlot{Title: "檢討會", Start: start, End: start.Add(time.Hour)}
}

// A run whose revised card proposes no slot stops before the approval with
// the reset hint and never claims success.
func TestDemoFailsWhenRevisedCardHasNoSlot(t *testing.T) {
	out, err := runFakeDemo(t, &fakeDemoServer{})
	if err == nil {
		t.Fatalf("demo succeeded although no slot was proposed:\n%s", out)
	}
	for _, want := range []string{"沒有提出會議時段", "make reset && make up", "重新啟動伺服器"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(out, "Demo 完成") {
		t.Fatalf("output claims success:\n%s", out)
	}
}

// A run whose closing report has no scheduled meeting fails with the hint.
func TestDemoFailsWhenNothingWasBooked(t *testing.T) {
	out, err := runFakeDemo(t, &fakeDemoServer{revisedSlot: thursdayAt(10), reportMeeting: false})
	if err == nil {
		t.Fatalf("demo succeeded although no meeting was booked:\n%s", out)
	}
	for _, want := range []string{"沒有建立任何會議", "make reset && make up", "重新啟動伺服器"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(out, "Demo 完成") {
		t.Fatalf("output claims success:\n%s", out)
	}
}

// Step 5 shows the closing notice; step 6 shows the bot's answer to the
// duplicate click, not the closing notice that arrived late.
func TestDemoShowsTheAnswerToTheDuplicateClick(t *testing.T) {
	out, err := runFakeDemo(t, &fakeDemoServer{revisedSlot: thursdayAt(10), reportMeeting: true})
	if err != nil {
		t.Fatalf("demo: %v\n%s", err, out)
	}
	approval, duplicate, ok := strings.Cut(out, "重複點擊「核准」")
	if !ok {
		t.Fatalf("no duplicate-click step:\n%s", out)
	}
	if !strings.Contains(approval, closingText) {
		t.Errorf("approval step does not show the closing notice:\n%s", approval)
	}
	if !strings.Contains(duplicate, duplicateAnswer) || strings.Contains(duplicate, closingText) {
		t.Errorf("duplicate-click step shows the wrong message:\n%s", duplicate)
	}
	if !strings.Contains(out, "ℹ 重擬後提出的會議時段：12/17（四）10:00–11:00") || strings.Contains(out, "已經沒有空檔") {
		t.Errorf("narration of the Thursday-morning slot is wrong:\n%s", out)
	}
	if !strings.Contains(out, "✅ Demo 完成") {
		t.Errorf("successful run lacks the success line:\n%s", out)
	}
}

// When Thursday morning is full and the assistant offers the nearest free
// slot instead, the demo continues and says so.
func TestDemoNarratesAnotherSlot(t *testing.T) {
	out, err := runFakeDemo(t, &fakeDemoServer{revisedSlot: thursdayAt(14), reportMeeting: true})
	if err != nil {
		t.Fatalf("demo: %v\n%s", err, out)
	}
	if !strings.Contains(out, "下週四早上已經沒有空檔，助理改提最近的可用時段：12/17（四）14:00–15:00") {
		t.Fatalf("demo does not say the slot differs from the request:\n%s", out)
	}
}
