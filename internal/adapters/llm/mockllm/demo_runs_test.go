package mockllm_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/memory"
	"github.com/gclinian/org-agent/internal/adapters/tools"
	"github.com/gclinian/org-agent/internal/agent"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// Each `make demo` run books the meeting its redraft proposes on the same
// calendar. The demo asks to move the meeting to 「下週四早上」, whose two free
// hours are gone after two runs; every further run must still end with a
// booked meeting, at the nearest later slot, with the agent's default step
// budget and drafts the agent's validator accepts.
func TestDemoRunsKeepBookingMeetingsOnOneCalendar(t *testing.T) {
	loc := demodata.Location()
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, loc) // Tuesday
	clock := fixedClock{now}
	backend := memory.NewDemoBackend(now, clock)
	reg, err := tools.NewRegistry(
		tools.NewCRMSearchQuotes(backend.CRM, clock, loc),
		tools.NewCalendarFindFreeSlots(backend.Calendar, clock, loc),
		tools.NewCalendarCreateMeeting(backend.Calendar, clock, loc),
	)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	emp, err := agent.NewEmployee(agent.EmployeeConfig{
		LLM: mockllm.NewBrain(mockllm.WithLogger(logger)), Tools: reg, Location: loc, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	var boss, xiaoming domain.Employee
	for _, e := range demodata.Employees() {
		switch e.ID {
		case demodata.EmpBoss:
			boss = e
		case demodata.EmpXiaoming:
			xiaoming = e
		}
	}
	create, ok := reg.Get(ports.ToolCalendarCreateMeeting)
	if !ok {
		t.Fatal("calendar_create_meeting is not registered")
	}

	wantStarts := []string{"12/17 10:00", "12/17 11:00", "12/17 13:00", "12/17 15:00"}
	for run, want := range wantStarts {
		ctx := context.Background()
		task := domain.Task{
			ID: fmt.Sprintf("task-%d", run+1), Title: "大安科技報價查詢與檢討會安排",
			Instructions: mockllm.DemoTranscript, OriginalRequest: mockllm.DemoTranscript,
			AssigneeID: xiaoming.ID, AssignerID: boss.ID, Revision: 0,
		}
		in := ports.DraftInput{Task: task, Assigner: boss, Assignee: xiaoming, Now: now}
		first, err := emp.Draft(ctx, in)
		if err != nil {
			t.Fatalf("run %d: first draft: %v", run+1, err)
		}
		in.Task.Revision = 1
		in.Task.Draft = &first.Draft
		in.Task.Transcript = first.Transcript
		in.Task.Feedback = []domain.Feedback{{Revision: 1, Text: "改成下週四早上", At: now}}
		second, err := emp.Draft(ctx, in)
		if err != nil {
			t.Fatalf("run %d: redraft: %v", run+1, err)
		}
		d := second.Draft
		if d.Meeting == nil || len(d.PlannedActions) != 1 {
			t.Fatalf("run %d: no meeting proposed: summary %q notes %q", run+1, d.Summary, d.Notes)
		}
		if got := d.Meeting.Start.In(loc).Format("01/02 15:04"); got != want {
			t.Fatalf("run %d: meeting at %s, want %s (notes %q)", run+1, got, want, d.Notes)
		}
		if run >= 2 && !strings.Contains(d.Notes, "12/17（四）上午已無空檔，改提最接近的") {
			t.Errorf("run %d: notes %q do not say why the slot moved", run+1, d.Notes)
		}
		if strings.Contains(d.Summary, "改成下週四早上") {
			t.Errorf("run %d: summary %q quotes the feedback", run+1, d.Summary)
		}
		for _, m := range second.Transcript {
			if m.Role == domain.ChatRoleTool && m.Name == ports.FuncSubmitDraft && !strings.Contains(m.Content, `"submitted"`) {
				t.Errorf("run %d: the agent refused a submission: %s", run+1, m.Content)
			}
		}

		// The assignee approves: the planned action books the meeting.
		pa := d.PlannedActions[0]
		res, err := create.Execute(ctx, ports.ToolInput{
			Actor: xiaoming, Arguments: pa.Arguments, TaskID: task.ID,
			IdempotencyKey: fmt.Sprintf("%s:r2:a0", task.ID),
		})
		if err != nil {
			t.Fatalf("run %d: create meeting: %v", run+1, err)
		}
		if !strings.Contains(res.Summary, "已建立會議") {
			t.Fatalf("run %d: create summary %q", run+1, res.Summary)
		}
	}
}
