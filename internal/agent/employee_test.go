package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const (
	quoteContent = `{"customer_query":"大安科技","count":1,"total_amount":1260000}`
	slotsContent = `{"free_slots":[{"start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00"}]}`
)

// testTools returns two read-only tools and one mutating tool. The quote
// tool rejects a missing customer name with a ToolArgumentError.
func testTools() *fakeRegistry {
	readOnly := `{"type":"object","properties":{}}`
	return newFakeRegistry(
		fakeTool{
			spec: ports.ToolSpec{Name: ports.ToolCRMSearchQuotes, Description: "查報價", Parameters: json.RawMessage(readOnly)},
			run: func(in ports.ToolInput) (ports.ToolResult, error) {
				var a ports.QuoteSearchArgs
				if err := json.Unmarshal(in.Arguments, &a); err != nil || a.CustomerName == "" {
					return ports.ToolResult{}, ports.NewToolArgumentError(ports.ToolCRMSearchQuotes, "customer_name is required")
				}
				return ports.ToolResult{Content: json.RawMessage(quoteContent), Summary: "找到 1 筆報價"}, nil
			},
		},
		fakeTool{
			spec: ports.ToolSpec{Name: ports.ToolCalendarFindFreeSlots, Description: "查空檔", Parameters: json.RawMessage(readOnly)},
			run: func(ports.ToolInput) (ports.ToolResult, error) {
				return ports.ToolResult{Content: json.RawMessage(slotsContent), Summary: "找到 1 個空檔"}, nil
			},
		},
		fakeTool{
			spec: ports.ToolSpec{Name: ports.ToolCalendarCreateMeeting, Description: "建立會議", Parameters: json.RawMessage(readOnly), Mutating: true},
			run: func(ports.ToolInput) (ports.ToolResult, error) {
				return ports.ToolResult{}, errors.New("a mutating tool must never run while drafting")
			},
		},
	)
}

func assignee() domain.Employee { return team()[0] }

func draftInput() ports.DraftInput {
	return ports.DraftInput{
		Task: domain.Task{
			ID:              "task-1",
			Title:           "大安科技報價與檢討會",
			Instructions:    "整理大安科技上一季的報價重點，並約下週三下午開檢討會。",
			OriginalRequest: "請小明整理大安科技上一季的報價，下週三下午約他們開檢討會",
			AssignerID:      "emp-boss",
			AssigneeID:      "emp-xiaoming",
			Status:          domain.StatusInProgress,
		},
		Assigner: boss(),
		Assignee: assignee(),
		Now:      testNow,
	}
}

func newTestEmployee(t *testing.T, llm ports.LLMProvider, tools ports.ToolRegistry, maxSteps int) *Employee {
	t.Helper()
	e, err := NewEmployee(EmployeeConfig{LLM: llm, Tools: tools, Location: taipei, Logger: quietLogger(), MaxSteps: maxSteps})
	if err != nil {
		t.Fatalf("NewEmployee: %v", err)
	}
	return e
}

func quoteCall(id string) domain.ToolCall {
	return call(id, ports.ToolCRMSearchQuotes, ports.QuoteSearchArgs{CustomerName: "大安科技", Period: ports.PeriodLastQuarter})
}

func slotsCall(id string) domain.ToolCall {
	return call(id, ports.ToolCalendarFindFreeSlots, ports.FreeSlotsArgs{DateFrom: "2026-12-16", PartOfDay: ports.PartOfDayAfternoon})
}

func validSubmit(id string) domain.ToolCall {
	return call(id, ports.FuncSubmitDraft, ports.SubmitDraftArgs{
		Summary: "已整理大安科技上一季報價，並建議 12/16（三）14:00 開檢討會。",
		Sections: []domain.CardSection{
			{Title: " 報價重點 ", Items: []string{" Q-2026-0915｜NT$1,260,000｜議價中 ", "", "  "}},
			{Title: "空白區塊", Items: []string{" "}},
		},
		Meeting: &ports.MeetingArgs{Title: "大安科技檢討會", Start: "2026-12-16T06:00:00Z", End: "2026-12-16T07:00:00Z", Agenda: " 檢討報價 "},
		Notes:   "客戶要求付款條件延長。",
	})
}

func toolMessages(msgs []domain.ChatMessage) []domain.ChatMessage {
	var out []domain.ChatMessage
	for _, m := range msgs {
		if m.Role == domain.ChatRoleTool {
			out = append(out, m)
		}
	}
	return out
}

func toolError(t *testing.T, m domain.ChatMessage) string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal([]byte(m.Content), &body); err != nil || body["error"] == "" {
		t.Fatalf("tool message %q is not an {\"error\": ...} object", m.Content)
	}
	return body["error"]
}

func TestNewEmployeeValidation(t *testing.T) {
	llm, tools := newFakeLLM(), testTools()
	for name, cfg := range map[string]EmployeeConfig{
		"no llm":         {Tools: tools},
		"no tools":       {LLM: llm},
		"negative steps": {LLM: llm, Tools: tools, MaxSteps: -1},
	} {
		if _, err := NewEmployee(cfg); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	e, err := NewEmployee(EmployeeConfig{LLM: llm, Tools: tools})
	if err != nil || e.maxSteps != DefaultMaxSteps {
		t.Fatalf("defaults: %v, maxSteps %d", err, e.maxSteps)
	}
}

func TestDraftHappyPath(t *testing.T) {
	llm := newFakeLLM(
		toolCalls(quoteCall("c1"), slotsCall("c2")),
		toolCalls(validSubmit("c3")),
	)
	tools := testTools()
	out, err := newTestEmployee(t, llm, tools, 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}

	reqs := llm.calls()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want 2", len(reqs))
	}
	var offered []string
	for _, s := range reqs[0].Tools {
		offered = append(offered, s.Name)
	}
	if want := []string{ports.ToolCalendarFindFreeSlots, ports.ToolCRMSearchQuotes, ports.FuncSubmitDraft}; !slices.Equal(offered, want) {
		t.Fatalf("offered tools = %v, want %v", offered, want)
	}
	if reqs[0].ToolChoice != ports.ToolChoiceAuto {
		t.Errorf("tool choice = %q", reqs[0].ToolChoice)
	}

	// System prompt and brief.
	sys := reqs[0].Messages[0].Content
	if ts, ok := ports.ExtractTag(sys, ports.TagCurrentTime); !ok || ts != "2026-12-08T10:00:00+08:00" {
		t.Errorf("current_time = %q, %v", ts, ok)
	}
	raw, ok := ports.ExtractTag(sys, ports.TagAssignee)
	var entry ports.RosterEntry
	if !ok || json.Unmarshal([]byte(raw), &entry) != nil || entry.ID != "emp-xiaoming" || entry.Name != "王小明" || entry.Department != "業務部" {
		t.Errorf("assignee block = %q", raw)
	}
	for _, want := range []string{"王小明（業務專員，業務部）的專屬 AI 助理", "林志明（總經理）", "星期二", "下週為 12/14（一） 至 12/20（日）",
		ports.ToolCalendarFindFreeSlots, "submit_draft", "不可捏造"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt misses %q", want)
		}
	}
	brief := reqs[0].Messages[1]
	in := draftInput()
	for _, want := range []string{in.Task.Title, in.Task.Instructions, in.Task.OriginalRequest, "林志明"} {
		if brief.Role != domain.ChatRoleUser || !strings.Contains(brief.Content, want) {
			t.Errorf("brief misses %q:\n%s", want, brief.Content)
		}
	}

	// Transcript shape.
	tr := out.Transcript
	assertWellFormed(t, tr)
	roles := make([]domain.ChatRole, len(tr))
	for i, m := range tr {
		roles[i] = m.Role
	}
	wantRoles := []domain.ChatRole{domain.ChatRoleSystem, domain.ChatRoleUser, domain.ChatRoleAssistant,
		domain.ChatRoleTool, domain.ChatRoleTool, domain.ChatRoleAssistant, domain.ChatRoleTool}
	if !slices.Equal(roles, wantRoles) {
		t.Fatalf("roles = %v, want %v", roles, wantRoles)
	}
	if tr[3].Content != quoteContent || tr[4].Content != slotsContent {
		t.Errorf("tool results = %q, %q", tr[3].Content, tr[4].Content)
	}
	if tr[6].Content != `{"status":"submitted"}` {
		t.Errorf("submit ack = %q", tr[6].Content)
	}
	if len(reqs[1].Messages) != 5 {
		t.Errorf("second request carries %d messages, want 5", len(reqs[1].Messages))
	}

	// Trace and executions.
	if len(out.Trace) != 2 || out.Trace[0].Name != ports.ToolCRMSearchQuotes || out.Trace[0].Summary != "找到 1 筆報價" ||
		out.Trace[1].Name != ports.ToolCalendarFindFreeSlots || out.Trace[0].Arguments != quoteCall("x").Arguments || out.Trace[0].Error != "" {
		t.Errorf("trace = %+v", out.Trace)
	}
	execs := tools.executions()
	if len(execs) != 2 {
		t.Fatalf("executions = %+v", execs)
	}
	for _, ex := range execs {
		if ex.Name == ports.ToolCalendarCreateMeeting || ex.Input.Actor.ID != "emp-xiaoming" || ex.Input.TaskID != "task-1" || ex.Input.IdempotencyKey != "" {
			t.Errorf("execution = %+v", ex)
		}
	}

	// Draft.
	d := out.Draft
	if d.Summary == "" || d.Notes != "客戶要求付款條件延長。" {
		t.Errorf("draft = %+v", d)
	}
	if len(d.Sections) != 1 || d.Sections[0].Title != "報價重點" || !slices.Equal(d.Sections[0].Items, []string{"Q-2026-0915｜NT$1,260,000｜議價中"}) {
		t.Errorf("sections = %+v", d.Sections)
	}
	m := d.Meeting
	if m == nil || m.Start.Location() != taipei || m.Start.Hour() != 14 || m.End.Hour() != 15 ||
		!slices.Equal(m.Attendees, []string{"王小明"}) || m.Agenda != "檢討報價" {
		t.Fatalf("meeting = %+v", m)
	}
	if len(d.PlannedActions) != 1 {
		t.Fatalf("planned actions = %+v", d.PlannedActions)
	}
	pa := d.PlannedActions[0]
	if pa.Tool != ports.ToolCalendarCreateMeeting || pa.Description != "建立會議「大安科技檢討會」12/16（三）14:00–15:00" {
		t.Errorf("planned action = %+v", pa)
	}
	var round domain.MeetingProposal
	if err := json.Unmarshal(pa.Arguments, &round); err != nil {
		t.Fatalf("planned action arguments: %v", err)
	}
	if round.Title != m.Title || !round.Start.Equal(m.Start) || !round.End.Equal(m.End) || !slices.Equal(round.Attendees, m.Attendees) || round.Agenda != m.Agenda {
		t.Errorf("round trip = %+v, want %+v", round, *m)
	}
	if _, off := round.Start.Zone(); off != 8*3600 {
		t.Errorf("arguments carry offset %d, want +08:00", off)
	}
}

func TestDraftWithoutMeetingHasNoPlannedActions(t *testing.T) {
	llm := newFakeLLM(toolCalls(call("c1", ports.FuncSubmitDraft, ports.SubmitDraftArgs{Summary: "查無資料"})))
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if out.Draft.Meeting != nil || out.Draft.PlannedActions != nil || out.Draft.Sections != nil || len(out.Trace) != 0 {
		t.Errorf("draft = %+v", out.Draft)
	}
}

func TestDraftToolArgumentErrorIsFedBack(t *testing.T) {
	llm := newFakeLLM(
		toolCalls(call("c1", ports.ToolCRMSearchQuotes, `{}`)),
		toolCalls(quoteCall("c2")),
		toolCalls(call("c3", ports.FuncSubmitDraft, ports.SubmitDraftArgs{Summary: "完成"})),
	)
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	assertWellFormed(t, out.Transcript)
	tm := toolMessages(out.Transcript)
	if msg := toolError(t, tm[0]); !strings.Contains(msg, "customer_name is required") {
		t.Errorf("error = %q", msg)
	}
	if tm[1].Content != quoteContent {
		t.Errorf("corrected call result = %q", tm[1].Content)
	}
	if len(out.Trace) != 2 || out.Trace[0].Error == "" || out.Trace[1].Error != "" {
		t.Errorf("trace = %+v", out.Trace)
	}
	// The model saw the error before retrying.
	second := llm.calls()[1].Messages
	if last := second[len(second)-1]; last.Role != domain.ChatRoleTool || !strings.Contains(last.Content, "error") {
		t.Errorf("second request ends with %+v", last)
	}
}

func TestDraftUnknownAndMutatingToolsAreRefused(t *testing.T) {
	llm := newFakeLLM(
		toolCalls(
			call("c1", "web_search", `{"q":"大安科技"}`),
			call("c2", ports.ToolCalendarCreateMeeting, `{"title":"x"}`),
		),
		toolCalls(call("c3", ports.FuncSubmitDraft, ports.SubmitDraftArgs{Summary: "完成"})),
	)
	tools := testTools()
	out, err := newTestEmployee(t, llm, tools, 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	assertWellFormed(t, out.Transcript)
	tm := toolMessages(out.Transcript)
	if msg := toolError(t, tm[0]); !strings.Contains(msg, "web_search") {
		t.Errorf("unknown tool error = %q", msg)
	}
	if msg := toolError(t, tm[1]); !strings.Contains(msg, "核准") {
		t.Errorf("mutating tool error = %q", msg)
	}
	if len(tools.executions()) != 0 || len(out.Trace) != 0 {
		t.Errorf("nothing may be executed: %+v / %+v", tools.executions(), out.Trace)
	}
}

func TestDraftSubmitWithOtherCallsIsRejected(t *testing.T) {
	llm := newFakeLLM(
		toolCalls(quoteCall("c1"), validSubmit("c2")),
		toolCalls(validSubmit("c3")),
	)
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	assertWellFormed(t, out.Transcript)
	tm := toolMessages(out.Transcript)
	if len(tm) != 3 {
		t.Fatalf("tool messages = %+v", tm)
	}
	if tm[0].Content != quoteContent {
		t.Errorf("tool in the mixed turn must still run: %q", tm[0].Content)
	}
	if msg := toolError(t, tm[1]); !strings.Contains(msg, "submit_draft") {
		t.Errorf("rejection = %q", msg)
	}
	if tm[2].ToolCallID != "c3" || tm[2].Content != `{"status":"submitted"}` {
		t.Errorf("final ack = %+v", tm[2])
	}
	if out.Draft.Meeting == nil {
		t.Error("draft from the accepted submit is missing its meeting")
	}
}

func TestDraftInvalidMeetingIsRejectedThenFixed(t *testing.T) {
	bad := func(id string, m ports.MeetingArgs) domain.ToolCall {
		return call(id, ports.FuncSubmitDraft, ports.SubmitDraftArgs{Summary: "完成", Meeting: &m})
	}
	cases := []struct {
		name string
		call domain.ToolCall
		want string
	}{
		{"not rfc3339", bad("b", ports.MeetingArgs{Title: "會議", Start: "2026-12-16 14:00", End: "2026-12-16T15:00:00+08:00"}), "meeting.start"},
		{"bad end", bad("b", ports.MeetingArgs{Title: "會議", Start: "2026-12-16T14:00:00+08:00", End: "下午三點"}), "meeting.end"},
		{"end before start", bad("b", ports.MeetingArgs{Title: "會議", Start: "2026-12-16T15:00:00+08:00", End: "2026-12-16T14:00:00+08:00"}), "晚於"},
		{"too long", bad("b", ports.MeetingArgs{Title: "會議", Start: "2026-12-16T09:00:00+08:00", End: "2026-12-16T17:30:00+08:00"}), "8 小時"},
		{"no title", bad("b", ports.MeetingArgs{Start: "2026-12-16T14:00:00+08:00", End: "2026-12-16T15:00:00+08:00"}), "meeting.title"},
		{"no summary", call("b", ports.FuncSubmitDraft, `{"summary":"  "}`), "summary"},
		{"malformed json", call("b", ports.FuncSubmitDraft, `{"summary":`), "JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			llm := newFakeLLM(toolCalls(tc.call), toolCalls(validSubmit("ok")))
			out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
			if err != nil {
				t.Fatalf("Draft: %v", err)
			}
			assertWellFormed(t, out.Transcript)
			tm := toolMessages(out.Transcript)
			if msg := toolError(t, tm[0]); !strings.Contains(msg, tc.want) {
				t.Errorf("error %q does not mention %q", msg, tc.want)
			}
			if out.Draft.Meeting == nil || out.Draft.Meeting.Start.Hour() != 14 {
				t.Errorf("meeting = %+v", out.Draft.Meeting)
			}
		})
	}
}

func TestDraftEightHourMeetingIsAccepted(t *testing.T) {
	llm := newFakeLLM(toolCalls(call("c1", ports.FuncSubmitDraft, ports.SubmitDraftArgs{
		Summary: "全天工作坊",
		Meeting: &ports.MeetingArgs{Title: "工作坊", Start: "2026-12-16T09:00:00+08:00", End: "2026-12-16T17:00:00+08:00", Attendees: []string{"王小明", " 陳小華 ", "王小明"}},
	})))
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if got := out.Draft.Meeting.Attendees; !slices.Equal(got, []string{"王小明", "陳小華"}) {
		t.Errorf("attendees = %v", got)
	}
}

func TestDraftNudgeThenSubmit(t *testing.T) {
	llm := newFakeLLM(
		reply("我查到了，大安科技上季有一筆報價。"),
		toolCalls(call("c1", ports.FuncSubmitDraft, ports.SubmitDraftArgs{Summary: "完成"})),
	)
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	assertWellFormed(t, out.Transcript)
	nudge := out.Transcript[3]
	if out.Transcript[2].Role != domain.ChatRoleAssistant || nudge.Role != domain.ChatRoleUser || !strings.Contains(nudge.Content, "submit_draft") {
		t.Errorf("transcript = %+v", out.Transcript)
	}
}

func TestDraftNeverSubmits(t *testing.T) {
	llm := newFakeLLM(reply("a"), reply("b"), reply("c"), reply("d"))
	_, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), draftInput())
	if !errors.Is(err, ErrNoSubmission) {
		t.Fatalf("err = %v, want ErrNoSubmission", err)
	}
	if n := len(llm.calls()); n != 3 {
		t.Errorf("model calls = %d, want 3 (two nudges)", n)
	}
}

func TestDraftStepLimit(t *testing.T) {
	script := make([]step, 0, 3)
	for range 3 {
		script = append(script, toolCalls(quoteCall("c")))
	}
	llm := newFakeLLM(script...)
	_, err := newTestEmployee(t, llm, testTools(), 3).Draft(context.Background(), draftInput())
	if !errors.Is(err, ErrStepLimit) {
		t.Fatalf("err = %v, want ErrStepLimit", err)
	}
	if n := len(llm.calls()); n != 3 {
		t.Errorf("model calls = %d, want 3", n)
	}
}

func TestDraftInfrastructureToolErrorAborts(t *testing.T) {
	boom := errors.New("crm database unreachable")
	tools := testTools()
	tools.tools[ports.ToolCRMSearchQuotes] = fakeTool{
		spec: tools.tools[ports.ToolCRMSearchQuotes].Spec(),
		run:  func(ports.ToolInput) (ports.ToolResult, error) { return ports.ToolResult{}, boom },
	}
	llm := newFakeLLM(toolCalls(quoteCall("c1")))
	out, err := newTestEmployee(t, llm, tools, 0).Draft(context.Background(), draftInput())
	if !errors.Is(err, boom) || out != nil {
		t.Fatalf("out = %v, err = %v; want wrapped %v", out, err, boom)
	}
	if n := len(llm.calls()); n != 1 {
		t.Errorf("model calls = %d, want 1", n)
	}
}

func TestDraftLLMErrorAborts(t *testing.T) {
	boom := errors.New("rate limited")
	_, err := newTestEmployee(t, newFakeLLM(failWith(boom)), testTools(), 0).Draft(context.Background(), draftInput())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want wrapped %v", err, boom)
	}
}

// storedTranscript is what a first run persisted, with an outdated time.
func storedTranscript() []domain.ChatMessage {
	return []domain.ChatMessage{
		{Role: domain.ChatRoleSystem, Content: "舊的系統訊息 " + ports.WrapTag(ports.TagCurrentTime, "2026-12-01T09:00:00+08:00")},
		{Role: domain.ChatRoleUser, Content: "舊的任務說明"},
		{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{slotsCall("old1")}},
		{Role: domain.ChatRoleTool, ToolCallID: "old1", Name: ports.ToolCalendarFindFreeSlots, Content: slotsContent},
		{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{validSubmit("old2")}},
		{Role: domain.ChatRoleTool, ToolCallID: "old2", Name: ports.FuncSubmitDraft, Content: `{"status":"submitted"}`},
	}
}

func TestRedraftContinuesStoredTranscript(t *testing.T) {
	in := draftInput()
	in.Task.Status = domain.StatusInProgress
	in.Task.Revision = 1
	in.Task.Transcript = storedTranscript()
	in.Task.Feedback = []domain.Feedback{{Revision: 1, Text: "改成下週四早上", At: testNow.Add(-time.Hour)}}
	in.Now = testNow.Add(2 * time.Hour)

	llm := newFakeLLM(
		toolCalls(slotsCall("n1")),
		toolCalls(call("n2", ports.FuncSubmitDraft, ports.SubmitDraftArgs{
			Summary: "改約 12/17（四）上午。",
			Meeting: &ports.MeetingArgs{Title: "大安科技檢討會", Start: "2026-12-17T10:00:00+08:00", End: "2026-12-17T11:00:00+08:00"},
		})),
	)
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), in)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	first := llm.calls()[0].Messages
	stored := storedTranscript()
	if len(first) != len(stored)+1 {
		t.Fatalf("first request has %d messages, want %d", len(first), len(stored)+1)
	}
	if ts, _ := ports.ExtractTag(first[0].Content, ports.TagCurrentTime); ts != "2026-12-08T12:00:00+08:00" {
		t.Errorf("system message not refreshed: current_time = %q", ts)
	}
	if strings.Contains(first[0].Content, "舊的系統訊息") {
		t.Error("stale system message kept")
	}
	for i := 1; i < len(stored); i++ {
		if first[i].Role != stored[i].Role || first[i].Content != stored[i].Content || first[i].ToolCallID != stored[i].ToolCallID {
			t.Errorf("message %d changed: %+v vs %+v", i, first[i], stored[i])
		}
	}
	fb := first[len(first)-1]
	if fb.Role != domain.ChatRoleUser || !strings.Contains(fb.Content, "改成下週四早上") || !strings.Contains(fb.Content, "submit_draft") {
		t.Errorf("feedback message = %+v", fb)
	}
	assertWellFormed(t, out.Transcript)
	if len(out.Transcript) != len(stored)+1+4 {
		t.Errorf("transcript length = %d", len(out.Transcript))
	}
	if got := out.Draft.Meeting.Start; got.Day() != 17 || got.Hour() != 10 {
		t.Errorf("meeting start = %v", got)
	}
	if in.Task.Transcript[0].Content != stored[0].Content {
		t.Error("Draft mutated the input transcript")
	}
}

func TestStoredTranscriptWithoutFeedbackStartsFresh(t *testing.T) {
	in := draftInput()
	in.Task.Transcript = storedTranscript()
	llm := newFakeLLM(toolCalls(call("c1", ports.FuncSubmitDraft, ports.SubmitDraftArgs{Summary: "完成"})))
	out, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), in)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	first := llm.calls()[0].Messages
	if len(first) != 2 || first[0].Role != domain.ChatRoleSystem || first[1].Role != domain.ChatRoleUser ||
		!strings.Contains(first[1].Content, in.Task.Instructions) {
		t.Fatalf("first request = %+v", first)
	}
	if len(out.Transcript) != 4 {
		t.Errorf("transcript length = %d, want 4", len(out.Transcript))
	}
}

func TestDraftContextCancellation(t *testing.T) {
	t.Run("before the first step", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		llm := newFakeLLM()
		_, err := newTestEmployee(t, llm, testTools(), 0).Draft(ctx, draftInput())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(llm.calls()) != 0 {
			t.Error("model must not be called with a cancelled context")
		}
	})
	t.Run("between steps", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		llm := newFakeLLM(func(ports.ChatRequest) (*ports.ChatResponse, error) {
			cancel() // the caller gives up while the first turn is in flight
			return &ports.ChatResponse{Message: domain.ChatMessage{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{slotsCall("c1")}}}, nil
		})
		_, err := newTestEmployee(t, llm, testTools(), 0).Draft(ctx, draftInput())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if n := len(llm.calls()); n != 1 {
			t.Errorf("model calls = %d, want 1", n)
		}
	})
}

func TestDraftIsSafeForConcurrentUse(t *testing.T) {
	tools := testTools()
	e := newTestEmployee(t, &concurrentLLM{}, tools, 0)
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			_, err := e.Draft(context.Background(), draftInput())
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Errorf("Draft: %v", err)
		}
	}
}

// concurrentLLM answers based on the conversation alone, so many drafting
// runs can share it: look up quotes first, then submit.
type concurrentLLM struct{}

func (concurrentLLM) Chat(_ context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	last := req.Messages[len(req.Messages)-1]
	msg := domain.ChatMessage{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{quoteCall("q")}}
	if last.Role == domain.ChatRoleTool {
		msg.ToolCalls = []domain.ToolCall{validSubmit("s")}
	}
	return &ports.ChatResponse{Message: msg}, nil
}

func (concurrentLLM) Transcribe(context.Context, ports.TranscribeRequest) (string, error) {
	return "", errors.New("not supported")
}

func TestSubmitDraftSchemaIsPortable(t *testing.T) {
	spec := submitDraftSpec()
	assertPortableSchema(t, spec.Parameters, []string{"summary", "sections", "meeting", "notes"})
	if !strings.Contains(string(spec.Parameters), "RFC 3339") {
		t.Error("schema must explain the meeting time format")
	}
}

func TestNormalizeSectionsCaps(t *testing.T) {
	var in []domain.CardSection
	for range 8 {
		items := make([]string, 10)
		for j := range items {
			items[j] = "點"
		}
		in = append(in, domain.CardSection{Title: "區塊", Items: items})
	}
	out := normalizeSections(in)
	if len(out) != maxSections {
		t.Fatalf("sections = %d, want %d", len(out), maxSections)
	}
	for _, s := range out {
		if len(s.Items) != maxSectionItems {
			t.Errorf("items = %d, want %d", len(s.Items), maxSectionItems)
		}
	}
}
