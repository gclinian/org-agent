package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/agent"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// freeSlotsAt runs calendar_find_free_slots on an empty calendar for the
// afternoon of 2026-12-16 with the clock at now.
func freeSlotsAt(t *testing.T, now time.Time) []domain.TimeSlot {
	t.Helper()
	res, err := newFreeSlotsTool(&fakeCalendar{}, now).Execute(context.Background(), ports.ToolInput{
		Actor:     xiaoming,
		Arguments: json.RawMessage(`{"date_from":"2026-12-16","part_of_day":"afternoon"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return decodeContent[ports.FreeSlotsResult](t, res).FreeSlots
}

func TestCalendarFindFreeSlotsKeepsALeadTime(t *testing.T) {
	sec := func(h, m, s int) time.Time { return time.Date(2026, 12, 16, h, m, s, 0, taipei) }
	tests := []struct {
		name  string
		now   time.Time
		first string
	}{
		{"clock exactly on a slot boundary", sec(14, 30, 0), "12-16 15:00-16:00"},
		{"slot starting exactly the lead time from now", sec(14, 15, 0), "12-16 15:00-16:00"},
		{"slot starting just over the lead time from now", sec(14, 14, 59), "12-16 14:30-15:30"},
		{"a second after a boundary", sec(14, 0, 1), "12-16 14:30-15:30"},
		{"well before the window", sec(9, 0, 0), "12-16 13:00-14:00"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			free := freeSlotsAt(t, tc.now)
			if len(free) == 0 {
				t.Fatal("no free slots")
			}
			if got := starts(free)[0]; got != tc.first {
				t.Fatalf("first slot = %s, want %s (all: %v)", got, tc.first, starts(free))
			}
			for _, s := range free {
				if !s.Start.After(tc.now.Add(MinSlotLeadTime)) {
					t.Fatalf("slot %v starts within %v of now %v", s.Start, MinSlotLeadTime, tc.now)
				}
			}
		})
	}
}

func TestFreeSlotsDescriptionStatesTheLeadTime(t *testing.T) {
	want := fmt.Sprintf("%d 分鐘之後", int(MinSlotLeadTime/time.Minute))
	if d := newFreeSlotsTool(&fakeCalendar{}, time.Now()).Spec().Description; !strings.Contains(d, want) {
		t.Fatalf("description %q does not state the lead time %q", d, want)
	}
}

// slotPickingLLM is a scripted model: it searches the afternoon of
// 2026-12-16 for free slots and submits a meeting in the first one offered.
type slotPickingLLM struct {
	mu       sync.Mutex
	turn     int
	picked   ports.SlotArgs
	rejected []string
}

func (m *slotPickingLLM) Chat(_ context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn++
	last := req.Messages[len(req.Messages)-1]
	call := func(name, args string) (*ports.ChatResponse, error) {
		return &ports.ChatResponse{Message: domain.ChatMessage{
			Role:      domain.ChatRoleAssistant,
			ToolCalls: []domain.ToolCall{{ID: fmt.Sprintf("call-%d", m.turn), Name: name, Arguments: args}},
		}}, nil
	}
	switch last.Name {
	case "":
		return call(ports.ToolCalendarFindFreeSlots, `{"date_from":"2026-12-16","part_of_day":"afternoon"}`)
	case ports.ToolCalendarFindFreeSlots:
		var res ports.FreeSlotsResult
		if err := json.Unmarshal([]byte(last.Content), &res); err != nil || len(res.FreeSlots) == 0 {
			return nil, fmt.Errorf("unexpected free slots result %q: %v", last.Content, err)
		}
		first := res.FreeSlots[0]
		m.picked = ports.SlotArgs{Start: first.Start.Format(time.RFC3339), End: first.End.Format(time.RFC3339)}
		args, _ := json.Marshal(map[string]any{
			"summary": "已查詢行事曆空檔。",
			"meeting": map[string]any{"title": "大安科技檢討會", "start": m.picked.Start, "end": m.picked.End},
		})
		return call(ports.FuncSubmitDraft, string(args))
	default: // submit_draft was refused; the content says why
		m.rejected = append(m.rejected, last.Content)
		return &ports.ChatResponse{Message: domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: "放棄"}}, nil
	}
}

func (m *slotPickingLLM) Transcribe(context.Context, ports.TranscribeRequest) (string, error) {
	return "", ports.ErrTranscriptionUnavailable
}

// An approved card is redrafted with the clock exactly on a slot boundary
// (the approval came after the slot had passed). The first slot the tool
// offers must be accepted by the draft validator and, when the assignee
// approves it a few minutes later, by calendar_create_meeting.
func TestFirstOfferedSlotPassesTheDraftValidatorAndCreateMeeting(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 30, 0, 0, taipei)
	cal := &fakeCalendar{}
	reg, err := NewRegistry(NewCalendarFindFreeSlots(cal, fixedClock{now}, taipei))
	if err != nil {
		t.Fatal(err)
	}
	llm := &slotPickingLLM{}
	emp, err := agent.NewEmployee(agent.EmployeeConfig{LLM: llm, Tools: reg, Location: taipei, MaxSteps: 4})
	if err != nil {
		t.Fatal(err)
	}
	out, err := emp.Draft(context.Background(), ports.DraftInput{
		Task:     domain.Task{ID: "task-1", Title: "約大安科技檢討會", Instructions: "下週三下午跟大安科技開檢討會。"},
		Assigner: domain.Employee{ID: "emp-boss", Name: "林總"},
		Assignee: xiaoming,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("draft failed (rejections %v): %v", llm.rejected, err)
	}
	if len(llm.rejected) != 0 || out.Draft.Meeting == nil {
		t.Fatalf("draft rejected %v, meeting %+v", llm.rejected, out.Draft.Meeting)
	}
	if !out.Draft.Meeting.Start.After(now) {
		t.Fatalf("offered slot %v does not start after now %v", out.Draft.Meeting.Start, now)
	}
	if len(out.Draft.PlannedActions) != 1 {
		t.Fatalf("planned actions = %+v", out.Draft.PlannedActions)
	}

	// The assignee approves within the lead time.
	approvedAt := now.Add(MinSlotLeadTime - time.Second)
	pa := out.Draft.PlannedActions[0]
	res, err := NewCalendarCreateMeeting(cal, fixedClock{approvedAt}, taipei).Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: pa.Arguments, TaskID: "task-1", IdempotencyKey: "task-1:r1:a0",
	})
	if err != nil {
		t.Fatalf("create meeting for the offered slot %s: %v", llm.picked.Start, err)
	}
	if cal.creates != 1 || !strings.Contains(res.Summary, "已建立會議") {
		t.Fatalf("creates = %d, summary %q", cal.creates, res.Summary)
	}
}
