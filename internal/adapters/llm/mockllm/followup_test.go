package mockllm

import (
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/ports"
)

// endsWithQuestion reports whether the reply's last line is a question.
func endsWithQuestion(reply string) bool {
	lines := strings.Split(strings.TrimSpace(reply), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	return strings.HasSuffix(last, "？") || strings.HasSuffix(last, "?")
}

func TestBrainSupervisorNobodyNamedThenName(t *testing.T) {
	for _, tc := range []struct{ request, answer string }{
		{"叫阿明查大安科技上季報價", "王小明"},
		{"幫我查一下大安科技上季的報價", "小明"},
	} {
		resp, got := superviseTurns(t, demoRoster, tc.request)
		reply := resp.Message.Content
		if len(got) != 0 || !endsWithQuestion(reply) || !strings.Contains(reply, "王小明") {
			t.Fatalf("%q: dispatches = %+v, reply = %q; want a question naming the team", tc.request, got, reply)
		}
		msgs := supervisorChat(t, demoRoster, tc.request, reply, tc.answer).Messages
		if original, ok := pendingQuestion(msgs, len(msgs)-1); !ok || original != tc.request {
			t.Fatalf("%q: pendingQuestion = %q, %v", tc.request, original, ok)
		}

		_, got = superviseTurns(t, demoRoster, tc.request, reply, tc.answer)
		if len(got) != 1 {
			t.Fatalf("%q -> %q: dispatches = %+v", tc.request, tc.answer, got)
		}
		d := got[0]
		if d.AssigneeID != "emp-xm" || d.Instructions != tc.request || d.Title != "大安科技報價查詢" {
			t.Errorf("%q -> %q: dispatch = %+v, want the original request for emp-xm", tc.request, tc.answer, d)
		}
	}
}

func TestBrainSupervisorNameOnlyAsksWhatToHandOver(t *testing.T) {
	resp, got := superviseTurns(t, demoRoster, "小明")
	reply := resp.Message.Content
	if len(got) != 0 {
		t.Fatalf("a bare name was dispatched: %+v", got)
	}
	if !endsWithQuestion(reply) || !strings.Contains(reply, "王小明") || !strings.Contains(reply, "什麼事") {
		t.Fatalf("reply = %q, want a question about what 王小明 should do", reply)
	}

	_, got = superviseTurns(t, demoRoster, "小明", reply, "查一下大安科技上季的報價")
	if len(got) != 1 || got[0].AssigneeID != "emp-xm" || got[0].Instructions != "查一下大安科技上季的報價" ||
		got[0].Title != "大安科技報價查詢" {
		t.Fatalf("dispatches = %+v, want the work for emp-xm", got)
	}

	// Several names at once.
	resp, got = superviseTurns(t, demoRoster, "請小明和美華")
	if len(got) != 0 || !strings.Contains(resp.Message.Content, "王小明、李美華") {
		t.Fatalf("dispatches = %+v reply = %q", got, resp.Message.Content)
	}
	_, got = superviseTurns(t, demoRoster, "請小明和美華", resp.Message.Content, "一起整理年終客戶名單")
	if len(got) != 2 || got[0].Instructions != "一起整理年終客戶名單" || got[1].AssigneeID != "emp-mh" {
		t.Fatalf("dispatches = %+v", got)
	}

	// After an acknowledgement (no pending question) a bare name is asked
	// about too, never dispatched as its own instructions.
	ack := "收到！\n・已交辦給王小明的助理處理：#7F3A2B\n助理整理好後會先請承辦人確認，確認後再向您回報結果。"
	resp, got = superviseTurns(t, demoRoster, DemoTranscript, ack, "小明")
	if len(got) != 0 || !endsWithQuestion(resp.Message.Content) {
		t.Fatalf("dispatches = %+v reply = %q", got, resp.Message.Content)
	}

	// The answer may drop the matter, or name somebody else instead.
	resp, got = superviseTurns(t, demoRoster, "小明", reply, "算了，謝謝")
	if len(got) != 0 || resp.Message.Content != cancelledReply {
		t.Fatalf("dispatches = %+v reply = %q", got, resp.Message.Content)
	}
	resp, got = superviseTurns(t, demoRoster, "小明", reply, "美華")
	if len(got) != 0 || !strings.Contains(resp.Message.Content, "李美華") || !endsWithQuestion(resp.Message.Content) {
		t.Fatalf("dispatches = %+v reply = %q", got, resp.Message.Content)
	}
	// A task that merely contains a cancelling word is still a task.
	_, got = superviseTurns(t, demoRoster, "小明", reply, "取消明天下午的會議")
	if len(got) != 1 || got[0].Instructions != "取消明天下午的會議" {
		t.Fatalf("dispatches = %+v", got)
	}
}

func TestDeriveTitleTrimsSeparatorAfterName(t *testing.T) {
	text := "小明，幫我查一下大安科技上季報價；美華，約宏遠電子下週二下午開會"
	_, got := superviseTurns(t, demoRoster, text)
	if len(got) != 2 {
		t.Fatalf("dispatches = %+v", got)
	}
	if got[1].AssigneeID != "emp-mh" || got[1].Title != "約宏遠電子下週二下午開會" {
		t.Errorf("美華's dispatch = %+v", got[1])
	}
	for _, in := range []string{"美華，整理年終客戶名單", "美華：整理年終客戶名單", "美華 、整理年終客戶名單", "請美華, 整理年終客戶名單"} {
		if title := deriveTitle(in, findMentions(in, demoRoster)); title != "整理年終客戶名單" {
			t.Errorf("deriveTitle(%q) = %q", in, title)
		}
	}
}

// demoDraftConvo runs the demo request up to the first submitted draft,
// whose meeting is 12/16 14:00, and returns the conversation.
func demoDraftConvo(t *testing.T, b *Brain, tools ...string) (*employeeConvo, ports.SubmitDraftArgs) {
	t.Helper()
	conv := newEmployeeConvo(t, agentBrief("大安科技報價查詢與檢討會安排", DemoTranscript, DemoTranscript), tools...)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0), slotAt(16, 15, 0)),
	})
	first := submitted(t, conv.step(b))
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	return conv, first
}

func TestBrainEmployeeSummaryIsNeutral(t *testing.T) {
	_, draft := demoDraftConvo(t, quietBrain())
	for _, want := range []string{"大安科技", "NT$1,260,000", "12/16（三）14:00–15:00", "大安科技報價檢討會"} {
		if !strings.Contains(draft.Summary, want) {
			t.Errorf("summary %q lacks %q", draft.Summary, want)
		}
	}
	for _, unwanted := range []string{"建議", "召開", "擬於", "待您核准", "請確認"} {
		if strings.Contains(draft.Summary, unwanted) {
			t.Errorf("summary %q reads as a proposal (%q); it is repeated in the closing report", draft.Summary, unwanted)
		}
	}
}

// systemNoticeRequest is the redraft request the employee agent writes for
// a notice of the service (see internal/agent).
func systemNoticeRequest(notice string) string {
	return "第 1 版草稿已由王小明核准，但系統執行核准的動作時發現無法照原方案進行，系統通知如下：\n" +
		ports.WrapTag(ports.TagSystemNotice, notice) +
		"\n\n這是系統通知，不是王小明的修改意見，王小明並沒有退回草稿。請重新呼叫工具查詢（例如重新查空檔），改提一個可行的替代方案，" +
		"最後用 submit_draft 提交一份完整的新草稿（不是只寫修改的部分），並在 notes 說明為何更動；說明時不要寫成是王小明的意見或要求。"
}

// The service's notices (Feedback.Text with Source = system), quoting the
// calendar tool's rejections.
const (
	pastNotice = "核准後執行時發現原方案無法執行：會議時段 12/16（三）14:00–15:00 已經開始或已過" +
		"（現在是 12/16（三）14:20），無法建立會議。"
	takenNotice = "核准後執行時發現原方案無法執行：會議時段 12/16（三）14:00–15:00 與行事曆上的「客戶拜訪」" +
		"12/16（三）13:30–14:30 時間重疊，無法建立會議。"
)

// The shapes of a task stored before the upgrade: a label in front and
// instructions to the reader at the end.
const (
	oldPastNotice = "（系統通知，非承辦人意見）核准後執行時發現原方案無法執行：會議時段 12/16（三）14:00–15:00 已經開始或已過" +
		"（現在是 12/16（三）14:20），無法建立會議，請改選之後的時段。請重新查詢，提出可行的新方案。"
	oldTakenNotice = "（系統通知，非承辦人意見）核准後執行時發現原方案無法執行：會議時段 12/16（三）14:00–15:00 與行事曆上的「客戶拜訪」" +
		"12/16（三）13:30–14:30 時間重疊，無法建立會議，請改選其他時段。請重新查詢，提出可行的新方案。"
)

func assertNotFeedback(t *testing.T, draft ports.SubmitDraftArgs) {
	t.Helper()
	all := draft.Summary + "\n" + draft.Notes
	for _, unwanted := range []string{"已依回饋", "回饋", "系統通知，非承辦人意見", "沒有空檔", "請重新查詢", "請改選"} {
		if strings.Contains(all, unwanted) {
			t.Errorf("draft presents the notice wrongly (%q):\nsummary %q\nnotes %q", unwanted, draft.Summary, draft.Notes)
		}
	}
}

func TestBrainEmployeeSystemNoticeFindsAnotherSlot(t *testing.T) {
	for _, tc := range []struct {
		name, notice, reason string
	}{
		{"slot already past", pastNotice, "已經開始或已過"},
		{"slot taken", takenNotice, "時間重疊"},
		{"slot already past, stored before the upgrade", oldPastNotice, "已經開始或已過"},
		{"slot taken, stored before the upgrade", oldTakenNotice, "時間重疊"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := quietBrain()
			conv, _ := demoDraftConvo(t, b)
			conv.user(systemNoticeRequest(tc.notice))

			calls := callsByName(t, conv.step(b))
			if len(calls) != 1 {
				t.Fatalf("calls = %v, want only a new calendar query", calls)
			}
			want := ports.FreeSlotsArgs{DateFrom: "2026-12-16", DateTo: "2026-12-16", PartOfDay: ports.PartOfDayAfternoon, DurationMinutes: 60}
			if got := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); got != want {
				t.Fatalf("slot args = %+v, want the originally requested range %+v", got, want)
			}
			conv.answer(map[string]any{
				ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 15, 0), slotAt(16, 16, 0)),
			})
			draft := submitted(t, conv.step(b))
			if draft.Meeting == nil || draft.Meeting.Start != "2026-12-16T15:00:00+08:00" {
				t.Fatalf("meeting = %+v, want the earliest viable slot 15:00", draft.Meeting)
			}
			if !strings.Contains(draft.Notes, tc.reason) || !strings.Contains(draft.Notes, "12/16（三）15:00–16:00") {
				t.Errorf("notes = %q, want the notice's reason (%q) and the new slot", draft.Notes, tc.reason)
			}
			if !strings.Contains(draft.Summary, "12/16（三）15:00–16:00") {
				t.Errorf("summary = %q", draft.Summary)
			}
			if _, ok := section(draft, sectionQuotes); !ok {
				t.Error("the quotation highlights were lost")
			}
			assertNotFeedback(t, draft)
		})
	}
}

func TestBrainEmployeeSystemNoticeWithoutViableSlot(t *testing.T) {
	b := quietBrain()
	conv, _ := demoDraftConvo(t, b)
	conv.user(systemNoticeRequest(pastNotice))
	conv.step(b)
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon")})
	calls := callsByName(t, conv.step(b))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-17", DateTo: "2026-12-23", PartOfDay: ports.PartOfDayAny, DurationMinutes: 60}
	if got := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); got != want {
		t.Fatalf("calls = %v, want the widened search %+v", calls, want)
	}
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-23", "any")})
	draft := submitted(t, conv.step(b))
	if draft.Meeting != nil {
		t.Fatalf("meeting = %+v, want none", draft.Meeting)
	}
	if !strings.Contains(draft.Summary, "暫未安排會議") || !strings.Contains(draft.Summary, "12/16（三）下午") {
		t.Errorf("summary = %q", draft.Summary)
	}
	if !strings.Contains(draft.Notes, "已經開始或已過") || !strings.Contains(draft.Notes, "都已排滿") {
		t.Errorf("notes = %q", draft.Notes)
	}
	assertNotFeedback(t, draft)
}

func TestBrainEmployeeSystemNoticeWidensTheSearch(t *testing.T) {
	b := quietBrain()
	conv, _ := demoDraftConvo(t, b)
	conv.user(systemNoticeRequest(takenNotice))
	conv.step(b)
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon")})
	conv.step(b)
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-23", "any", slotAt(17, 9, 0), slotAt(17, 10, 0))})
	draft := submitted(t, conv.step(b))
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-17T09:00:00+08:00" {
		t.Fatalf("meeting = %+v, want the nearest later slot 12/17 09:00", draft.Meeting)
	}
	want := "核准後發現原定的會議無法建立：會議時段 12/16（三）14:00–15:00 與行事曆上的「客戶拜訪」12/16（三）13:30–14:30 時間重疊。\n" +
		"12/16（三）下午已無空檔，改提最接近的 12/17（四）09:00–10:00。"
	if draft.Notes != want {
		t.Errorf("notes = %q\nwant    %q", draft.Notes, want)
	}
	assertNotFeedback(t, draft)
}

func TestBrainEmployeeSystemNoticeWithoutCalendarTool(t *testing.T) {
	b := quietBrain()
	conv, _ := demoDraftConvo(t, b)
	conv.req.Tools = specs(ports.ToolCRMSearchQuotes, ports.FuncSubmitDraft)
	conv.user(systemNoticeRequest(takenNotice))
	draft := submitted(t, conv.step(b))
	if draft.Meeting != nil {
		t.Fatalf("the failed slot was proposed again: %+v", draft.Meeting)
	}
	if !strings.Contains(draft.Notes, "時間重疊") {
		t.Errorf("notes = %q", draft.Notes)
	}
	assertNotFeedback(t, draft)
}

func TestBrainEmployeeRedraftSummaryIsNeutral(t *testing.T) {
	b := quietBrain()
	conv, _ := demoDraftConvo(t, b)
	conv.user("王小明看過第 1 版草稿後退回修改，回饋如下：\n" + ports.WrapTag(ports.TagFeedback, "改成下週四早上"))
	calls := callsByName(t, conv.step(b))
	if got := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); got.DateFrom != "2026-12-17" || got.PartOfDay != ports.PartOfDayMorning {
		t.Fatalf("slot args = %+v", got)
	}
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-17", "morning", slotAt(17, 9, 0))})
	draft := submitted(t, conv.step(b))
	want := "已查到大安科技上一季共 1 份報價（合計 NT$1,260,000），會議「大安科技報價檢討會」：12/17（四）09:00–10:00。"
	if draft.Summary != want || draft.Meeting == nil {
		t.Errorf("summary = %q, want %q (meeting %+v)", draft.Summary, want, draft.Meeting)
	}
}

func TestNoticeReason(t *testing.T) {
	for in, want := range map[string]string{
		pastNotice:     "會議時段 12/16（三）14:00–15:00 已經開始或已過（現在是 12/16（三）14:20）",
		oldPastNotice:  "會議時段 12/16（三）14:00–15:00 已經開始或已過（現在是 12/16（三）14:20）",
		takenNotice:    "會議時段 12/16（三）14:00–15:00 與行事曆上的「客戶拜訪」12/16（三）13:30–14:30 時間重疊",
		oldTakenNotice: "會議時段 12/16（三）14:00–15:00 與行事曆上的「客戶拜訪」12/16（三）13:30–14:30 時間重疊",
		"會議時段已經開始或已過，無法建立會議。":    "會議時段已經開始或已過",
		"（系統通知）行事曆暫時無法寫入。請重新查詢。": "行事曆暫時無法寫入",
		"": "原定方案已無法執行",
	} {
		if got := noticeReason(in); got != want {
			t.Errorf("noticeReason(%q) = %q, want %q", in, got, want)
		}
	}
	notice, feedback := redraftRequest(systemNoticeRequest(takenNotice))
	if notice != takenNotice || feedback != "" {
		t.Errorf("redraftRequest = %q, %q", notice, feedback)
	}
}
