package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/storagetest"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func newDemo() *Backend {
	return NewDemoBackend(storagetest.Today, fixedClock{storagetest.Today})
}

func TestConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storagetest.Backend {
		b := newDemo()
		return storagetest.Backend{
			Tasks:         b.Tasks,
			Employees:     b.Employees,
			Inbox:         b.Inbox,
			Conversations: b.Conversations,
			CRM:           b.CRM,
			Calendar:      b.Calendar,
			SetEmployeeActive: func(ctx context.Context, id string, active bool) error {
				e, err := b.Employees.Get(ctx, id)
				if err != nil {
					return err
				}
				e.Active = active
				return b.Employees.Upsert(*e)
			},
			AddQuotes: func(ctx context.Context, quotes ...domain.Quote) error {
				b.CRM.AddQuotes(quotes...)
				return ctx.Err()
			},
			Reseed: func(ctx context.Context, today time.Time) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return b.RefreshDemoData(today)
			},
		}
	})
}

func richTask() *domain.Task {
	now := storagetest.Today
	lease := now.Add(time.Minute)
	return &domain.Task{
		ID: domain.NewID(), Title: "任務", AssignerID: demodata.EmpBoss, AssigneeID: demodata.EmpXiaoming,
		Status: domain.StatusInProgress, Revision: 1, Attempt: 1, LeaseExpiresAt: &lease,
		Draft: &domain.Draft{
			Summary:          "摘要",
			Sections:         []domain.CardSection{{Title: "重點", Items: []string{"a", "b"}}},
			Meeting:          &domain.MeetingProposal{Title: "會議", Attendees: []string{"王小明"}},
			AlternativeSlots: []domain.TimeSlot{{Start: now, End: now.Add(time.Hour)}},
			Notes:            "備註",
			PlannedActions:   []domain.PlannedAction{{Tool: "t", Arguments: json.RawMessage(`{"a":1}`)}},
		},
		Feedback: []domain.Feedback{{Revision: 1, Text: "回饋"}},
		Transcript: []domain.ChatMessage{{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{
			{ID: "c1", Name: "n", Extra: json.RawMessage(`{"sig":"s"}`)},
		}}},
		Result:            &domain.TaskResult{Actions: []domain.ActionResult{{Tool: "t", Output: json.RawMessage(`{"ok":true}`)}}},
		ReportDeliveredAt: &now, DeliveryFailedSince: &now, DeliveryFailures: 2, ClosureClaimedUntil: &lease,
		CreatedAt: now, UpdatedAt: now,
	}
}

// scribble mutates every reachable piece of mutable memory of t.
func scribble(t *domain.Task) {
	t.Title = "x"
	t.Draft.Summary = "x"
	t.Draft.Sections[0].Items[0] = "x"
	t.Draft.Meeting.Attendees[0] = "x"
	t.Draft.PlannedActions[0].Arguments[1] = 'X'
	t.Feedback[0].Text = "x"
	t.Transcript[0].ToolCalls[0].Name = "x"
	t.Transcript[0].ToolCalls[0].Extra[1] = 'X'
	t.Draft.AlternativeSlots[0].Start = time.Time{}
	if t.ReportDeliveredAt != nil {
		*t.ReportDeliveredAt = time.Time{}
	}
	if t.DeliveryFailedSince != nil {
		*t.DeliveryFailedSince = time.Time{}
	}
	if t.ClosureClaimedUntil != nil {
		*t.ClosureClaimedUntil = time.Time{}
	}
	t.Result.Actions[0].Output[1] = 'X'
	if t.LeaseExpiresAt != nil {
		*t.LeaseExpiresAt = time.Time{}
	}
}

func assertPristine(t *testing.T, got *domain.Task) {
	t.Helper()
	want := richTask()
	ok := got.Title == want.Title && got.Draft.Summary == "摘要" && got.Draft.Sections[0].Items[0] == "a" &&
		got.Draft.Meeting.Attendees[0] == "王小明" && string(got.Draft.PlannedActions[0].Arguments) == `{"a":1}` &&
		got.Feedback[0].Text == "回饋" && got.Transcript[0].ToolCalls[0].Name == "n" &&
		string(got.Transcript[0].ToolCalls[0].Extra) == `{"sig":"s"}` &&
		got.Draft.AlternativeSlots[0].Start.Equal(want.Draft.AlternativeSlots[0].Start) &&
		got.ReportDeliveredAt.Equal(*want.ReportDeliveredAt) && got.DeliveryFailedSince.Equal(*want.DeliveryFailedSince) &&
		string(got.Result.Actions[0].Output) == `{"ok":true}` &&
		(got.ClosureClaimedUntil == nil || got.ClosureClaimedUntil.Equal(*want.ClosureClaimedUntil)) &&
		(got.LeaseExpiresAt == nil || got.LeaseExpiresAt.Equal(*want.LeaseExpiresAt))
	if !ok {
		t.Fatalf("stored task was modified through an alias: %+v", got)
	}
}

func TestTaskDeepCopy(t *testing.T) {
	ctx := t.Context()
	repo := NewTaskRepository()

	in := richTask()
	if _, err := repo.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	scribble(in)
	got, err := repo.Get(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertPristine(t, got)

	scribble(got)
	again, _ := repo.Get(ctx, in.ID)
	assertPristine(t, again)

	list, _ := repo.List(ctx, ports.TaskFilter{})
	scribble(&list[0])
	again, _ = repo.Get(ctx, in.ID)
	assertPristine(t, again)

	// Dedup hit returns a copy, too.
	keyed := richTask()
	keyed.DedupKey = "k"
	if _, err := repo.Create(ctx, keyed); err != nil {
		t.Fatal(err)
	}
	dup := richTask()
	dup.DedupKey = "k"
	if created, err := repo.Create(ctx, dup); err != nil || created {
		t.Fatalf("dup create = %v, %v", created, err)
	}
	scribble(dup)
	again, _ = repo.Get(ctx, keyed.ID)
	assertPristine(t, again)

	// Patch values are copied in; the returned task is a copy.
	patch := richTask()
	tr, err := repo.Transition(ctx, ports.TaskTransition{
		TaskID: in.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusInProgress, Now: storagetest.Today,
		Patch: ports.TaskPatch{Draft: patch.Draft, Transcript: patch.Transcript, SetTranscript: true, Result: patch.Result},
	})
	if err != nil {
		t.Fatal(err)
	}
	scribble(patch)
	scribble(tr)
	again, _ = repo.Get(ctx, in.ID)
	assertPristine(t, again)

	claimed, err := repo.Claim(ctx, keyed.ID, storagetest.Today.Add(time.Hour), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	*claimed.LeaseExpiresAt = time.Time{}
	again, _ = repo.Get(ctx, keyed.ID)
	if !again.LeaseExpiresAt.Equal(storagetest.Today.Add(time.Hour + time.Minute)) {
		t.Fatalf("lease aliased: %v", again.LeaseExpiresAt)
	}
}

func TestEventDeepCopy(t *testing.T) {
	ctx := t.Context()
	repo := NewTaskRepository()
	task := richTask()
	if _, err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"a":1}`)
	if err := repo.AppendEvent(ctx, domain.TaskEvent{TaskID: task.ID, Type: "t", Payload: payload, CreatedAt: storagetest.Today}); err != nil {
		t.Fatal(err)
	}
	payload[1] = 'X'
	evs, _ := repo.ListEvents(ctx, task.ID)
	evs[0].Payload[2] = 'Y'
	evs, _ = repo.ListEvents(ctx, task.ID)
	if string(evs[0].Payload) != `{"a":1}` {
		t.Fatalf("payload aliased: %s", evs[0].Payload)
	}

	ev := &domain.TaskEvent{Type: "t", Payload: json.RawMessage(`{"b":2}`)}
	if _, err := repo.Transition(ctx, ports.TaskTransition{
		TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusInProgress, Event: ev,
		Now: storagetest.Today.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	ev.Payload[1] = 'X'
	evs, _ = repo.ListEvents(ctx, task.ID)
	if string(evs[1].Payload) != `{"b":2}` {
		t.Fatalf("transition event payload aliased: %s", evs[1].Payload)
	}
}

func TestDirectoryAndGatewayDeepCopy(t *testing.T) {
	ctx := t.Context()
	b := newDemo()

	e, _ := b.Employees.Get(ctx, demodata.EmpXiaoming)
	e.Aliases[0] = "x"
	subs, _ := b.Employees.ListSubordinates(ctx, demodata.EmpBoss)
	subs[0].Aliases[0] = "x"
	found, _ := b.Employees.FindByIdentity(ctx, domain.ChannelMock, demodata.MockMeiling)
	found.Aliases[0] = "x"
	for _, id := range []string{demodata.EmpXiaoming, demodata.EmpMeiling} {
		got, _ := b.Employees.Get(ctx, id)
		if got.Aliases[0] == "x" {
			t.Fatalf("aliases of %s aliased", id)
		}
	}
	emp := demodata.Employees()[0]
	if err := b.Employees.Upsert(emp); err != nil {
		t.Fatal(err)
	}
	emp.Aliases[0] = "x"
	if got, _ := b.Employees.Get(ctx, emp.ID); got.Aliases[0] == "x" {
		t.Fatal("upsert input aliased")
	}
	ids, _ := b.Employees.ListIdentities(ctx, demodata.EmpBoss)
	ids[0].ExternalUserID = "x"
	if again, _ := b.Employees.ListIdentities(ctx, demodata.EmpBoss); again[0].ExternalUserID != demodata.MockBoss {
		t.Fatal("identities aliased")
	}

	quotes := demodata.Quotes(storagetest.Today)
	b.CRM.ReplaceQuotes(quotes)
	quotes[0].Items[0].Name = "x"
	got, _ := b.CRM.SearchQuotes(ctx, domain.QuoteQuery{Customer: "大安"})
	got[0].Items[0].Name = "x"
	got, _ = b.CRM.SearchQuotes(ctx, domain.QuoteQuery{Customer: "大安"})
	for _, q := range got {
		if q.Items[0].Name == "x" {
			t.Fatal("quote items aliased")
		}
	}

	wed := demodata.NextWeekStart(storagetest.Today).AddDate(0, 0, 2)
	in := domain.Meeting{OwnerID: demodata.EmpXiaoming, Title: "m", Start: demodata.At(wed, "18:00"), End: demodata.At(wed, "19:00"), Attendees: []string{"a"}}
	m, _, err := b.Calendar.CreateMeeting(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	in.Attendees[0] = "x"
	m.Attendees[0] = "x"
	listed, _ := b.Calendar.ListMeetings(ctx, demodata.EmpXiaoming, in.Start, in.End)
	listed[0].Attendees[0] = "x"
	listed, _ = b.Calendar.ListMeetings(ctx, demodata.EmpXiaoming, in.Start, in.End)
	if listed[0].Attendees[0] != "a" {
		t.Fatal("meeting attendees aliased")
	}
}

func TestCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b := newDemo()
	task := richTask()
	now := storagetest.Today

	errs := map[string]error{}
	_, errs["Create"] = b.Tasks.Create(ctx, task)
	_, errs["Get"] = b.Tasks.Get(ctx, "x")
	_, errs["Transition"] = b.Tasks.Transition(ctx, ports.TaskTransition{TaskID: "x"})
	_, errs["Claim"] = b.Tasks.Claim(ctx, "x", now, time.Minute)
	_, errs["LatestAwaitingFeedback"] = b.Tasks.LatestAwaitingFeedback(ctx, "x")
	errs["MarkCardDelivered"] = b.Tasks.MarkCardDelivered(ctx, "x", 1)
	errs["MarkClosureNotified"] = b.Tasks.MarkClosureNotified(ctx, "x", now)
	errs["MarkReportDelivered"] = b.Tasks.MarkReportDelivered(ctx, "x", now)
	_, errs["RecordDeliveryFailure"] = b.Tasks.RecordDeliveryFailure(ctx, "x", domain.StatusCompleted, 0, now)
	_, errs["ClaimClosure"] = b.Tasks.ClaimClosure(ctx, "x", now, time.Minute)
	errs["ReleaseClosure"] = b.Tasks.ReleaseClosure(ctx, "x", now)
	_, errs["List"] = b.Tasks.List(ctx, ports.TaskFilter{})
	_, errs["ListNeedingAttention"] = b.Tasks.ListNeedingAttention(ctx, now, time.Minute, 1)
	errs["AppendEvent"] = b.Tasks.AppendEvent(ctx, domain.TaskEvent{TaskID: "x"})
	_, errs["ListEvents"] = b.Tasks.ListEvents(ctx, "x")
	_, errs["Employees.Get"] = b.Employees.Get(ctx, demodata.EmpBoss)
	_, errs["FindByIdentity"] = b.Employees.FindByIdentity(ctx, domain.ChannelMock, demodata.MockBoss)
	_, errs["ListSubordinates"] = b.Employees.ListSubordinates(ctx, demodata.EmpBoss)
	_, errs["ListIdentities"] = b.Employees.ListIdentities(ctx, demodata.EmpBoss)
	errs["BindIdentity"] = b.Employees.BindIdentity(ctx, demodata.MockIdentities()[0])
	_, errs["Record"] = b.Inbox.Record(ctx, domain.IncomingEvent{ID: "e", Channel: domain.ChannelMock}, now)
	errs["MarkProcessed"] = b.Inbox.MarkProcessed(ctx, domain.ChannelMock, "e", now)
	_, errs["ClaimStale"] = b.Inbox.ClaimStale(ctx, now, time.Minute, 1)
	_, errs["StartProcessing"] = b.Inbox.StartProcessing(ctx, domain.ChannelMock, "e", 1, now, time.Minute)
	errs["StopProcessing"] = b.Inbox.StopProcessing(ctx, domain.ChannelMock, "e", 1)
	errs["Release"] = b.Inbox.Release(ctx, domain.ChannelMock, "e")
	_, errs["Purge"] = b.Inbox.Purge(ctx, now)
	errs["AppendTurns"] = b.Conversations.AppendTurns(ctx, domain.ConversationTurn{EmployeeID: demodata.EmpBoss, Role: domain.ChatRoleUser})
	_, errs["RecentTurns"] = b.Conversations.RecentTurns(ctx, demodata.EmpBoss, time.Time{}, 1)
	_, errs["Conversations.Purge"] = b.Conversations.Purge(ctx, now)
	_, errs["SearchQuotes"] = b.CRM.SearchQuotes(ctx, domain.QuoteQuery{})
	_, errs["ListMeetings"] = b.Calendar.ListMeetings(ctx, demodata.EmpXiaoming, now, now.Add(time.Hour))
	_, _, errs["CreateMeeting"] = b.Calendar.CreateMeeting(ctx, domain.Meeting{OwnerID: "x", Start: now, End: now.Add(time.Hour)})
	errs["Ping"] = Pinger{}.Ping(ctx)
	for name, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s with cancelled ctx: %v, want context.Canceled", name, err)
		}
	}
	if _, err := b.Tasks.Get(t.Context(), task.ID); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("Create with cancelled ctx stored the task: %v", err)
	}
	if err := (Pinger{}).Ping(t.Context()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestTaskRepositoryEdgeCases(t *testing.T) {
	ctx := t.Context()
	repo := NewTaskRepository()

	if _, err := repo.Create(ctx, nil); err == nil {
		t.Fatal("Create(nil) succeeded")
	}
	bare := &domain.Task{Title: "bare"}
	if created, err := repo.Create(ctx, bare); err != nil || !created {
		t.Fatalf("Create(bare) = %v, %v", created, err)
	}
	if bare.ID == "" || bare.CreatedAt.IsZero() || !bare.UpdatedAt.Equal(bare.CreatedAt) || bare.Status != domain.StatusDispatched {
		t.Fatalf("defaults not applied: %+v", bare)
	}
	dup := &domain.Task{ID: bare.ID}
	if _, err := repo.Create(ctx, dup); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("Create(duplicate id) = %v, want ErrConflict", err)
	}
	if _, err := repo.Transition(ctx, ports.TaskTransition{TaskID: bare.ID, To: domain.StatusInProgress}); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("Transition(no From) = %v, want ErrConflict", err)
	}
	if err := repo.AppendEvent(ctx, domain.TaskEvent{TaskID: "missing"}); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("AppendEvent(missing task) = %v, want ErrNotFound", err)
	}
	// An IN_PROGRESS task without a lease is not claimable.
	noLease := &domain.Task{Status: domain.StatusInProgress, CreatedAt: storagetest.Today}
	if _, err := repo.Create(ctx, noLease); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Claim(ctx, noLease.ID, storagetest.Today, time.Minute); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("Claim(no lease) = %v, want ErrConflict", err)
	}

	// A limit of zero means no limit.
	fresh := NewTaskRepository()
	for i := range 3 {
		task := &domain.Task{Status: domain.StatusDispatched, CreatedAt: storagetest.Today.Add(time.Duration(i) * time.Minute)}
		if _, err := fresh.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := fresh.ListNeedingAttention(ctx, storagetest.Today.Add(time.Hour), 0, 0)
	if err != nil || len(ids) != 3 {
		t.Fatalf("ListNeedingAttention(no limit) = %v, %v", ids, err)
	}
}

func TestEmployeeRepositoryEdgeCases(t *testing.T) {
	ctx := t.Context()
	repo := NewEmployeeRepository()
	if err := repo.Upsert(domain.Employee{}); err == nil {
		t.Fatal("Upsert(empty id) succeeded")
	}
	// A reporting cycle must not hang the walk.
	for _, e := range []domain.Employee{
		{ID: "a", Name: "甲", ManagerID: "b", Active: true},
		{ID: "b", Name: "乙", ManagerID: "a", Active: true},
	} {
		if err := repo.Upsert(e); err != nil {
			t.Fatal(err)
		}
	}
	subs, err := repo.ListSubordinates(ctx, "a")
	if err != nil || len(subs) != 1 || subs[0].ID != "b" {
		t.Fatalf("ListSubordinates(cycle) = %v, %v", subs, err)
	}
	if err := repo.BindIdentity(ctx, domain.Identity{EmployeeID: "a", Channel: domain.ChannelMock}); err == nil {
		t.Fatal("BindIdentity without external id succeeded")
	}
	// An identity of an employee that disappeared from the directory does
	// not resolve.
	if err := repo.BindIdentity(ctx, domain.Identity{EmployeeID: "a", Channel: domain.ChannelMock, ExternalUserID: "u"}); err != nil {
		t.Fatal(err)
	}
	if e, err := repo.FindByIdentity(ctx, domain.ChannelMock, "u"); err != nil || e.ID != "a" {
		t.Fatalf("FindByIdentity = %v, %v", e, err)
	}
}

func TestCalendarSeedAndValidation(t *testing.T) {
	ctx := t.Context()
	now := storagetest.Today
	cal := NewCalendar(fixedClock{now})
	if err := cal.ReplaceSeed(demodata.Meetings(now)); err != nil {
		t.Fatal(err)
	}
	w1 := demodata.NextWeekStart(now)
	agent, _, err := cal.CreateMeeting(ctx, domain.Meeting{
		OwnerID: demodata.EmpXiaoming, Title: "agent", Start: demodata.At(w1, "18:00"), End: demodata.At(w1, "19:00"),
		IdempotencyKey: "k",
	})
	if err != nil {
		t.Fatal(err)
	}
	if agent.Source != domain.MeetingSourceAgent || !agent.CreatedAt.Equal(now) {
		t.Fatalf("defaults = %+v", agent)
	}

	// Reseeding for a week later replaces only seed meetings.
	next := now.AddDate(0, 0, 7)
	if err := cal.ReplaceSeed(demodata.Meetings(next)); err != nil {
		t.Fatal(err)
	}
	got, _ := cal.ListMeetings(ctx, demodata.EmpXiaoming, demodata.WeekStart(now), demodata.WeekStart(now).AddDate(0, 0, 21))
	seeds, agents := 0, 0
	for _, m := range got {
		switch m.Source {
		case domain.MeetingSourceSeed:
			seeds++
			if m.Start.Before(w1) {
				t.Fatalf("old seed meeting %s survived", m.ID)
			}
		case domain.MeetingSourceAgent:
			agents++
		}
	}
	if seeds != 13 || agents != 1 {
		t.Fatalf("after reseed: %d seed, %d agent meetings", seeds, agents)
	}
	if again, created, err := cal.CreateMeeting(ctx, domain.Meeting{OwnerID: "x", Start: now, End: now.Add(time.Hour), IdempotencyKey: "k"}); err != nil || created || again.ID != agent.ID {
		t.Fatalf("idempotency lost after reseed: %v %v %v", again.ID, created, err)
	}

	// A failed seed leaves the calendar untouched.
	bad := demodata.Meetings(now)
	bad[0].ID = agent.ID
	if err := cal.ReplaceSeed(bad); err == nil {
		t.Fatal("seed colliding with an agent meeting succeeded")
	}
	if after, _ := cal.ListMeetings(ctx, demodata.EmpXiaoming, demodata.WeekStart(now), demodata.WeekStart(now).AddDate(0, 0, 21)); len(after) != len(got) {
		t.Fatalf("failed seed changed the calendar: %d -> %d meetings", len(got), len(after))
	}
	if err := cal.ReplaceSeed([]domain.Meeting{{Title: "no id"}}); err == nil {
		t.Fatal("seed without id succeeded")
	}

	for name, m := range map[string]domain.Meeting{
		"NoOwner":     {Start: now, End: now.Add(time.Hour)},
		"EmptySpan":   {OwnerID: "x", Start: now, End: now},
		"DuplicateID": {ID: agent.ID, OwnerID: "x", Start: now, End: now.Add(time.Hour)},
	} {
		if _, _, err := cal.CreateMeeting(ctx, m); err == nil {
			t.Errorf("%s: CreateMeeting succeeded", name)
		}
	}
}

func TestNewDemoBackend(t *testing.T) {
	ctx := t.Context()
	b := newDemo()
	for _, id := range demodata.MockIdentities() {
		e, err := b.Employees.FindByIdentity(ctx, id.Channel, id.ExternalUserID)
		if err != nil || e.ID != id.EmployeeID {
			t.Fatalf("FindByIdentity(%s) = %v, %v", id.ExternalUserID, e, err)
		}
	}
	quotes, err := b.CRM.SearchQuotes(ctx, domain.QuoteQuery{})
	if err != nil || len(quotes) != 5 {
		t.Fatalf("quotes = %d, %v", len(quotes), err)
	}
	// Loading again is idempotent.
	if err := b.LoadDemo(storagetest.Today); err != nil {
		t.Fatal(err)
	}
	quotes, _ = b.CRM.SearchQuotes(ctx, domain.QuoteQuery{})
	ids, _ := b.Employees.ListIdentities(ctx, demodata.EmpBoss)
	if len(quotes) != 5 || len(ids) != 1 {
		t.Fatalf("after reload: %d quotes, %d boss identities", len(quotes), len(ids))
	}
	var _ ports.Pinger = Pinger{}
}

// TestLoadDemoWhileServing reloads the whole demo dataset (employees,
// identities, quotations, seed meetings) while requests hit every store; run
// it with -race.
func TestLoadDemoWhileServing(t *testing.T) {
	ctx := t.Context()
	b := newDemo()
	var (
		stop atomic.Bool
		wg   sync.WaitGroup
	)
	errs := make(chan error, 64)
	report := func(err error) {
		select {
		case errs <- err:
		default:
		}
	}
	wg.Go(func() {
		for !stop.Load() {
			if _, err := b.Employees.FindByIdentity(ctx, domain.ChannelMock, demodata.MockBoss); err != nil {
				report(fmt.Errorf("FindByIdentity: %w", err))
				return
			}
			if _, err := b.Employees.ListSubordinates(ctx, demodata.EmpBoss); err != nil {
				report(fmt.Errorf("ListSubordinates: %w", err))
				return
			}
			if q, err := b.CRM.SearchQuotes(ctx, domain.QuoteQuery{}); err != nil || len(q) != 5 {
				report(fmt.Errorf("SearchQuotes = %d, %w", len(q), err))
				return
			}
		}
	})
	wg.Go(func() {
		for i := 0; !stop.Load(); i++ {
			start := storagetest.Today.Add(time.Duration(i) * time.Minute)
			if _, _, err := b.Calendar.CreateMeeting(ctx, domain.Meeting{OwnerID: demodata.EmpXiaohua, Start: start, End: start.Add(time.Minute)}); err != nil {
				report(fmt.Errorf("CreateMeeting: %w", err))
				return
			}
		}
	})
	for i := range 50 {
		if err := b.LoadDemo(storagetest.Today.AddDate(0, 0, 7*(i%2))); err != nil {
			t.Fatalf("LoadDemo: %v", err)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// TestRefreshDemoDataLeavesTheDirectoryAlone: the periodic reseed must not
// undo changes to employees or identities made since startup.
func TestRefreshDemoDataLeavesTheDirectoryAlone(t *testing.T) {
	ctx := t.Context()
	b := newDemo()
	if err := b.Employees.BindIdentity(ctx, domain.Identity{EmployeeID: demodata.EmpXiaoming, Channel: domain.ChannelMock, ExternalUserID: "mock-renamed"}); err != nil {
		t.Fatal(err)
	}
	if err := b.RefreshDemoData(storagetest.Today.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if e, err := b.Employees.FindByIdentity(ctx, domain.ChannelMock, "mock-renamed"); err != nil || e.ID != demodata.EmpXiaoming {
		t.Fatalf("identity bound after startup was undone: %v, %v", e, err)
	}
	if err := b.RefreshDemoData(time.Time{}); err == nil {
		t.Fatal("RefreshDemoData accepted a zero day")
	}
}
