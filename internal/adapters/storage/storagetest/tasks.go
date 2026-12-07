package storagetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// newTask returns a minimal task from the boss to 王小明 in status, created
// and updated at "at".
func newTask(status domain.TaskStatus, at time.Time) *domain.Task {
	return &domain.Task{
		ID:              domain.NewID(),
		Title:           "整理大安科技報價",
		Instructions:    "請整理大安科技上一季的報價，並安排下週與客戶開會。",
		OriginalRequest: "幫我看一下大安科技上一季的報價，順便約下週開會",
		AssignerID:      demodata.EmpBoss,
		AssigneeID:      demodata.EmpXiaoming,
		SourceChannel:   domain.ChannelMock,
		Status:          status,
		CreatedAt:       at,
		UpdatedAt:       at,
	}
}

func sampleDraft(summary string) *domain.Draft {
	w1 := demodata.NextWeekStart(Today)
	wed := w1.AddDate(0, 0, 2)
	return &domain.Draft{
		Summary: summary,
		Sections: []domain.CardSection{
			{Title: "報價重點", Items: []string{"Q-202608-017 NT$1,260,000（議價中）", "Q-202609-031 NT$189,000（已送出）"}},
			{Title: "風險", Items: []string{"客戶要求再降 3%"}},
		},
		Meeting: &domain.MeetingProposal{
			Title:     "大安科技報價討論",
			Start:     demodata.At(wed, "14:00"),
			End:       demodata.At(wed, "15:00"),
			Attendees: []string{"王小明", "陳建宏 經理"},
			Location:  "3F 小會議室",
			Agenda:    "確認折扣與交期",
		},
		AlternativeSlots: []domain.TimeSlot{
			{Start: demodata.At(wed, "16:00"), End: demodata.At(wed, "17:00")},
			{Start: demodata.At(wed.AddDate(0, 0, 1), "10:00"), End: demodata.At(wed.AddDate(0, 0, 1), "11:00")},
		},
		Notes: "交期需與生產部確認。指定的 15:00 沒有空檔，改提 14:00。",
		PlannedActions: []domain.PlannedAction{{
			Tool:        "calendar_create_meeting",
			Arguments:   json.RawMessage(`{"title":"大安科技報價討論","start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00","attendees":["王小明"]}`),
			Description: "建立會議",
		}},
	}
}

func sampleTranscript() []domain.ChatMessage {
	return []domain.ChatMessage{
		{Role: domain.ChatRoleSystem, Content: "你是王小明的助理。"},
		{Role: domain.ChatRoleUser, Content: "整理大安科技報價"},
		{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{
			// Extra carries a provider's opaque metadata (a Gemini thought
			// signature) that must come back with the transcript.
			{ID: "call-1", Name: "crm_search_quotes", Arguments: `{"customer_name":"大安科技"}`,
				Extra: json.RawMessage(`{"google": {"thought_signature": "c2lnLTE="}}`)},
			{ID: "call-2", Name: "calendar_list_meetings", Arguments: `{"from":"2026-12-14"}`},
		}},
		{Role: domain.ChatRoleTool, ToolCallID: "call-1", Name: "crm_search_quotes", Content: `[{"id":"quote-daan-02"}]`},
		{Role: domain.ChatRoleTool, ToolCallID: "call-2", Name: "calendar_list_meetings", Content: `[]`},
		{Role: domain.ChatRoleAssistant, Content: "草稿完成"},
	}
}

func sampleResult(at time.Time) *domain.TaskResult {
	return &domain.TaskResult{Actions: []domain.ActionResult{{
		Tool:       "calendar_create_meeting",
		Summary:    "已建立會議「大安科技報價討論」",
		Output:     json.RawMessage(`{"meeting_id":"m-1","created":true}`),
		ExecutedAt: at,
	}}}
}

func mustCreate(t *testing.T, b Backend, task *domain.Task) {
	t.Helper()
	created, err := b.Tasks.Create(t.Context(), task)
	if err != nil || !created {
		t.Fatalf("Create(%s) = %v, %v; want created", task.ID, created, err)
	}
}

func mustGet(t *testing.T, b Backend, id string) *domain.Task {
	t.Helper()
	got, err := b.Tasks.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	return got
}

func expectErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: err = %v, want %v", what, err, want)
	}
}

func runTasks(t *testing.T, factory Factory) {
	t.Run("RoundTripEveryField", func(t *testing.T) {
		b := factory(t)
		base := Today.Add(-2 * time.Hour)
		lease := Today.Add(5 * time.Minute)
		closed := Today.Add(-30 * time.Minute)
		notified := Today.Add(-20 * time.Minute)
		reported := Today.Add(-25 * time.Minute)
		failing := Today.Add(-10 * time.Minute)

		waiting := newTask(domain.StatusWaitingApproval, base)
		waiting.DedupKey = "mock:evt-roundtrip:0"
		waiting.Revision = 2
		waiting.Draft = sampleDraft("已整理兩份報價並建議會議時段")
		waiting.Feedback = []domain.Feedback{
			{Revision: 1, Text: "請補上交期風險", At: base.Add(10 * time.Minute)},
		}
		waiting.Transcript = sampleTranscript()
		waiting.CardDeliveredRevision = 1
		waiting.DeliveryFailedSince = &failing
		waiting.DeliveryFailures = 3
		waiting.UpdatedAt = base.Add(15 * time.Minute)

		inProgress := newTask(domain.StatusInProgress, base.Add(time.Minute))
		inProgress.Attempt = 2
		inProgress.LeaseExpiresAt = &lease
		inProgress.Transcript = sampleTranscript()[:2]
		inProgress.AssignerID = demodata.EmpMeiling
		inProgress.AssigneeID = demodata.EmpAjie
		inProgress.SourceChannel = domain.ChannelLINE

		completed := newTask(domain.StatusCompleted, base.Add(2*time.Minute))
		completed.Revision = 1
		completed.Draft = sampleDraft("完成")
		completed.Result = sampleResult(closed)
		completed.CardDeliveredRevision = 1
		completed.ClosedAt = &closed
		completed.ReportDeliveredAt = &reported
		completed.ClosureNotifiedAt = &notified
		completed.UpdatedAt = closed

		failed := newTask(domain.StatusFailed, base.Add(3*time.Minute))
		failed.FailureReason = "模型多次逾時，已放棄。"
		failed.Attempt = 3
		failed.ClosedAt = &closed
		failed.ReportDeliveredAt = &reported
		failed.DeliveryFailedSince = &failing
		failed.DeliveryFailures = 1
		failed.ClosureClaimedUntil = &lease
		failed.UpdatedAt = closed

		for _, task := range []*domain.Task{waiting, inProgress, completed, failed} {
			want := *task
			mustCreate(t, b, task)
			if task.ID != want.ID {
				t.Fatalf("Create changed the ID from %s to %s", want.ID, task.ID)
			}
			assertTask(t, &want, mustGet(t, b, task.ID))
		}
	})

	t.Run("GetMissing", func(t *testing.T) {
		b := factory(t)
		_, err := b.Tasks.Get(t.Context(), domain.NewID())
		expectErr(t, "Get(missing)", err, ports.ErrNotFound)
	})

	t.Run("CreateWithoutDedupKeyAlwaysInserts", func(t *testing.T) {
		b := factory(t)
		mustCreate(t, b, newTask(domain.StatusDispatched, Today))
		mustCreate(t, b, newTask(domain.StatusDispatched, Today))
		all, err := b.Tasks.List(t.Context(), ports.TaskFilter{})
		if err != nil || len(all) != 2 {
			t.Fatalf("List = %d tasks, %v; want 2", len(all), err)
		}
	})

	t.Run("DedupKey", func(t *testing.T) {
		b := factory(t)
		first := newTask(domain.StatusDispatched, Today)
		first.DedupKey = "mock:evt-1:0"
		mustCreate(t, b, first)
		want := mustGet(t, b, first.ID)

		dup := newTask(domain.StatusDispatched, Today.Add(time.Minute))
		dup.DedupKey = first.DedupKey
		dup.Title = "另一個標題"
		created, err := b.Tasks.Create(t.Context(), dup)
		if err != nil || created {
			t.Fatalf("Create(duplicate) = %v, %v; want not created", created, err)
		}
		assertTask(t, want, dup)

		other := newTask(domain.StatusDispatched, Today)
		other.DedupKey = "mock:evt-1:1"
		mustCreate(t, b, other)

		all, err := b.Tasks.List(t.Context(), ports.TaskFilter{})
		if err != nil || len(all) != 2 {
			t.Fatalf("List = %d tasks, %v; want 2", len(all), err)
		}
	})

	t.Run("DedupKeyRace", func(t *testing.T) {
		b := factory(t)
		var (
			created [raceWorkers]bool
			ids     [raceWorkers]string
			errs    [raceWorkers]error
		)
		race(raceWorkers, func(i int) {
			task := newTask(domain.StatusDispatched, Today)
			task.DedupKey = "mock:evt-race:0"
			task.Title = fmt.Sprintf("任務 %d", i)
			created[i], errs[i] = b.Tasks.Create(t.Context(), task)
			ids[i] = task.ID
		})
		winners := 0
		for i := range raceWorkers {
			if errs[i] != nil {
				t.Fatalf("worker %d: %v", i, errs[i])
			}
			if created[i] {
				winners++
			}
		}
		if winners != 1 {
			t.Fatalf("%d creators reported created, want exactly 1", winners)
		}
		for i := range raceWorkers {
			if ids[i] != ids[0] {
				t.Fatalf("worker %d got task %s, worker 0 got %s", i, ids[i], ids[0])
			}
		}
		all, err := b.Tasks.List(t.Context(), ports.TaskFilter{})
		if err != nil || len(all) != 1 {
			t.Fatalf("List = %d tasks, %v; want 1", len(all), err)
		}
	})
}

func runTransition(t *testing.T, factory Factory) {
	created := Today.Add(-time.Hour)
	now := Today

	t.Run("Missing", func(t *testing.T) {
		b := factory(t)
		_, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: domain.NewID(), From: []domain.TaskStatus{domain.StatusDispatched},
			To: domain.StatusInProgress, Now: now,
		})
		expectErr(t, "Transition(missing)", err, ports.ErrNotFound)
	})

	t.Run("Preconditions", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision = 2
		task.Attempt = 1
		mustCreate(t, b, task)
		before := mustGet(t, b, task.ID)

		conflicts := []struct {
			name string
			tr   ports.TaskTransition
		}{
			{"FromMismatch", ports.TaskTransition{From: []domain.TaskStatus{domain.StatusDispatched, domain.StatusRevising}}},
			{"RevisionMismatch", ports.TaskTransition{From: []domain.TaskStatus{domain.StatusWaitingApproval}, ExpectRevision: ptr(1)}},
			{"AttemptMismatch", ports.TaskTransition{From: []domain.TaskStatus{domain.StatusWaitingApproval}, ExpectAttempt: ptr(0)}},
			{"BothMismatch", ports.TaskTransition{From: []domain.TaskStatus{domain.StatusWaitingApproval}, ExpectRevision: ptr(3), ExpectAttempt: ptr(2)}},
		}
		for _, c := range conflicts {
			tr := c.tr
			tr.TaskID = task.ID
			tr.To = domain.StatusApproved
			tr.Now = now
			tr.Patch = ports.TaskPatch{BumpRevision: true, FailureReason: ptr("不應寫入")}
			tr.Event = &domain.TaskEvent{Type: domain.TaskEventActionReceived, Actor: demodata.EmpXiaoming}
			_, err := b.Tasks.Transition(t.Context(), tr)
			expectErr(t, c.name, err, ports.ErrConflict)
		}
		assertTask(t, before, mustGet(t, b, task.ID))
		if evs, err := b.Tasks.ListEvents(t.Context(), task.ID); err != nil || len(evs) != 0 {
			t.Fatalf("failed transitions recorded events: %v, %v", evs, err)
		}

		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID,
			From:   []domain.TaskStatus{domain.StatusRevisionRequested, domain.StatusWaitingApproval},
			To:     domain.StatusApproved, ExpectRevision: ptr(2), ExpectAttempt: ptr(1), Now: now,
		})
		if err != nil {
			t.Fatalf("Transition with matching preconditions: %v", err)
		}
		want := *before
		want.Status = domain.StatusApproved
		want.UpdatedAt = now
		assertTask(t, &want, got)
		assertTask(t, &want, mustGet(t, b, task.ID))
	})

	t.Run("PatchFields", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusInProgress, created)
		task.Attempt = 1
		task.LeaseExpiresAt = ptr(now.Add(time.Minute))
		task.Transcript = sampleTranscript()[:1]
		mustCreate(t, b, task)

		draft := sampleDraft("初稿")
		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusWaitingApproval,
			ExpectAttempt: ptr(1), Now: now,
			Patch: ports.TaskPatch{
				Draft: draft, BumpRevision: true, Transcript: sampleTranscript(), SetTranscript: true,
				ResetAttempt: true,
			},
		})
		if err != nil {
			t.Fatalf("draft transition: %v", err)
		}
		want := *task
		want.Status = domain.StatusWaitingApproval
		want.Draft = draft
		want.Revision = 1
		want.Transcript = sampleTranscript()
		want.Attempt = 0
		want.LeaseExpiresAt = nil
		want.UpdatedAt = now
		assertTask(t, &want, got)

		// Feedback is appended, in order.
		fb1 := domain.Feedback{Revision: 1, Text: "請補上交期", At: now.Add(time.Minute)}
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusRevising,
			Now: now.Add(time.Minute), Patch: ports.TaskPatch{AppendFeedback: &fb1, BumpAttempt: true},
		})
		if err != nil {
			t.Fatalf("feedback transition: %v", err)
		}
		want.Status = domain.StatusRevising
		want.Feedback = []domain.Feedback{fb1}
		want.Attempt = 1
		want.UpdatedAt = now.Add(time.Minute)
		assertTask(t, &want, got)

		fb2 := domain.Feedback{Revision: 1, Text: "還有付款條件", At: now.Add(2 * time.Minute)}
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusRevising}, To: domain.StatusRevising,
			Now: now.Add(2 * time.Minute),
			// ResetAttempt wins over BumpAttempt; a transcript without
			// SetTranscript is ignored.
			Patch: ports.TaskPatch{AppendFeedback: &fb2, ResetAttempt: true, BumpAttempt: true, Transcript: sampleTranscript()[:1]},
		})
		if err != nil {
			t.Fatalf("second feedback transition: %v", err)
		}
		want.Feedback = []domain.Feedback{fb1, fb2}
		want.Attempt = 0
		want.UpdatedAt = now.Add(2 * time.Minute)
		assertTask(t, &want, got)

		// SetTranscript with an empty transcript clears it; Result and
		// FailureReason are replaced.
		result := sampleResult(now.Add(3 * time.Minute))
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusRevising}, To: domain.StatusRevising,
			Now:   now.Add(3 * time.Minute),
			Patch: ports.TaskPatch{SetTranscript: true, Result: result, FailureReason: ptr("暫時錯誤")},
		})
		if err != nil {
			t.Fatalf("result transition: %v", err)
		}
		want.Transcript = nil
		want.Result = result
		want.FailureReason = "暫時錯誤"
		want.UpdatedAt = now.Add(3 * time.Minute)
		assertTask(t, &want, got)

		// A zero patch changes nothing but status and UpdatedAt.
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusRevising}, To: domain.StatusFailed,
			Now: now.Add(4 * time.Minute),
		})
		if err != nil {
			t.Fatalf("fail transition: %v", err)
		}
		want.Status = domain.StatusFailed
		want.UpdatedAt = now.Add(4 * time.Minute)
		want.ClosedAt = ptr(now.Add(4 * time.Minute))
		assertTask(t, &want, got)
		assertTask(t, &want, mustGet(t, b, task.ID))
	})

	t.Run("SelfTransitionKeepsLease", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusInProgress, created)
		task.Attempt = 1
		task.LeaseExpiresAt = ptr(now.Add(2 * time.Minute))
		mustCreate(t, b, task)
		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusInProgress,
			ExpectAttempt: ptr(1), Now: now,
			Patch: ports.TaskPatch{Transcript: sampleTranscript(), SetTranscript: true},
		})
		if err != nil {
			t.Fatalf("self transition: %v", err)
		}
		want := *task
		want.Transcript = sampleTranscript()
		want.UpdatedAt = now
		assertTask(t, &want, got)
	})

	t.Run("LeaseClearedOutsideInProgress", func(t *testing.T) {
		for _, to := range []domain.TaskStatus{domain.StatusDispatched, domain.StatusRevising, domain.StatusWaitingApproval, domain.StatusFailed} {
			t.Run(string(to), func(t *testing.T) {
				b := factory(t)
				task := newTask(domain.StatusInProgress, created)
				task.Attempt = 1
				task.LeaseExpiresAt = ptr(now.Add(time.Minute))
				mustCreate(t, b, task)
				got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
					TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: to, Now: now,
				})
				if err != nil {
					t.Fatalf("transition: %v", err)
				}
				if got.LeaseExpiresAt != nil || mustGet(t, b, task.ID).LeaseExpiresAt != nil {
					t.Fatalf("lease kept after moving to %s", to)
				}
				if got.Attempt != 1 {
					t.Fatalf("attempt changed to %d without patch", got.Attempt)
				}
			})
		}
	})

	t.Run("ClosedAt", func(t *testing.T) {
		b := factory(t)
		approved := newTask(domain.StatusApproved, created)
		mustCreate(t, b, approved)
		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: approved.ID, From: []domain.TaskStatus{domain.StatusApproved}, To: domain.StatusCompleted, Now: now,
		})
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		if !sameTimePtr(got.ClosedAt, &now) || !sameTime(got.UpdatedAt, now) {
			t.Fatalf("ClosedAt = %v, UpdatedAt = %v; want %v", got.ClosedAt, got.UpdatedAt, now)
		}

		open := newTask(domain.StatusWaitingApproval, created)
		open.Revision = 1
		mustCreate(t, b, open)
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: open.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusApproved, Now: now,
		})
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if got.ClosedAt != nil {
			t.Fatalf("ClosedAt set on non-terminal status: %v", got.ClosedAt)
		}
	})

	t.Run("AtomicEvent", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision = 1
		mustCreate(t, b, task)
		payload := json.RawMessage(`{"action":"approve","revision":1}`)
		_, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusApproved,
			ExpectRevision: ptr(1), Now: now,
			Event: &domain.TaskEvent{
				// TaskID, From, To and CreatedAt are the repository's to fill.
				TaskID: "bogus", From: domain.StatusFailed, To: domain.StatusFailed, CreatedAt: now.Add(-time.Hour),
				Type: domain.TaskEventActionReceived, Actor: demodata.EmpXiaoming, Payload: payload,
			},
		})
		if err != nil {
			t.Fatalf("transition: %v", err)
		}
		evs, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil || len(evs) != 1 {
			t.Fatalf("ListEvents = %v, %v; want one event", evs, err)
		}
		ev := evs[0]
		if ev.TaskID != task.ID || ev.Type != domain.TaskEventActionReceived || ev.From != domain.StatusWaitingApproval ||
			ev.To != domain.StatusApproved || ev.Actor != demodata.EmpXiaoming || !sameTime(ev.CreatedAt, now) ||
			!jsonEqual(ev.Payload, payload) || ev.ID == 0 {
			t.Fatalf("event = %s", dump(ev))
		}
	})

	t.Run("ApproveRace", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision = 1
		mustCreate(t, b, task)
		var errs [raceWorkers]error
		race(raceWorkers, func(i int) {
			_, errs[i] = b.Tasks.Transition(t.Context(), ports.TaskTransition{
				TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusApproved,
				ExpectRevision: ptr(1), Now: now.Add(time.Duration(i) * time.Second),
				Patch: ports.TaskPatch{BumpAttempt: true},
				Event: &domain.TaskEvent{Type: domain.TaskEventActionReceived, Actor: demodata.EmpXiaoming},
			})
		})
		wins := 0
		for i, err := range errs {
			switch {
			case err == nil:
				wins++
			case !errors.Is(err, ports.ErrConflict):
				t.Fatalf("worker %d: %v, want ErrConflict", i, err)
			}
		}
		if wins != 1 {
			t.Fatalf("%d transitions succeeded, want exactly 1", wins)
		}
		got := mustGet(t, b, task.ID)
		if got.Status != domain.StatusApproved || got.Attempt != 1 {
			t.Fatalf("status %s attempt %d after race", got.Status, got.Attempt)
		}
		if evs, err := b.Tasks.ListEvents(t.Context(), task.ID); err != nil || len(evs) != 1 {
			t.Fatalf("race recorded %d events (%v), want 1", len(evs), err)
		}
	})
}

func runClaim(t *testing.T, factory Factory) {
	created := Today.Add(-time.Hour)
	now := Today
	const lease = 5 * time.Minute

	for _, status := range []domain.TaskStatus{domain.StatusDispatched, domain.StatusRevising} {
		t.Run("From"+string(status), func(t *testing.T) {
			b := factory(t)
			task := newTask(status, created)
			task.Attempt = 1
			mustCreate(t, b, task)
			got, err := b.Tasks.Claim(t.Context(), task.ID, now, lease)
			if err != nil {
				t.Fatalf("Claim: %v", err)
			}
			want := *task
			want.Status = domain.StatusInProgress
			want.Attempt = 2
			want.LeaseExpiresAt = ptr(now.Add(lease))
			want.UpdatedAt = now
			assertTask(t, &want, got)
			assertTask(t, &want, mustGet(t, b, task.ID))

			evs, err := b.Tasks.ListEvents(t.Context(), task.ID)
			if err != nil || len(evs) != 1 {
				t.Fatalf("ListEvents = %v, %v; want one claim event", evs, err)
			}
			if ev := evs[0]; ev.Type != domain.TaskEventClaimed || ev.TaskID != task.ID || ev.From != status ||
				ev.To != domain.StatusInProgress || !sameTime(ev.CreatedAt, now) || ev.Actor == "" {
				t.Fatalf("claim event = %s", dump(ev))
			}
		})
	}

	t.Run("NotClaimable", func(t *testing.T) {
		for _, status := range []domain.TaskStatus{
			domain.StatusWaitingApproval, domain.StatusRevisionRequested, domain.StatusApproved,
			domain.StatusCompleted, domain.StatusFailed,
		} {
			t.Run(string(status), func(t *testing.T) {
				b := factory(t)
				task := newTask(status, created)
				mustCreate(t, b, task)
				before := mustGet(t, b, task.ID)
				_, err := b.Tasks.Claim(t.Context(), task.ID, now, lease)
				expectErr(t, "Claim", err, ports.ErrConflict)
				assertTask(t, before, mustGet(t, b, task.ID))
				if evs, _ := b.Tasks.ListEvents(t.Context(), task.ID); len(evs) != 0 {
					t.Fatalf("failed claim recorded %d events", len(evs))
				}
			})
		}
	})

	t.Run("Missing", func(t *testing.T) {
		b := factory(t)
		_, err := b.Tasks.Claim(t.Context(), domain.NewID(), now, lease)
		expectErr(t, "Claim(missing)", err, ports.ErrNotFound)
	})

	t.Run("Lease", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusDispatched, created)
		mustCreate(t, b, task)
		first, err := b.Tasks.Claim(t.Context(), task.ID, now, lease)
		if err != nil || first.Attempt != 1 {
			t.Fatalf("first claim = %+v, %v", first, err)
		}
		// Still leased one microsecond before expiry.
		_, err = b.Tasks.Claim(t.Context(), task.ID, now.Add(lease-time.Microsecond), lease)
		expectErr(t, "Claim(unexpired)", err, ports.ErrConflict)

		// Expired exactly at now: claimable.
		takeover := now.Add(lease)
		second, err := b.Tasks.Claim(t.Context(), task.ID, takeover, lease)
		if err != nil {
			t.Fatalf("takeover claim: %v", err)
		}
		if second.Attempt != 2 || !sameTimePtr(second.LeaseExpiresAt, ptr(takeover.Add(lease))) || second.Status != domain.StatusInProgress {
			t.Fatalf("takeover = %s", dump(second))
		}
		evs, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil || len(evs) != 2 || evs[1].From != domain.StatusInProgress || evs[1].Type != domain.TaskEventClaimed {
			t.Fatalf("events after takeover = %s, %v", dump(evs), err)
		}
	})

	t.Run("ExpectAttemptFencing", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusDispatched, created)
		mustCreate(t, b, task)
		stale, err := b.Tasks.Claim(t.Context(), task.ID, now, lease)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		fresh, err := b.Tasks.Claim(t.Context(), task.ID, now.Add(2*lease), lease)
		if err != nil {
			t.Fatalf("takeover: %v", err)
		}
		draftTr := func(attempt int, at time.Time) ports.TaskTransition {
			return ports.TaskTransition{
				TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusWaitingApproval,
				ExpectAttempt: ptr(attempt), Now: at,
				Patch: ports.TaskPatch{Draft: sampleDraft("草稿"), BumpRevision: true, ResetAttempt: true},
			}
		}
		_, err = b.Tasks.Transition(t.Context(), draftTr(stale.Attempt, now.Add(2*lease+time.Second)))
		expectErr(t, "fenced-off worker", err, ports.ErrConflict)
		got, err := b.Tasks.Transition(t.Context(), draftTr(fresh.Attempt, now.Add(2*lease+2*time.Second)))
		if err != nil {
			t.Fatalf("current worker: %v", err)
		}
		if got.Revision != 1 || got.Attempt != 0 || got.LeaseExpiresAt != nil {
			t.Fatalf("after draft = %s", dump(got))
		}
	})

	t.Run("ClaimRace", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusDispatched, created)
		mustCreate(t, b, task)
		var errs [raceWorkers]error
		race(raceWorkers, func(i int) {
			_, errs[i] = b.Tasks.Claim(t.Context(), task.ID, now, lease)
		})
		wins := 0
		for i, err := range errs {
			switch {
			case err == nil:
				wins++
			case !errors.Is(err, ports.ErrConflict):
				t.Fatalf("worker %d: %v, want ErrConflict", i, err)
			}
		}
		if wins != 1 {
			t.Fatalf("%d claims succeeded, want exactly 1", wins)
		}
		if got := mustGet(t, b, task.ID); got.Attempt != 1 {
			t.Fatalf("attempt = %d after race, want 1", got.Attempt)
		}
	})
}

func runTaskQueries(t *testing.T, factory Factory) {
	t.Run("LatestAwaitingFeedback", func(t *testing.T) {
		b := factory(t)
		mk := func(assignee string, status domain.TaskStatus, createdMin, updatedMin int) *domain.Task {
			task := newTask(status, Today.Add(time.Duration(createdMin)*time.Minute))
			task.AssigneeID = assignee
			task.UpdatedAt = Today.Add(time.Duration(updatedMin) * time.Minute)
			mustCreate(t, b, task)
			return task
		}
		// Most recently *updated*, not created.
		mk(demodata.EmpXiaoming, domain.StatusRevisionRequested, -50, -40)
		want := mk(demodata.EmpXiaoming, domain.StatusRevisionRequested, -60, -10)
		mk(demodata.EmpXiaoming, domain.StatusRevisionRequested, -20, -20)
		mk(demodata.EmpXiaoming, domain.StatusWaitingApproval, -5, -1)
		hers := mk(demodata.EmpXiaohua, domain.StatusRevisionRequested, -3, -2)

		got, err := b.Tasks.LatestAwaitingFeedback(t.Context(), demodata.EmpXiaoming)
		if err != nil || got.ID != want.ID {
			t.Fatalf("LatestAwaitingFeedback(xiaoming) = %v, %v; want %s", got, err, want.ID)
		}
		got, err = b.Tasks.LatestAwaitingFeedback(t.Context(), demodata.EmpXiaohua)
		if err != nil || got.ID != hers.ID {
			t.Fatalf("LatestAwaitingFeedback(xiaohua) = %v, %v; want %s", got, err, hers.ID)
		}
		_, err = b.Tasks.LatestAwaitingFeedback(t.Context(), demodata.EmpAjie)
		expectErr(t, "LatestAwaitingFeedback(ajie)", err, ports.ErrNotFound)
	})

	t.Run("MarkCardDelivered", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, Today)
		task.Revision = 3
		mustCreate(t, b, task)
		for _, step := range []struct{ mark, want int }{{2, 2}, {1, 2}, {2, 2}, {0, 2}, {3, 3}} {
			if err := b.Tasks.MarkCardDelivered(t.Context(), task.ID, step.mark); err != nil {
				t.Fatalf("MarkCardDelivered(%d): %v", step.mark, err)
			}
			if got := mustGet(t, b, task.ID).CardDeliveredRevision; got != step.want {
				t.Fatalf("after marking %d: CardDeliveredRevision = %d, want %d", step.mark, got, step.want)
			}
		}
		expectErr(t, "MarkCardDelivered(missing)", b.Tasks.MarkCardDelivered(t.Context(), domain.NewID(), 1), ports.ErrNotFound)
	})

	t.Run("MarkClosureNotified", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusCompleted, Today)
		task.ClosedAt = ptr(Today)
		mustCreate(t, b, task)
		first := Today.Add(time.Minute)
		for _, at := range []time.Time{first, Today.Add(time.Hour), Today.Add(-time.Hour)} {
			if err := b.Tasks.MarkClosureNotified(t.Context(), task.ID, at); err != nil {
				t.Fatalf("MarkClosureNotified(%v): %v", at, err)
			}
			if got := mustGet(t, b, task.ID).ClosureNotifiedAt; !sameTimePtr(got, &first) {
				t.Fatalf("ClosureNotifiedAt = %v, want %v", got, first)
			}
		}
		expectErr(t, "MarkClosureNotified(missing)", b.Tasks.MarkClosureNotified(t.Context(), domain.NewID(), first), ports.ErrNotFound)
	})

	t.Run("List", func(t *testing.T) {
		b := factory(t)
		mk := func(assigner, assignee string, status domain.TaskStatus, minute int) string {
			task := newTask(status, Today.Add(time.Duration(minute)*time.Minute))
			task.AssignerID, task.AssigneeID = assigner, assignee
			mustCreate(t, b, task)
			return task.ID
		}
		t1 := mk(demodata.EmpBoss, demodata.EmpXiaoming, domain.StatusDispatched, 1)
		t2 := mk(demodata.EmpBoss, demodata.EmpXiaohua, domain.StatusWaitingApproval, 2)
		t3 := mk(demodata.EmpMeiling, demodata.EmpAjie, domain.StatusCompleted, 3)
		t4 := mk(demodata.EmpBoss, demodata.EmpXiaoming, domain.StatusCompleted, 4)
		t5 := mk(demodata.EmpBoss, demodata.EmpMeiling, domain.StatusFailed, 5)

		cases := []struct {
			name   string
			filter ports.TaskFilter
			want   []string
		}{
			{"All", ports.TaskFilter{}, []string{t5, t4, t3, t2, t1}},
			{"Assigner", ports.TaskFilter{AssignerID: demodata.EmpBoss}, []string{t5, t4, t2, t1}},
			{"Assignee", ports.TaskFilter{AssigneeID: demodata.EmpXiaoming}, []string{t4, t1}},
			{"Statuses", ports.TaskFilter{Statuses: []domain.TaskStatus{domain.StatusCompleted, domain.StatusFailed}}, []string{t5, t4, t3}},
			{"Combined", ports.TaskFilter{AssignerID: demodata.EmpBoss, Statuses: []domain.TaskStatus{domain.StatusCompleted}}, []string{t4}},
			{"Limit", ports.TaskFilter{AssignerID: demodata.EmpBoss, Limit: 2}, []string{t5, t4}},
			{"NoMatch", ports.TaskFilter{AssigneeID: demodata.EmpBoss}, nil},
		}
		for _, c := range cases {
			got, err := b.Tasks.List(t.Context(), c.filter)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			ids := make([]string, len(got))
			for i, task := range got {
				ids[i] = task.ID
			}
			if !stringsEqual(ids, c.want) {
				t.Errorf("%s: List = %v, want %v", c.name, ids, c.want)
			}
		}
		// List returns full tasks.
		all, _ := b.Tasks.List(t.Context(), ports.TaskFilter{Limit: 1})
		if len(all) != 1 {
			t.Fatal("List(limit 1) returned no task")
		}
		assertTask(t, mustGet(t, b, t5), &all[0])
	})

	t.Run("ListNeedingAttention", func(t *testing.T) {
		b := factory(t)
		now := Today
		const grace = 5 * time.Minute
		cutoff := now.Add(-grace)

		// CreatedAt follows UpdatedAt so "oldest first" is unambiguous.
		mk := func(status domain.TaskStatus, updated time.Time, edit func(*domain.Task)) string {
			task := newTask(status, updated.Add(-time.Hour))
			task.UpdatedAt = updated
			if edit != nil {
				edit(task)
			}
			mustCreate(t, b, task)
			return task.ID
		}
		lease := func(at time.Time) func(*domain.Task) {
			return func(task *domain.Task) { task.Attempt = 1; task.LeaseExpiresAt = ptr(at) }
		}
		card := func(rev, delivered int) func(*domain.Task) {
			return func(task *domain.Task) { task.Revision = rev; task.CardDeliveredRevision = delivered }
		}
		closed := func(notified bool) func(*domain.Task) {
			return func(task *domain.Task) {
				task.ClosedAt = ptr(task.UpdatedAt)
				if notified {
					task.ClosureNotifiedAt = ptr(task.UpdatedAt.Add(time.Second))
				}
			}
		}

		expired := mk(domain.StatusInProgress, cutoff.Add(-30*time.Minute), lease(now.Add(-time.Second)))
		dispatched := mk(domain.StatusDispatched, cutoff.Add(-20*time.Minute), nil)
		revising := mk(domain.StatusRevising, cutoff.Add(-10*time.Minute), nil)
		waiting := mk(domain.StatusWaitingApproval, cutoff.Add(-8*time.Minute), card(2, 1))
		approved := mk(domain.StatusApproved, cutoff.Add(-6*time.Minute), nil)
		completed := mk(domain.StatusCompleted, cutoff.Add(-4*time.Minute), closed(false))
		failed := mk(domain.StatusFailed, cutoff.Add(-2*time.Minute), closed(false))
		boundary := mk(domain.StatusDispatched, cutoff, nil)
		expiredNow := mk(domain.StatusInProgress, now.Add(-time.Minute), lease(now))

		// None of these need attention.
		mk(domain.StatusDispatched, cutoff.Add(time.Microsecond), nil)
		mk(domain.StatusApproved, now, nil)
		mk(domain.StatusInProgress, cutoff.Add(-time.Hour), lease(now.Add(time.Microsecond)))
		mk(domain.StatusWaitingApproval, cutoff.Add(-time.Hour), card(2, 2))
		mk(domain.StatusWaitingApproval, cutoff.Add(time.Second), card(2, 1))
		mk(domain.StatusCompleted, cutoff.Add(-time.Hour), closed(true))
		mk(domain.StatusFailed, cutoff.Add(time.Second), closed(false))
		mk(domain.StatusRevisionRequested, cutoff.Add(-time.Hour), card(1, 1))

		want := []string{expired, dispatched, revising, waiting, approved, completed, failed, boundary, expiredNow}
		got, err := b.Tasks.ListNeedingAttention(t.Context(), now, grace, 100)
		if err != nil || !stringsEqual(got, want) {
			t.Fatalf("ListNeedingAttention = %v, %v\nwant %v", got, err, want)
		}
		got, err = b.Tasks.ListNeedingAttention(t.Context(), now, grace, 3)
		if err != nil || !stringsEqual(got, want[:3]) {
			t.Fatalf("ListNeedingAttention(limit 3) = %v, %v; want %v", got, err, want[:3])
		}
	})
}

func runEvents(t *testing.T, factory Factory) {
	t.Run("AppendAndList", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusDispatched, Today)
		other := newTask(domain.StatusDispatched, Today)
		mustCreate(t, b, task)
		mustCreate(t, b, other)

		in := []domain.TaskEvent{
			{TaskID: task.ID, Type: domain.TaskEventCreated, To: domain.StatusDispatched, Actor: demodata.EmpBoss,
				Payload: json.RawMessage(`{"request":"整理報價"}`), CreatedAt: Today},
			{TaskID: other.ID, Type: domain.TaskEventCreated, Actor: demodata.EmpBoss, CreatedAt: Today.Add(time.Second)},
			{TaskID: task.ID, Type: domain.TaskEventToolCalled, Actor: domain.ActorAgent,
				Payload: json.RawMessage(`{"tool":"crm_search_quotes","ok":true}`), CreatedAt: Today.Add(2 * time.Second)},
			{TaskID: task.ID, Type: domain.TaskEventStatusChanged, From: domain.StatusDispatched, To: domain.StatusFailed,
				Actor: domain.ActorSystem, CreatedAt: Today.Add(3 * time.Second)},
		}
		for _, ev := range in {
			if err := b.Tasks.AppendEvent(t.Context(), ev); err != nil {
				t.Fatalf("AppendEvent: %v", err)
			}
		}
		got, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil || len(got) != 3 {
			t.Fatalf("ListEvents = %s, %v; want 3 events", dump(got), err)
		}
		for i, want := range []domain.TaskEvent{in[0], in[2], in[3]} {
			ev := got[i]
			if ev.TaskID != want.TaskID || ev.Type != want.Type || ev.From != want.From || ev.To != want.To ||
				ev.Actor != want.Actor || !jsonEqual(ev.Payload, want.Payload) || !sameTime(ev.CreatedAt, want.CreatedAt) {
				t.Errorf("event %d = %s, want %s", i, dump(ev), dump(want))
			}
			if ev.ID <= 0 || (i > 0 && ev.ID <= got[i-1].ID) {
				t.Errorf("event IDs not increasing: %s", dump(got))
			}
		}
		if got, err := b.Tasks.ListEvents(t.Context(), other.ID); err != nil || len(got) != 1 {
			t.Fatalf("ListEvents(other) = %d, %v; want 1", len(got), err)
		}
		if got, err := b.Tasks.ListEvents(t.Context(), domain.NewID()); err != nil || len(got) != 0 {
			t.Fatalf("ListEvents(unknown) = %v, %v; want empty", got, err)
		}
	})

	t.Run("DefaultCreatedAt", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusDispatched, Today)
		mustCreate(t, b, task)
		if err := b.Tasks.AppendEvent(t.Context(), domain.TaskEvent{TaskID: task.ID, Type: domain.TaskEventNotified, Actor: domain.ActorSystem}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
		got, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil || len(got) != 1 || got[0].CreatedAt.IsZero() {
			t.Fatalf("ListEvents = %s, %v; want one event with CreatedAt set", dump(got), err)
		}
	})

	t.Run("InterleavedWithTransitions", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusDispatched, Today)
		mustCreate(t, b, task)
		if err := b.Tasks.AppendEvent(t.Context(), domain.TaskEvent{TaskID: task.ID, Type: domain.TaskEventCreated, Actor: demodata.EmpBoss, CreatedAt: Today}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Tasks.Claim(t.Context(), task.ID, Today.Add(time.Second), time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := b.Tasks.AppendEvent(t.Context(), domain.TaskEvent{TaskID: task.ID, Type: domain.TaskEventToolCalled, Actor: domain.ActorAgent, CreatedAt: Today.Add(2 * time.Second)}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusWaitingApproval,
			Now: Today.Add(3 * time.Second), Patch: ports.TaskPatch{Draft: sampleDraft("草稿"), BumpRevision: true},
			Event: &domain.TaskEvent{Type: domain.TaskEventDraftSubmitted, Actor: domain.ActorAgent},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		types := make([]string, len(got))
		for i, ev := range got {
			types[i] = ev.Type
		}
		want := []string{domain.TaskEventCreated, domain.TaskEventClaimed, domain.TaskEventToolCalled, domain.TaskEventDraftSubmitted}
		if !stringsEqual(types, want) {
			t.Fatalf("event types = %v, want %v", types, want)
		}
	})
}
