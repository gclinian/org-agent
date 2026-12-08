package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCardActionRoundTrip(t *testing.T) {
	in := CardAction{Type: ActionReject, TaskID: NewID(), Revision: 3, Label: "退回修改", Comment: "x"}
	enc := in.Encode()
	if len(enc) > 300 {
		t.Fatalf("encoded action is %d chars; LINE postback data allows 300", len(enc))
	}
	out, err := ParseCardAction(enc)
	if err != nil {
		t.Fatalf("ParseCardAction: %v", err)
	}
	if out.Type != in.Type || out.TaskID != in.TaskID || out.Revision != in.Revision {
		t.Fatalf("round trip mismatch: %+v vs %+v", out, in)
	}
	if out.Label != "" || out.Comment != "" {
		t.Fatalf("label/comment must not be encoded: %+v", out)
	}
}

func TestParseCardActionRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "hello", "v=2&a=approve&t=x&r=1", "v=1&a=delete&t=x&r=1", "v=1&a=approve&r=1", "v=1&a=approve&t=x&r=abc", "v=1&a=approve&t=x&r=-1"} {
		if _, err := ParseCardAction(s); !errors.Is(err, ErrInvalidAction) {
			t.Errorf("ParseCardAction(%q) = %v, want ErrInvalidAction", s, err)
		}
	}
}

func TestStateMachine(t *testing.T) {
	happy := []TaskStatus{StatusDispatched, StatusInProgress, StatusWaitingApproval, StatusRevisionRequested,
		StatusRevising, StatusInProgress, StatusWaitingApproval, StatusApproved, StatusCompleted}
	for i := 0; i+1 < len(happy); i++ {
		if !CanTransition(happy[i], happy[i+1]) {
			t.Errorf("%s → %s should be allowed", happy[i], happy[i+1])
		}
	}
	forbidden := [][2]TaskStatus{
		{StatusCompleted, StatusApproved}, {StatusCompleted, StatusFailed}, {StatusFailed, StatusDispatched},
		{StatusDispatched, StatusWaitingApproval}, {StatusDispatched, StatusCompleted},
		{StatusWaitingApproval, StatusCompleted}, {StatusApproved, StatusWaitingApproval},
		{StatusRevisionRequested, StatusApproved},
	}
	for _, f := range forbidden {
		if CanTransition(f[0], f[1]) {
			t.Errorf("%s → %s must be forbidden", f[0], f[1])
		}
	}
	for _, s := range []TaskStatus{StatusDispatched, StatusInProgress, StatusWaitingApproval, StatusRevisionRequested, StatusRevising, StatusApproved} {
		if !CanTransition(s, StatusFailed) {
			t.Errorf("%s → FAILED should be allowed", s)
		}
		if s.Terminal() || !s.Valid() {
			t.Errorf("%s: Terminal=%v Valid=%v", s, s.Terminal(), s.Valid())
		}
	}
	if !StatusCompleted.Terminal() || !StatusFailed.Terminal() || TaskStatus("NOPE").Valid() {
		t.Error("terminal/valid classification is wrong")
	}
}

func TestQueueStatus(t *testing.T) {
	if got := (&Task{}).QueueStatus(); got != StatusDispatched {
		t.Errorf("fresh task: %s", got)
	}
	redo := &Task{Revision: 1, Feedback: []Feedback{{Revision: 1, Text: "改成下週四早上"}}}
	if got := redo.QueueStatus(); got != StatusRevising {
		t.Errorf("task with feedback: %s", got)
	}
}

func TestEmployeeMatchesName(t *testing.T) {
	e := Employee{Name: "王小明", Aliases: []string{"小明", "Ming"}}
	for _, q := range []string{"王小明", "小明", "ming", " 小明 ", "王小明經理", "叫小明"} {
		if !e.MatchesName(q) {
			t.Errorf("%q should match", q)
		}
	}
	for _, q := range []string{"", "小華", "王", "明"} {
		if e.MatchesName(q) {
			t.Errorf("%q should not match", q)
		}
	}
}

func TestFormatting(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	start := time.Date(2026, 12, 16, 14, 0, 0, 0, loc)
	if got := FormatTimeRange(start, start.Add(time.Hour)); got != "12/16（三）14:00–15:00" {
		t.Errorf("FormatTimeRange = %q", got)
	}
	for in, want := range map[int64]string{0: "NT$0", 999: "NT$999", 1000: "NT$1,000", 1260000: "NT$1,260,000", -4500: "-NT$4,500"} {
		if got := FormatTWD(in); got != want {
			t.Errorf("FormatTWD(%d) = %q, want %q", in, got, want)
		}
	}
	a := TimeSlot{Start: start, End: start.Add(time.Hour)}
	if a.Overlaps(TimeSlot{Start: a.End, End: a.End.Add(time.Hour)}) {
		t.Error("touching slots must not overlap")
	}
	if !a.Overlaps(TimeSlot{Start: start.Add(30 * time.Minute), End: start.Add(2 * time.Hour)}) {
		t.Error("intersecting slots must overlap")
	}
}

func TestPlainTextRenderings(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	id := "7f3a2b00-0000-4000-8000-000000000000"
	meeting := &MeetingProposal{Title: "大安科技檢討會", Start: time.Date(2026, 12, 16, 14, 0, 0, 0, loc),
		End: time.Date(2026, 12, 16, 15, 0, 0, 0, loc), Attendees: []string{"王小明", "陳經理"}}
	card := ApprovalCard{TaskID: id, Revision: 2, Title: "大安科技報價與檢討會", Assigner: "林總", Assignee: "王小明",
		Summary: "已查到上季報價", Sections: []CardSection{{Title: "報價重點", Items: []string{"Q-1 NT$1,260,000"}}},
		Meeting: meeting, RevisionNote: "改成下週四早上",
		Actions: []CardAction{{Type: ActionApprove, Label: LabelApprove}, {Type: ActionReject, Label: LabelReject}}}
	msg := CardMessage(card).WithReplyToken("tok")
	text := msg.PlainText()
	for _, want := range []string{"#7F3A2B", "第 2 版", "交辦主管：林總", "報價重點", "12/16（三）14:00–15:00", LabelApprove, LabelReject, "改成下週四早上"} {
		if !strings.Contains(text, want) {
			t.Errorf("card text misses %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "依回饋修改：改成下週四早上") {
		t.Errorf("card text does not present the note as feedback:\n%s", text)
	}
	notice := card
	notice.RevisionNote, notice.RevisionNoteFromSystem = "原時段已被占用", true
	if got := notice.PlainText(); !strings.Contains(got, "系統通知：原時段已被占用") || strings.Contains(got, "依回饋修改") {
		t.Errorf("card text presents a system notice as feedback:\n%s", got)
	}
	if msg.ReplyToken != "tok" || msg.Kind != MessageApprovalCard {
		t.Errorf("unexpected message: %+v", msg)
	}
	if _, ok := card.Action(ActionReject); !ok {
		t.Error("card.Action(reject) not found")
	}
	rep := ReportMessage(TaskReport{TaskID: id, Title: "大安科技報價與檢討會", Status: StatusCompleted, Assignee: "王小明",
		Summary: "完成", Meeting: meeting, Outcomes: []string{"已建立會議"}}).PlainText()
	for _, want := range []string{"【結案回報】", "已結案", "已排定會議", "已建立會議"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report text misses %q:\n%s", want, rep)
		}
	}
	if got := TextMessage("hi").PlainText(); got != "hi" {
		t.Errorf("text message: %q", got)
	}
}

func TestCardActionCaptionFallsBackToDefaults(t *testing.T) {
	if got := (CardAction{Type: ActionApprove}).Caption(); got != LabelApprove {
		t.Errorf("approve caption = %q", got)
	}
	if got := (CardAction{Type: ActionReject}).Caption(); got != LabelReject {
		t.Errorf("reject caption = %q", got)
	}
	if got := (CardAction{Type: ActionApprove, Label: "同意"}).Caption(); got != "同意" {
		t.Errorf("explicit label = %q", got)
	}
	card := ApprovalCard{Title: "t", Actions: []CardAction{{Type: ActionApprove}, {Type: ActionReject}}}
	if text := card.PlainText(); !strings.Contains(text, "［"+LabelApprove+"］") || !strings.Contains(text, "［"+LabelReject+"］") {
		t.Errorf("plain text must never show empty button captions:\n%s", text)
	}
}

func TestApprovedMayFallBackToRevising(t *testing.T) {
	if !CanTransition(StatusApproved, StatusRevising) {
		t.Error("APPROVED -> REVISING must be allowed: an approved action that can no longer run is redrafted")
	}
	if CanTransition(StatusCompleted, StatusRevising) || CanTransition(StatusApproved, StatusWaitingApproval) {
		t.Error("unexpected edges out of APPROVED / COMPLETED")
	}
}

func TestCardAndReportShowNotesAndAlternatives(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	slot := func(day, hour int) TimeSlot {
		return TimeSlot{Start: time.Date(2026, 12, day, hour, 0, 0, 0, loc), End: time.Date(2026, 12, day, hour+1, 0, 0, 0, loc)}
	}
	card := ApprovalCard{
		TaskID: "70c252c8-09a8-493b-ad4a-00a2c28e2ac8", Revision: 1, Title: "報價檢討", Assigner: "林志豪 總經理",
		Summary:          "建議下週三開會",
		Meeting:          &MeetingProposal{Title: "檢討會", Start: slot(16, 13).Start, End: slot(16, 13).End},
		AlternativeSlots: []TimeSlot{slot(16, 14), slot(17, 10)},
		Notes:            "指定的 15:00 沒有空檔，改提 13:00。",
	}
	text := card.PlainText()
	for _, want := range []string{"其他可行時段：", "・12/16（三）14:00–15:00", "・12/17（四）10:00–11:00", "備註：指定的 15:00 沒有空檔，改提 13:00。"} {
		if !strings.Contains(text, want) {
			t.Errorf("card text lacks %q:\n%s", want, text)
		}
	}
	if strings.Index(text, "建議會議時段") > strings.Index(text, "其他可行時段") {
		t.Errorf("alternatives must follow the proposed slot:\n%s", text)
	}

	report := TaskReport{TaskID: card.TaskID, Title: card.Title, Status: StatusCompleted, Assignee: "王小明", Notes: "聯絡窗口休假到 12/14。"}
	if got := report.PlainText(); !strings.Contains(got, "備註：聯絡窗口休假到 12/14。") {
		t.Errorf("report text lacks the notes:\n%s", got)
	}

	msg := CardMessage(card).WithIdempotencyKey("task:card:r1")
	if msg.IdempotencyKey != "task:card:r1" || msg.Card == nil {
		t.Errorf("WithIdempotencyKey: %+v", msg)
	}
}

func TestCleanText(t *testing.T) {
	cases := map[string]string{
		"":                "",
		"改成下週四早上":         "改成下週四早上",
		"請小明\x00準備報價":     "請小明準備報價",
		"第一行\n第二行\t結尾":    "第一行\n第二行\t結尾",
		"bad\xff\xfeutf8": "badutf8",
		"\x00\x00":        "",
		"emoji 👍 stays":   "emoji 👍 stays",
	}
	for in, want := range cases {
		if got := CleanText(in); got != want {
			t.Errorf("CleanText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIncomingEventSanitized(t *testing.T) {
	action := &CardAction{Type: ActionReject, TaskID: "t1", Revision: 1, Comment: "改\x00期"}
	ev := IncomingEvent{ID: "e1", Kind: EventAction, Text: "a\x00b", Notice: "n\x00", Action: action}
	got := ev.Sanitized()
	if got.Text != "ab" || got.Notice != "n" || got.Action.Comment != "改期" {
		t.Fatalf("Sanitized() = %+v (action %+v)", got, got.Action)
	}
	if action.Comment != "改\x00期" || ev.Text != "a\x00b" {
		t.Fatalf("Sanitized modified its receiver: %+v / %+v", ev, action)
	}
	if got.ID != "e1" || got.Kind != EventAction || got.Action.TaskID != "t1" {
		t.Fatalf("Sanitized changed unrelated fields: %+v", got)
	}
}

func TestFeedbackSource(t *testing.T) {
	if (Feedback{Text: "改成下週四"}).FromSystem() {
		t.Fatal("feedback without a source must read as the assignee's")
	}
	if !(Feedback{Text: "時段已被占用", Source: FeedbackFromSystem}).FromSystem() {
		t.Fatal("system feedback not recognised")
	}
}

func TestIsCourtesy(t *testing.T) {
	for _, text := range []string{
		"好的", "好", "OK", "ok 收到", "收到！", "好，謝謝", "了解👍", "謝謝你，辛苦了～", "嗯嗯", "Thanks!", "您好", "好的好的。", "👍️",
		// With a sentence-final particle, a form of address or full-width letters.
		"收到了", "明白了", "了解了", "好了", "好啦", "好唷", "好吧", "對啊", "OK了", "OK 喔！", "ＯＫ", "ｏｋ　收到", "好啦謝謝",
		"感恩", "感謝您", "謝謝老闆", "老闆好", "可以", "可以了", "👌", "👍🏻",
		"好，我知道了", "懂了", "知道", "已收到", "好欸", "好捏", "好的呢", "好噠", "OK的", "謝囉", "謝謝大家", "辛苦大家了",
		"謝謝經理", "好的經理", "沒事", "Got it", "noted", "各位辛苦了",
	} {
		if !IsCourtesy(text) {
			t.Errorf("IsCourtesy(%q) = false, want true", text)
		}
	}
	for _, text := range []string{
		"", "   ", "改成下週四早上", "好，改成週四早上", "OK，但請加上宏遠電子", "不好", "好像不太對", "謝謝，另外也查一下上季的報價",
		"對方說要改期", "收到報價了嗎", "！！", "？",
		// A particle or a form of address alone, and anything with content.
		"了", "啦", "老闆", "不用了", "不可以", "可以改成週四嗎", "好了，改成週四", "好啦，取消吧", "老闆說要改期", "book", "this",
		"OK 週四", "對，週四", "好，就這樣",
		"不知道", "你知道嗎", "我不懂", "的", "經理", "大家", "經理說可以改期", "沒事了，改成週四", "通知大家改期", "noted, move it to Thursday",
		"不好", "不對", "還好", "好像可以", "可以嗎", "好不好", "好嗎", "收到報價", "明白人",
	} {
		if IsCourtesy(text) {
			t.Errorf("IsCourtesy(%q) = true, want false", text)
		}
	}
}

func TestReportShowsWhyDraftsWereRedone(t *testing.T) {
	r := TaskReport{
		TaskID: "task-1", Title: "大安科技報價檢討", Status: StatusCompleted, Assignee: "王小明",
		Summary: "已查到報價並排定會議。",
		Changes: []ReportChange{
			{Revision: 1, Note: "改成下週四早上"},
			{Revision: 2, Note: "核准後執行時發現原方案無法執行：時段已被佔用。", FromSystem: true},
		},
		Notes: "下週四上午已無空檔。",
	}
	text := r.PlainText()
	for _, want := range []string{
		"修改紀錄：\n・第 1 版經承辦人退回：改成下週四早上\n・第 2 版（系統通知）：核准後執行時發現原方案無法執行：時段已被佔用。\n備註：",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report text lacks %q:\n%s", want, text)
		}
	}
	r.Changes = nil
	if strings.Contains(r.PlainText(), ReportChangesHeading) {
		t.Errorf("report without changes shows the change log:\n%s", r.PlainText())
	}
}
