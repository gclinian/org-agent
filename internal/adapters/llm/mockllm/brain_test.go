package mockllm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const demoNowRFC3339 = "2026-12-08T10:00:00+08:00"

func quietBrain(opts ...Option) *Brain {
	return NewBrain(append([]Option{WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))}, opts...)...)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func specs(names ...string) []ports.ToolSpec {
	out := make([]ports.ToolSpec, 0, len(names))
	for _, n := range names {
		out = append(out, ports.ToolSpec{Name: n, Parameters: json.RawMessage(`{"type":"object"}`)})
	}
	return out
}

var demoRoster = []ports.RosterEntry{
	{ID: "emp-xm", Name: "王小明", Aliases: []string{"小明"}, Title: "業務專員"},
	{ID: "emp-mh", Name: "李美華", Aliases: []string{"美華"}, Title: "業務助理"},
}

func supervisorRequest(t *testing.T, text string, recent []ports.TaskBrief) ports.ChatRequest {
	t.Helper()
	system := "你是主管的助理。\n" +
		ports.WrapTag(ports.TagCurrentTime, demoNowRFC3339) + "\n" +
		ports.WrapTag(ports.TagTeamRoster, mustJSON(t, demoRoster))
	if recent != nil {
		system += "\n" + ports.WrapTag(ports.TagRecentTasks, mustJSON(t, recent))
	}
	return ports.ChatRequest{
		Messages: []domain.ChatMessage{
			{Role: domain.ChatRoleSystem, Content: system},
			{Role: domain.ChatRoleUser, Content: text},
		},
		Tools: specs(ports.FuncDispatchTask),
	}
}

func dispatches(t *testing.T, resp *ports.ChatResponse) []ports.DispatchTaskArgs {
	t.Helper()
	var out []ports.DispatchTaskArgs
	for _, c := range resp.Message.ToolCalls {
		if c.Name != ports.FuncDispatchTask {
			t.Fatalf("unexpected tool call %q", c.Name)
		}
		var a ports.DispatchTaskArgs
		if err := json.Unmarshal([]byte(c.Arguments), &a); err != nil {
			t.Fatalf("decode dispatch args: %v", err)
		}
		out = append(out, a)
	}
	return out
}

func TestBrainSupervisorDispatchesDemo(t *testing.T) {
	resp, err := quietBrain().Chat(context.Background(), supervisorRequest(t, DemoTranscript, nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != "tool_calls" || resp.Model != BrainModel || resp.Message.Role != domain.ChatRoleAssistant {
		t.Errorf("response meta = %q %q %q", resp.FinishReason, resp.Model, resp.Message.Role)
	}
	got := dispatches(t, resp)
	if len(got) != 1 {
		t.Fatalf("got %d dispatches, want 1: %+v", len(got), got)
	}
	want := ports.DispatchTaskArgs{
		AssigneeID:   "emp-xm",
		AssigneeName: "小明",
		Title:        "大安科技報價查詢與檢討會安排",
		Instructions: DemoTranscript,
	}
	if got[0] != want {
		t.Errorf("dispatch = %+v, want %+v", got[0], want)
	}
	if id := resp.Message.ToolCalls[0].ID; id != "call_mock_1" {
		t.Errorf("tool call ID = %q", id)
	}
}

func TestBrainSupervisorMultipleAssignees(t *testing.T) {
	text := "請美華和王小明一起整理年終客戶名單"
	resp, err := quietBrain().Chat(context.Background(), supervisorRequest(t, text, nil))
	if err != nil {
		t.Fatal(err)
	}
	got := dispatches(t, resp)
	if len(got) != 2 {
		t.Fatalf("got %d dispatches, want 2", len(got))
	}
	if got[0].AssigneeID != "emp-mh" || got[0].AssigneeName != "美華" ||
		got[1].AssigneeID != "emp-xm" || got[1].AssigneeName != "王小明" {
		t.Errorf("dispatches = %+v", got)
	}
	for _, d := range got {
		if d.Instructions != text {
			t.Errorf("instructions = %q, want verbatim", d.Instructions)
		}
		if d.Title == "" || len([]rune(d.Title)) > maxTitleRunes+1 {
			t.Errorf("title = %q", d.Title)
		}
	}
	ids := map[string]bool{}
	for _, c := range resp.Message.ToolCalls {
		if ids[c.ID] {
			t.Errorf("duplicate tool call ID %q", c.ID)
		}
		ids[c.ID] = true
	}
}

func TestBrainSupervisorLongerNameWins(t *testing.T) {
	roster := []ports.RosterEntry{{ID: "a", Name: "小明"}, {ID: "b", Name: "王小明"}}
	got := findMentions("請王小明處理", roster)
	if len(got) != 1 || got[0].entry.ID != "b" || got[0].said != "王小明" {
		t.Errorf("mentions = %+v", got)
	}
}

func TestDeriveTitle(t *testing.T) {
	ms := findMentions("請小明幫忙整理下週的出貨排程與庫存盤點結果給我看，越快越好", demoRoster)
	if got := deriveTitle("請小明幫忙整理下週的出貨排程與庫存盤點結果給我看，越快越好", ms); got != "整理下週的出貨排程與庫存盤點結果給我看" {
		t.Errorf("title = %q", got)
	}
	long := "叫小明" + strings.Repeat("整理資料", 10)
	if got := deriveTitle(long, findMentions(long, demoRoster)); len([]rune(got)) != maxTitleRunes+1 || !strings.HasSuffix(got, "…") {
		t.Errorf("long title = %q", got)
	}
	if got := deriveTitle("請小明查一下大安科技的報價", nil); got != "大安科技報價查詢" {
		t.Errorf("quote title = %q", got)
	}
}

func TestBrainSupervisorNobodyMentioned(t *testing.T) {
	resp, err := quietBrain().Chat(context.Background(), supervisorRequest(t, "幫我查一下大安科技的報價", nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 0 || resp.FinishReason != "stop" {
		t.Fatalf("unexpected tool calls: %+v", resp.Message.ToolCalls)
	}
	c := resp.Message.Content
	if !strings.Contains(c, "無法判斷") || !strings.Contains(c, "王小明") || !strings.Contains(c, "李美華") {
		t.Errorf("reply = %q", c)
	}
}

func TestBrainSupervisorProgressQuestion(t *testing.T) {
	recent := []ports.TaskBrief{
		{ID: "7f3a2b11-0000-4000-8000-000000000000", ShortID: "7F3A2B", Title: "大安科技報價查詢與檢討會安排", Assignee: "王小明", Status: string(domain.StatusWaitingApproval), StatusLabel: "待承辦人審批"},
		{ID: "abcdef12-0000-4000-8000-000000000000", Title: "年終客戶名單", Assignee: "李美華", Status: string(domain.StatusCompleted)},
	}
	b := quietBrain()

	resp, err := b.Chat(context.Background(), supervisorRequest(t, "目前進度如何？", recent))
	if err != nil {
		t.Fatal(err)
	}
	c := resp.Message.Content
	for _, want := range []string{"#7F3A2B", "大安科技報價查詢與檢討會安排", "待承辦人審批", "#ABCDEF", "已結案"} {
		if !strings.Contains(c, want) {
			t.Errorf("progress reply %q lacks %q", c, want)
		}
	}

	resp, err = b.Chat(context.Background(), supervisorRequest(t, "小明那邊處理得如何？", recent))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 0 {
		t.Fatal("a progress question about a member must not dispatch")
	}
	if c := resp.Message.Content; !strings.Contains(c, "7F3A2B") || strings.Contains(c, "年終") {
		t.Errorf("filtered progress reply = %q", c)
	}

	resp, err = b.Chat(context.Background(), supervisorRequest(t, "事情都怎麼樣了？", []ports.TaskBrief{}))
	if err != nil {
		t.Fatal(err)
	}
	if c := resp.Message.Content; !strings.Contains(c, "沒有") {
		t.Errorf("empty progress reply = %q", c)
	}
}

func TestBrainSupervisorBadRoster(t *testing.T) {
	req := supervisorRequest(t, DemoTranscript, nil)
	req.Messages[0].Content = ports.WrapTag(ports.TagTeamRoster, "{not json")
	if _, err := quietBrain().Chat(context.Background(), req); err == nil {
		t.Fatal("expected an error for a malformed roster")
	}
}

// ---- employee mode ---------------------------------------------------------

var taipei = time.FixedZone("Asia/Taipei", 8*3600)

type employeeConvo struct {
	t   *testing.T
	req ports.ChatRequest
}

func newEmployeeConvo(t *testing.T, brief string, tools ...string) *employeeConvo {
	t.Helper()
	assignee := ports.RosterEntry{ID: "emp-xm", Name: "王小明", Aliases: []string{"小明"}}
	system := "你是王小明的工作助理。\n" +
		ports.WrapTag(ports.TagCurrentTime, demoNowRFC3339) + "\n" +
		ports.WrapTag(ports.TagAssignee, mustJSON(t, assignee))
	if len(tools) == 0 {
		tools = []string{ports.ToolCRMSearchQuotes, ports.ToolCalendarFindFreeSlots, ports.FuncSubmitDraft}
	}
	return &employeeConvo{t: t, req: ports.ChatRequest{
		Messages: []domain.ChatMessage{
			{Role: domain.ChatRoleSystem, Content: system},
			{Role: domain.ChatRoleUser, Content: brief},
		},
		Tools: specs(tools...),
	}}
}

// step asks the brain for the next turn and appends it to the transcript.
func (c *employeeConvo) step(b *Brain) domain.ChatMessage {
	c.t.Helper()
	resp, err := b.Chat(context.Background(), c.req)
	if err != nil {
		c.t.Fatalf("Chat: %v", err)
	}
	c.req.Messages = append(c.req.Messages, resp.Message)
	return resp.Message
}

// answer appends a tool result for every call of the last assistant turn.
func (c *employeeConvo) answer(results map[string]any) {
	c.t.Helper()
	last := c.req.Messages[len(c.req.Messages)-1]
	for _, call := range last.ToolCalls {
		res, ok := results[call.Name]
		if !ok {
			c.t.Fatalf("no canned result for %s", call.Name)
		}
		content, isString := res.(string)
		if !isString {
			content = mustJSON(c.t, res)
		}
		c.req.Messages = append(c.req.Messages, domain.ChatMessage{
			Role: domain.ChatRoleTool, ToolCallID: call.ID, Name: call.Name, Content: content,
		})
	}
}

func (c *employeeConvo) user(text string) {
	c.req.Messages = append(c.req.Messages, domain.ChatMessage{Role: domain.ChatRoleUser, Content: text})
}

func callsByName(t *testing.T, msg domain.ChatMessage) map[string]string {
	t.Helper()
	out := map[string]string{}
	seen := map[string]bool{}
	for _, c := range msg.ToolCalls {
		if c.ID == "" || seen[c.ID] {
			t.Errorf("tool call ID %q empty or duplicate", c.ID)
		}
		seen[c.ID] = true
		out[c.Name] = c.Arguments
	}
	return out
}

func decode[T any](t *testing.T, raw string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

func submitted(t *testing.T, msg domain.ChatMessage) ports.SubmitDraftArgs {
	t.Helper()
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Name != ports.FuncSubmitDraft {
		t.Fatalf("expected a single submit_draft call, got %+v", msg.ToolCalls)
	}
	return decode[ports.SubmitDraftArgs](t, msg.ToolCalls[0].Arguments)
}

func section(args ports.SubmitDraftArgs, title string) (domain.CardSection, bool) {
	for _, s := range args.Sections {
		if s.Title == title {
			return s, true
		}
	}
	return domain.CardSection{}, false
}

var demoQuoteResult = ports.QuoteSearchResult{
	CustomerQuery: "大安科技",
	Period:        ports.PeriodInfo{Label: "2026Q3", From: "2026-07-01", To: "2026-09-30"},
	Count:         1,
	TotalAmount:   1260000,
	Quotes: []domain.Quote{{
		ID:           "q1",
		QuoteNo:      "Q-2026-0915",
		CustomerName: "大安科技股份有限公司",
		ContactName:  "林經理",
		QuoteDate:    time.Date(2026, 9, 15, 0, 0, 0, 0, taipei),
		Status:       domain.QuoteNegotiating,
		Currency:     "TWD",
		Total:        1260000,
		Notes:        "客戶希望再降 5%",
	}},
}

func slotsResult(from, to, part string, slots ...domain.TimeSlot) ports.FreeSlotsResult {
	return ports.FreeSlotsResult{
		Owner: "王小明", Timezone: "Asia/Taipei", DateFrom: from, DateTo: to, PartOfDay: part,
		DurationMinutes: 60, FreeSlots: slots,
	}
}

func slotAt(day, hour, minute int) domain.TimeSlot {
	start := time.Date(2026, 12, day, hour, minute, 0, 0, taipei)
	return domain.TimeSlot{Start: start, End: start.Add(time.Hour)}
}

func TestBrainEmployeeDemoFlow(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, "任務：大安科技報價查詢與檢討會安排\n交辦內容："+DemoTranscript)

	// 1. First draft: plan both lookups.
	plan := conv.step(b)
	calls := callsByName(t, plan)
	if len(calls) != 2 {
		t.Fatalf("plan = %+v, want 2 calls", plan.ToolCalls)
	}
	if plan.ToolCalls[0].ID != "call_mock_1" || plan.ToolCalls[1].ID != "call_mock_2" {
		t.Errorf("IDs = %q, %q", plan.ToolCalls[0].ID, plan.ToolCalls[1].ID)
	}
	if q := decode[ports.QuoteSearchArgs](t, calls[ports.ToolCRMSearchQuotes]); q != (ports.QuoteSearchArgs{CustomerName: "大安科技", Period: ports.PeriodLastQuarter}) {
		t.Errorf("quote args = %+v", q)
	}
	wantSlots := ports.FreeSlotsArgs{DateFrom: "2026-12-16", DateTo: "2026-12-16", PartOfDay: ports.PartOfDayAfternoon, DurationMinutes: 60}
	if s := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); s != wantSlots {
		t.Errorf("slot args = %+v, want %+v", s, wantSlots)
	}

	// 2. Tool results in: submit.
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0), slotAt(16, 14, 30), slotAt(16, 15, 0), slotAt(16, 16, 0)),
	})
	draft := submitted(t, conv.step(b))
	if draft.Meeting == nil {
		t.Fatal("no meeting proposed")
	}
	if draft.Meeting.Start != "2026-12-16T14:00:00+08:00" || draft.Meeting.End != "2026-12-16T15:00:00+08:00" {
		t.Errorf("meeting = %s – %s", draft.Meeting.Start, draft.Meeting.End)
	}
	if draft.Meeting.Title != "大安科技報價檢討會" {
		t.Errorf("meeting title = %q", draft.Meeting.Title)
	}
	if strings.Join(draft.Meeting.Attendees, ",") != "王小明,林經理（大安科技股份有限公司）" {
		t.Errorf("attendees = %v", draft.Meeting.Attendees)
	}
	if draft.Meeting.Agenda == "" {
		t.Error("empty agenda")
	}
	quotes, ok := section(draft, "報價重點")
	if !ok || len(quotes.Items) != 1 {
		t.Fatalf("報價重點 section = %+v", draft.Sections)
	}
	for _, want := range []string{"Q-2026-0915", "NT$1,260,000", "2026/09/15", "議價中", "再降 5%"} {
		if !strings.Contains(quotes.Items[0], want) {
			t.Errorf("quote bullet %q lacks %q", quotes.Items[0], want)
		}
	}
	// Other workable slots are structured data, not a card section.
	wantAlt := []ports.SlotArgs{
		{Start: "2026-12-16T14:30:00+08:00", End: "2026-12-16T15:30:00+08:00"},
		{Start: "2026-12-16T15:00:00+08:00", End: "2026-12-16T16:00:00+08:00"},
	}
	if !reflect.DeepEqual(draft.Meeting.Alternatives, wantAlt) {
		t.Errorf("meeting.alternatives = %+v, want %+v", draft.Meeting.Alternatives, wantAlt)
	}
	if _, ok := section(draft, "其他可行時段"); ok {
		t.Error("alternatives must not be duplicated as a 其他可行時段 section")
	}
	for _, want := range []string{"大安科技", "上一季", "12/16（三）14:00–15:00"} {
		if !strings.Contains(draft.Summary, want) {
			t.Errorf("summary %q lacks %q", draft.Summary, want)
		}
	}

	// 3. Rejected with feedback: re-query the calendar only.
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	conv.user("主管退回修改。回饋：改成下週四早上")
	replan := conv.step(b)
	calls = callsByName(t, replan)
	if len(calls) != 1 {
		t.Fatalf("redraft plan = %+v, want only the calendar", replan.ToolCalls)
	}
	wantSlots = ports.FreeSlotsArgs{DateFrom: "2026-12-17", DateTo: "2026-12-17", PartOfDay: ports.PartOfDayMorning, DurationMinutes: 60}
	if s := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); s != wantSlots {
		t.Errorf("redraft slot args = %+v, want %+v", s, wantSlots)
	}

	// 4. New slots in: submit the revised draft, still with the quotations.
	conv.answer(map[string]any{
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-17", "morning", slotAt(17, 9, 0), slotAt(17, 10, 0)),
	})
	redraft := submitted(t, conv.step(b))
	if redraft.Meeting == nil || redraft.Meeting.Start != "2026-12-17T09:00:00+08:00" || redraft.Meeting.End != "2026-12-17T10:00:00+08:00" {
		t.Fatalf("revised meeting = %+v", redraft.Meeting)
	}
	if quotes, ok := section(redraft, "報價重點"); !ok || !strings.Contains(quotes.Items[0], "Q-2026-0915") {
		t.Errorf("revised draft lost the quotations: %+v", redraft.Sections)
	}
	// The summary states the result; the feedback is shown on the card by
	// the service, and the summary is quoted in the boss's closing report.
	if !strings.Contains(redraft.Summary, "12/17（四）09:00–10:00") ||
		strings.Contains(redraft.Summary, "改成下週四早上") || strings.Contains(redraft.Summary, "回饋") {
		t.Errorf("revised summary = %q", redraft.Summary)
	}
}

func TestBrainEmployeeFeedbackWithHour(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0)),
	})
	conv.step(b)
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	conv.user("改成下週四上午10點")

	calls := callsByName(t, conv.step(b))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-17", DateTo: "2026-12-17", PartOfDay: ports.PartOfDayMorning, DurationMinutes: 60}
	if s := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); s != want {
		t.Errorf("slot args = %+v", s)
	}
	conv.answer(map[string]any{
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-17", "morning", slotAt(17, 9, 0), slotAt(17, 9, 30), slotAt(17, 10, 0), slotAt(17, 11, 0)),
	})
	draft := submitted(t, conv.step(b))
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-17T10:00:00+08:00" {
		t.Fatalf("meeting = %+v, want the 10:00 slot", draft.Meeting)
	}
	alt := draft.Meeting.Alternatives
	if len(alt) != 2 || alt[0] != (ports.SlotArgs{Start: "2026-12-17T09:00:00+08:00", End: "2026-12-17T10:00:00+08:00"}) ||
		alt[1].Start != "2026-12-17T09:30:00+08:00" {
		t.Errorf("meeting.alternatives = %+v", alt)
	}
}

func TestBrainEmployeeFeedbackHourOnlyKeepsDate(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0)),
	})
	conv.step(b)
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	conv.user("時間改成4點")
	calls := callsByName(t, conv.step(b))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-16", DateTo: "2026-12-16", PartOfDay: ports.PartOfDayAfternoon, DurationMinutes: 60}
	if s := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); s != want {
		t.Errorf("slot args = %+v, want %+v", s, want)
	}
	conv.answer(map[string]any{
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0), slotAt(16, 15, 0)),
	})
	draft := submitted(t, conv.step(b))
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-16T14:00:00+08:00" {
		t.Errorf("meeting = %+v, want the first slot when 16:00 is taken", draft.Meeting)
	}
	if !strings.Contains(draft.Notes, "16:00") {
		t.Errorf("notes = %q, want a note about 16:00", draft.Notes)
	}
}

func TestBrainEmployeeFeedbackChangesCustomer(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0)),
	})
	conv.step(b)
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	conv.user("改查宏達電子本季的報價")

	calls := callsByName(t, conv.step(b))
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want crm only", calls)
	}
	q := decode[ports.QuoteSearchArgs](t, calls[ports.ToolCRMSearchQuotes])
	if q.CustomerName != "宏達電子" || q.Period != ports.PeriodThisQuarter {
		t.Errorf("quote args = %+v", q)
	}
	conv.answer(map[string]any{ports.ToolCRMSearchQuotes: ports.QuoteSearchResult{CustomerQuery: "宏達電子", Quotes: []domain.Quote{}}})
	draft := submitted(t, conv.step(b))
	sec, ok := section(draft, "報價重點")
	if !ok || len(sec.Items) != 1 || !strings.Contains(sec.Items[0], "查無宏達電子在本季") {
		t.Errorf("報價重點 = %+v", sec)
	}
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-16T14:00:00+08:00" {
		t.Errorf("meeting from the earlier calendar result lost: %+v", draft.Meeting)
	}
}

func TestBrainEmployeeUnparseableFeedbackSubmitsDirectly(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0)),
	})
	conv.step(b)
	conv.answer(map[string]any{ports.FuncSubmitDraft: `{"ok":true}`})
	conv.user("語氣再客氣一些")

	draft := submitted(t, conv.step(b))
	if strings.Contains(draft.Summary, "語氣再客氣一些") || strings.Contains(draft.Summary, "回饋") {
		t.Errorf("summary = %q, want the result only", draft.Summary)
	}
	if _, ok := section(draft, "報價重點"); !ok || draft.Meeting == nil {
		t.Errorf("draft lost earlier results: %+v", draft)
	}
	if draft.Notes == "" {
		t.Error("expected a note that nothing in the feedback was actionable")
	}
}

func TestBrainEmployeeNoFreeSlotsAndMultipleQuotes(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	two := demoQuoteResult
	second := demoQuoteResult.Quotes[0]
	second.QuoteNo, second.Total, second.Status, second.Notes = "Q-2026-0801", 840000, domain.QuoteWon, ""
	two.Quotes = []domain.Quote{demoQuoteResult.Quotes[0], second}
	two.TotalAmount = 2100000
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       two,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon"),
	})
	// The requested afternoon is full: one wider search follows.
	calls := callsByName(t, conv.step(b))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-17", DateTo: "2026-12-23", PartOfDay: ports.PartOfDayAny, DurationMinutes: 60}
	if got := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); len(calls) != 1 || got != want {
		t.Fatalf("calls = %v, want one widened search %+v", calls, want)
	}
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-23", "any")})
	draft := submitted(t, conv.step(b))
	if draft.Meeting != nil {
		t.Errorf("meeting = %+v, want none", draft.Meeting)
	}
	if !strings.Contains(draft.Summary, "都已排滿") || !strings.Contains(draft.Summary, "12/16（三）下午") {
		t.Errorf("summary = %q", draft.Summary)
	}
	if !strings.Contains(draft.Notes, "12/16（三）下午及之後 5 個工作天的行事曆都已排滿") || !strings.Contains(draft.Notes, "不附會議") {
		t.Errorf("notes = %q", draft.Notes)
	}
	sec, _ := section(draft, "報價重點")
	if len(sec.Items) != 3 || !strings.Contains(sec.Items[1], "已成交") || !strings.Contains(sec.Items[2], "NT$2,100,000") {
		t.Errorf("報價重點 = %+v", sec.Items)
	}
}

func TestBrainEmployeeToolErrorResult(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       `{"error":"CRM 暫時無法連線"}`,
		ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0)),
	})
	draft := submitted(t, conv.step(b))
	if _, ok := section(draft, "報價重點"); ok {
		t.Error("no quotation section expected after a failed search")
	}
	if !strings.Contains(draft.Notes, "CRM 暫時無法連線") || !strings.Contains(draft.Summary, "報價查詢失敗") {
		t.Errorf("summary = %q notes = %q", draft.Summary, draft.Notes)
	}
	if draft.Meeting == nil {
		t.Error("meeting missing")
	}
}

func TestBrainEmployeeOnlyOfferedTools(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript, ports.ToolCalendarFindFreeSlots, ports.FuncSubmitDraft)
	calls := callsByName(t, conv.step(b))
	if _, ok := calls[ports.ToolCRMSearchQuotes]; ok || len(calls) != 1 {
		t.Errorf("calls = %v, want only the calendar", calls)
	}

	conv = newEmployeeConvo(t, "請整理一份年終心得", ports.ToolCRMSearchQuotes, ports.ToolCalendarFindFreeSlots, ports.FuncSubmitDraft)
	draft := submitted(t, conv.step(b))
	if draft.Summary == "" || draft.Meeting != nil || len(draft.Sections) != 0 {
		t.Errorf("draft = %+v", draft)
	}
}

func TestBrainEmployeeDefaultDateRange(t *testing.T) {
	conv := newEmployeeConvo(t, "請小明跟大安科技約個時間開會")
	calls := callsByName(t, conv.step(quietBrain()))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-09", DateTo: "2026-12-15", PartOfDay: ports.PartOfDayAny, DurationMinutes: 60}
	if s := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); s != want {
		t.Errorf("slot args = %+v, want %+v", s, want)
	}
	if _, ok := calls[ports.ToolCRMSearchQuotes]; ok {
		t.Error("no quotation search expected")
	}
}

func TestBrainPlainReply(t *testing.T) {
	req := ports.ChatRequest{Messages: []domain.ChatMessage{
		{Role: domain.ChatRoleSystem, Content: "summarise"},
		{Role: domain.ChatRoleUser, Content: "已建立會議\n大安科技報價檢討會"},
	}}
	resp, err := quietBrain().Chat(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 0 || !strings.Contains(resp.Message.Content, "大安科技報價檢討會") {
		t.Errorf("plain reply = %+v", resp.Message)
	}
}

func TestBrainTranscribe(t *testing.T) {
	// Without a configured transcript the fake must not invent words: a
	// voice message would otherwise turn into the demo request.
	audio := ports.TranscribeRequest{Audio: strings.NewReader("小明的語音回饋"), Filename: "voice.m4a"}
	for _, b := range []*Brain{quietBrain(), quietBrain(WithTranscript(""))} {
		got, err := b.Transcribe(context.Background(), audio)
		if !errors.Is(err, ports.ErrTranscriptionUnavailable) || got != "" {
			t.Errorf("unconfigured transcript = %q, %v; want ErrTranscriptionUnavailable", got, err)
		}
	}
	got, err := quietBrain(WithTranscript("請美華整理名單")).Transcribe(context.Background(), ports.TranscribeRequest{})
	if err != nil || got != "請美華整理名單" {
		t.Errorf("custom transcript = %q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := quietBrain(WithTranscript(DemoTranscript)).Transcribe(ctx, ports.TranscribeRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if _, err := quietBrain().Chat(ctx, ports.ChatRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("chat err = %v", err)
	}
}

func TestBrainNilLoggerAndConcurrency(t *testing.T) {
	b := NewBrain(WithLogger(nil))
	if b.log == nil {
		t.Fatal("nil logger not replaced")
	}
	req := supervisorRequest(t, DemoTranscript, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := b.Chat(context.Background(), req)
			if err == nil && len(resp.Message.ToolCalls) != 1 {
				err = errors.New("unexpected dispatch count")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}
