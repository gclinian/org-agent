package mockllm

import (
	"context"
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// twoMeilingRoster has two colleagues known as 美玲.
var twoMeilingRoster = []ports.RosterEntry{
	{ID: "emp-xm", Name: "王小明", Aliases: []string{"小明", "Ming"}},
	{ID: "emp-zml", Name: "張美玲", Aliases: []string{"美玲"}, Title: "會計"},
	{ID: "emp-lml", Name: "李美玲", Aliases: []string{"美玲"}, Title: "助理"},
}

// supervisorChat builds a supervisor request whose messages are the system
// prompt followed by turns, alternating user and assistant and ending with
// the current user message, as the supervisor agent sends them.
func supervisorChat(t *testing.T, roster []ports.RosterEntry, turns ...string) ports.ChatRequest {
	t.Helper()
	system := ports.WrapTag(ports.TagCurrentTime, demoNowRFC3339) + "\n" + ports.WrapTag(ports.TagTeamRoster, mustJSON(t, roster))
	msgs := []domain.ChatMessage{{Role: domain.ChatRoleSystem, Content: system}}
	for i, turn := range turns {
		role := domain.ChatRoleUser
		if (len(turns)-1-i)%2 == 1 {
			role = domain.ChatRoleAssistant
		}
		msgs = append(msgs, domain.ChatMessage{Role: role, Content: turn})
	}
	return ports.ChatRequest{Messages: msgs, Tools: specs(ports.FuncDispatchTask)}
}

func superviseTurns(t *testing.T, roster []ports.RosterEntry, turns ...string) (*ports.ChatResponse, []ports.DispatchTaskArgs) {
	t.Helper()
	resp, err := quietBrain().Chat(context.Background(), supervisorChat(t, roster, turns...))
	if err != nil {
		t.Fatal(err)
	}
	return resp, dispatches(t, resp)
}

func TestBrainSupervisorSplitsInstructionsPerAssignee(t *testing.T) {
	text := "叫小明查大安科技上季報價，再叫美華約宏遠電子下週二下午開會。"
	_, got := superviseTurns(t, demoRoster, text)
	if len(got) != 2 {
		t.Fatalf("dispatches = %+v", got)
	}
	xm, mh := got[0], got[1]
	if xm.AssigneeID != "emp-xm" || xm.Instructions != "叫小明查大安科技上季報價" || xm.Title != "大安科技報價查詢" {
		t.Errorf("小明's dispatch = %+v", xm)
	}
	if mh.AssigneeID != "emp-mh" || mh.Instructions != "再叫美華約宏遠電子下週二下午開會。" || mh.Title != "約宏遠電子下週二下午開會" {
		t.Errorf("美華's dispatch = %+v", mh)
	}
	if strings.Contains(mh.Instructions, "大安") || strings.Contains(xm.Instructions, "宏遠") {
		t.Error("an assignee received a colleague's part of the request")
	}
}

func TestFindMentionsLatinAliasWholeWord(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{"請Ming查報價", true},
		{"Ming, 幫我查一下", true},
		{"叫 ming 處理", true},
		{"請 Mingda 公司的窗口回電", false},
		{"Timing 要抓準", false},
		{"明天要跟 Mings 開會", false},
	}
	for _, tc := range tests {
		got := findMentions(tc.text, twoMeilingRoster)
		if found := len(got) == 1 && got[0].entry.ID == "emp-xm"; found != tc.want {
			t.Errorf("findMentions(%q) = %+v, want match %v", tc.text, got, tc.want)
		}
	}
}

func TestBrainSupervisorAmbiguousNameIsLeftToTheAgent(t *testing.T) {
	_, got := superviseTurns(t, twoMeilingRoster, "叫美玲查大安科技上季報價")
	if len(got) != 1 || got[0].AssigneeID != "" || got[0].AssigneeName != "美玲" {
		t.Fatalf("dispatches = %+v, want one by name without an ID so the agent asks", got)
	}
}

// question is the supervisor agent's disambiguation reply.
const question = "「美玲」符合不只一位同仁（張美玲（會計）、李美玲（助理）），請問是要交給哪一位？\n目前可以交辦的對象：王小明、張美玲（會計）、李美玲（助理）。"

func TestBrainSupervisorClarificationRoundTrip(t *testing.T) {
	for answer, wantID := range map[string]string{"張美玲": "emp-zml", "是李美玲喔，謝謝！": "emp-lml"} {
		_, got := superviseTurns(t, twoMeilingRoster, "叫美玲查大安科技上季報價", question, answer)
		if len(got) != 1 {
			t.Fatalf("answer %q: dispatches = %+v", answer, got)
		}
		d := got[0]
		if d.AssigneeID != wantID || d.Instructions != "叫美玲查大安科技上季報價" || d.Title != "大安科技報價查詢" {
			t.Errorf("answer %q: dispatch = %+v", answer, d)
		}
	}
}

func TestBrainSupervisorClarificationOnlyReplansTheOpenPart(t *testing.T) {
	original := "叫小明查大安科技上季報價，再叫美玲約宏遠電子下週二開會"
	reply := "收到！\n・已交辦給王小明的助理處理：#7F3A2B\n助理整理好後會先請承辦人確認，確認後再向您回報結果。\n\n" + question
	_, got := superviseTurns(t, twoMeilingRoster, original, reply, "張美玲")
	if len(got) != 1 || got[0].AssigneeID != "emp-zml" || got[0].Instructions != "再叫美玲約宏遠電子下週二開會" {
		t.Fatalf("dispatches = %+v, want only 張美玲's part", got)
	}
}

func TestBrainSupervisorHistoryWithoutQuestionChangesNothing(t *testing.T) {
	ack := "收到！\n・已交辦給王小明的助理處理：#7F3A2B\n助理整理好後會先請承辦人確認，確認後再向您回報結果。"

	// An earlier, acknowledged request is never dispatched again.
	_, got := superviseTurns(t, demoRoster, DemoTranscript, ack, "小明")
	for _, d := range got {
		if strings.Contains(d.Instructions, "大安科技") {
			t.Errorf("the acknowledged request was dispatched again: %+v", d)
		}
	}

	// A new request after history is planned on its own.
	_, got = superviseTurns(t, demoRoster, DemoTranscript, ack, "請美華整理年終客戶名單")
	if len(got) != 1 || got[0].AssigneeID != "emp-mh" || got[0].Instructions != "請美華整理年終客戶名單" {
		t.Errorf("dispatches = %+v", got)
	}

	// A full new request answers no question even when one is pending.
	_, got = superviseTurns(t, twoMeilingRoster, "叫美玲查大安科技上季報價", question, "算了，請小明約宏遠電子開會")
	if len(got) != 1 || got[0].AssigneeID != "emp-xm" || strings.Contains(got[0].Instructions, "大安") {
		t.Errorf("dispatches = %+v", got)
	}

	// An answer naming nobody does not dispatch the original request.
	resp, got := superviseTurns(t, twoMeilingRoster, "叫美玲查大安科技上季報價", question, "先不用了")
	if len(got) != 0 || resp.Message.Content == "" {
		t.Errorf("dispatches = %+v reply = %q", got, resp.Message.Content)
	}

	// The same holds for the current message without any history.
	_, alone := superviseTurns(t, demoRoster, "請美華整理年終客戶名單")
	if len(alone) != 1 || alone[0] != (ports.DispatchTaskArgs{AssigneeID: "emp-mh", AssigneeName: "美華", Title: alone[0].Title, Instructions: "請美華整理年終客戶名單"}) {
		t.Errorf("dispatch without history = %+v", alone)
	}
}

// agentBrief is the task brief the employee agent writes (see
// internal/agent taskBriefMessage).
func agentBrief(title, instructions, original string) string {
	return "你收到一項新任務，請完成後用 submit_draft 提交草稿。\n\n任務標題：" + title +
		"\n交辦主管：林志豪（總經理）\n工作說明：\n" + instructions + "\n\n主管原話：「" + original + "」"
}

func TestBrainEmployeeWorksOnItsOwnPart(t *testing.T) {
	original := "叫小明查大安科技上季報價，再叫美華約宏遠電子下週二下午開會"
	conv := newEmployeeConvo(t, agentBrief("約宏遠電子下週二下午開會", "再叫美華約宏遠電子下週二下午開會", original))
	calls := callsByName(t, conv.step(quietBrain()))
	if _, ok := calls[ports.ToolCRMSearchQuotes]; ok || len(calls) != 1 {
		t.Fatalf("calls = %v, want only the calendar (the quotation is 小明's part)", calls)
	}
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-15", DateTo: "2026-12-15", PartOfDay: ports.PartOfDayAfternoon, DurationMinutes: 60}
	if s := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); s != want {
		t.Errorf("slot args = %+v, want %+v", s, want)
	}
	if got := taskInstructions("任務：x\n交辦內容：y"); got != "任務：x\n交辦內容：y" {
		t.Errorf("a brief without 工作說明 must be used whole, got %q", got)
	}
}

func TestBrainEmployeePastMeetingDate(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, "請小明查大安科技上季報價，並約上週三下午跟他們開檢討會")
	calls := callsByName(t, conv.step(b))
	if _, ok := calls[ports.ToolCalendarFindFreeSlots]; ok || len(calls) != 1 {
		t.Fatalf("calls = %v, want the quotation search only", calls)
	}
	conv.answer(map[string]any{ports.ToolCRMSearchQuotes: demoQuoteResult})
	draft := submitted(t, conv.step(b))
	if draft.Meeting != nil {
		t.Fatalf("a meeting on a past day was proposed: %+v", draft.Meeting)
	}
	if !strings.Contains(draft.Notes, "12/2（三）") || !strings.Contains(draft.Notes, "已經過去") ||
		!strings.Contains(draft.Summary, "暫未安排會議") {
		t.Errorf("summary = %q notes = %q", draft.Summary, draft.Notes)
	}

	// Meeting only, yesterday: no tool to run, submit straight away.
	conv = newEmployeeConvo(t, "請小明約大安科技昨天下午開會")
	draft = submitted(t, conv.step(b))
	if draft.Meeting != nil || !strings.Contains(draft.Notes, "12/7（一）") {
		t.Errorf("draft = %+v", draft)
	}
}

func TestBrainEmployeePastDateInFeedback(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0), slotAt(16, 15, 0)),
	})
	conv.step(b)
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	conv.user("改成昨天下午3點")

	draft := submitted(t, conv.step(b)) // no calendar query for a past day
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-16T14:00:00+08:00" {
		t.Errorf("meeting = %+v, want the previous proposal kept", draft.Meeting)
	}
	if !strings.Contains(draft.Notes, "已經過去") {
		t.Errorf("notes = %q", draft.Notes)
	}
}
