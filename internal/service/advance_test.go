package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

var errTest = errors.New("simulated failure")

// failingDrafts fails the first n drafting calls, then drafts normally.
func failingDrafts(n int) draftFunc {
	return func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		if call <= n {
			return nil, errTest
		}
		return defaultDraft(ctx, in, call)
	}
}

func TestDraftFailsOnceThenSucceeds(t *testing.T) {
	h := newHarness(t)
	h.agent.setDraft(failingDrafts(1))
	id := h.dispatch()

	errs := h.drainErrs()
	if len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("drain errors = %v, want the drafting error", errs)
	}
	got := h.task(id)
	if got.Status != domain.StatusDispatched || got.Attempt != 1 || got.LeaseExpiresAt != nil {
		t.Fatalf("task after failed attempt: %s attempt %d lease %v", got.Status, got.Attempt, got.LeaseExpiresAt)
	}
	if len(h.cards(xiaoming)) != 0 {
		t.Fatal("card sent for a failed draft")
	}

	// The bus would redeliver; do it by hand.
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	got = h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.Attempt != 0 || got.Revision != 1 {
		t.Fatalf("task after retry: %s attempt %d revision %d", got.Status, got.Attempt, got.Revision)
	}
	if calls := h.agent.calls(); len(calls) != 2 || calls[1].Task.Attempt != 2 {
		t.Fatalf("draft calls = %+v", calls)
	}
	want := []string{
		domain.TaskEventCreated,
		domain.TaskEventClaimed,
		domain.TaskEventError,
		domain.TaskEventStatusChanged, // released to DISPATCHED
		domain.TaskEventClaimed,
		domain.TaskEventToolCalled,
		domain.TaskEventDraftSubmitted,
		domain.TaskEventCardSent,
	}
	if types := h.eventTypes(id); !slices.Equal(types, want) {
		t.Fatalf("audit log:\n got %v\nwant %v", types, want)
	}
}

func TestRedraftFailureReturnsToRevising(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	reject := action(t, h.lastCard(xiaoming), domain.ActionReject)
	reject.Comment = demoFeedback
	h.click(xiaoming, reject)
	h.agent.setDraft(failingDrafts(2)) // call 2 is the redraft

	if errs := h.drainErrs(); len(errs) != 1 {
		t.Fatalf("drain errors = %v", errs)
	}
	if got := h.task(id); got.Status != domain.StatusRevising || got.Attempt != 1 {
		t.Fatalf("task = %s attempt %d", got.Status, got.Attempt)
	}
}

func TestDraftKeepsFailing(t *testing.T) {
	h := newHarnessWith(t, Config{MaxAttempts: 3})
	h.agent.setDraft(failingDrafts(100))
	id := h.dispatch()
	h.bus.clearQueue()

	for i := 1; i <= 2; i++ {
		if err := h.o.AdvanceTask(h.ctx, id); !errors.Is(err, errTest) {
			t.Fatalf("attempt %d: err = %v", i, err)
		}
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatalf("last attempt should fail the task and return nil, got %v", err)
	}
	got := h.task(id)
	if got.Status != domain.StatusFailed || got.FailureReason != msgReasonDraftFailed || got.ClosedAt == nil ||
		got.ClosureNotifiedAt == nil {
		t.Fatalf("task = %+v", got)
	}
	reports := h.reports(boss)
	if len(reports) != 1 || reports[0].Status != domain.StatusFailed || reports[0].FailureReason != msgReasonDraftFailed {
		t.Fatalf("boss reports = %+v", reports)
	}
	mustContain(t, h.lastText(xiaoming), "處理失敗", msgReasonDraftFailed, "林志豪")
	types := h.eventTypes(id)
	if countOf(types, domain.TaskEventError) != 3 || types[len(types)-1] != domain.TaskEventNotified {
		t.Fatalf("audit log = %v", types)
	}
	// Further advances are no-ops.
	if err := h.o.AdvanceTask(h.ctx, id); err != nil || len(h.agent.calls()) != 3 {
		t.Fatalf("advance after failure: %v, draft calls %d", err, len(h.agent.calls()))
	}
}

func TestDraftAttemptsExhaustedByCrashedWorkers(t *testing.T) {
	h := newHarnessWith(t, Config{MaxAttempts: 2, Lease: time.Minute})
	id := h.dispatch()
	h.bus.clearQueue()
	// Two workers claimed the task and died without releasing it.
	for range 2 {
		if _, err := h.store.Tasks.Claim(h.ctx, id, h.clock.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(time.Minute)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	got := h.task(id)
	if got.Status != domain.StatusFailed || got.FailureReason != msgReasonDraftAttempts {
		t.Fatalf("task = %s %q", got.Status, got.FailureReason)
	}
	if len(h.agent.calls()) != 0 {
		t.Fatal("the agent ran on an exhausted task")
	}
	if len(h.reports(boss)) != 1 {
		t.Fatal("boss was not told")
	}
}

func TestLostLeaseSendsNothing(t *testing.T) {
	h := newHarnessWith(t, Config{Lease: time.Minute})
	id := h.dispatch()
	h.bus.clearQueue()
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		// This run is too slow: its lease expires and another worker
		// takes the task over before the draft is submitted.
		h.clock.Advance(2 * time.Minute)
		if _, err := h.store.Tasks.Claim(context.Background(), in.Task.ID, h.clock.Now(), time.Minute); err != nil {
			t.Errorf("takeover claim: %v", err)
		}
		return defaultDraft(ctx, in, call)
	})

	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	got := h.task(id)
	if got.Status != domain.StatusInProgress || got.Attempt != 2 || got.Revision != 0 || got.Draft != nil {
		t.Fatalf("stale draft was stored: %+v", got)
	}
	if n := len(h.mock.Messages(xiaoming)); n != 0 {
		t.Fatalf("assignee got %d messages from a worker that lost its lease", n)
	}
	if slices.Contains(h.eventTypes(id), domain.TaskEventDraftSubmitted) {
		t.Fatal("draft submitted without the lease")
	}
}

func TestLostLeaseWhileFailingDoesNotRelease(t *testing.T) {
	h := newHarnessWith(t, Config{Lease: time.Minute})
	id := h.dispatch()
	h.bus.clearQueue()
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		h.clock.Advance(2 * time.Minute)
		if _, err := h.store.Tasks.Claim(context.Background(), in.Task.ID, h.clock.Now(), time.Minute); err != nil {
			t.Errorf("takeover claim: %v", err)
		}
		return nil, errTest
	})
	if err := h.o.AdvanceTask(h.ctx, id); !errors.Is(err, errTest) {
		t.Fatalf("err = %v", err)
	}
	if got := h.task(id); got.Status != domain.StatusInProgress || got.Attempt != 2 {
		t.Fatalf("the new owner's claim was released: %s attempt %d", got.Status, got.Attempt)
	}
}

func TestExpiredLeaseIsTakenOver(t *testing.T) {
	h := newHarnessWith(t, Config{Lease: time.Minute})
	id := h.dispatch()
	h.bus.clearQueue()
	if _, err := h.store.Tasks.Claim(h.ctx, id, h.clock.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}

	// The lease is still held: nothing happens.
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if len(h.agent.calls()) != 0 {
		t.Fatal("drafted while another worker held the lease")
	}

	h.clock.Advance(time.Minute)
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.Revision != 1 {
		t.Fatalf("task = %s r%d", got.Status, got.Revision)
	}
	if calls := h.agent.calls(); len(calls) != 1 || calls[0].Task.Attempt != 2 {
		t.Fatalf("draft calls = %+v", calls)
	}
	if len(h.cards(xiaoming)) != 1 {
		t.Fatal("no card after takeover")
	}
}

func TestDraftContextIsBoundedByLease(t *testing.T) {
	h := newHarnessWith(t, Config{Lease: time.Hour})
	id := h.dispatch()
	h.bus.clearQueue()
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("draft context has no deadline")
		}
		return defaultDraft(ctx, in, call)
	})
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestCardDeliveryFailsThenSucceeds(t *testing.T) {
	h := newHarness(t)
	id := h.dispatch()
	h.mock.FailNext(1, errTest)

	errs := h.drainErrs()
	if len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("drain errors = %v", errs)
	}
	got := h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.Revision != 1 || got.CardDeliveredRevision != 0 {
		t.Fatalf("task = %s r%d delivered r%d", got.Status, got.Revision, got.CardDeliveredRevision)
	}

	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil { // already delivered: no-op
		t.Fatal(err)
	}
	if n := len(h.cards(xiaoming)); n != 1 {
		t.Fatalf("cards = %d, want 1", n)
	}
	if got := h.task(id); got.CardDeliveredRevision != 1 {
		t.Fatalf("card delivered revision = %d", got.CardDeliveredRevision)
	}
	if n := countOf(h.eventTypes(id), domain.TaskEventCardSent); n != 1 {
		t.Fatalf("card events = %d", n)
	}
	if n := len(h.agent.calls()); n != 1 {
		t.Fatalf("the draft was redone for a delivery retry: %d calls", n)
	}
}

func TestExecutionFailsThenSucceeds(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.tools.failNext(1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))

	errs := h.drainErrs()
	if len(errs) != 1 {
		t.Fatalf("drain errors = %v", errs)
	}
	got := h.task(id)
	if got.Status != domain.StatusApproved || got.Attempt != 1 || got.ClosureNotifiedAt != nil {
		t.Fatalf("task = %s attempt %d", got.Status, got.Attempt)
	}
	if len(h.reports(boss)) != 0 {
		t.Fatal("reported before completion")
	}

	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	got = h.task(id)
	if got.Status != domain.StatusCompleted || got.Attempt != 0 {
		t.Fatalf("task = %s attempt %d", got.Status, got.Attempt)
	}
	calls, effects := h.tools.snapshot()
	if len(calls) != 2 || calls[0].in.IdempotencyKey != calls[1].in.IdempotencyKey {
		t.Fatalf("tool calls = %+v", calls)
	}
	if len(effects) != 1 || effects[id+":r1:a0"] != 1 {
		t.Fatalf("side effects = %v", effects)
	}
	types := h.eventTypes(id)
	if countOf(types, domain.TaskEventError) != 1 || countOf(types, domain.TaskEventActionExecuted) != 1 ||
		countOf(types, domain.TaskEventNotified) != 1 {
		t.Fatalf("audit log = %v", types)
	}
	if len(h.reports(boss)) != 1 {
		t.Fatal("boss reports")
	}
}

func TestExecutionRetryAfterCrashRepeatsNoSideEffect(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	approve := action(t, h.lastCard(xiaoming), domain.ActionApprove)
	h.click(xiaoming, approve)
	h.bus.clearQueue()
	// A worker executed the action, then crashed before completing.
	task := h.task(id)
	if _, err := h.tools.Execute(h.ctx, toolMeeting, ports.ToolInput{IdempotencyKey: id + ":r1:a0"}); err != nil {
		t.Fatal(err)
	}
	if err := h.o.AdvanceTask(h.ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	_, effects := h.tools.snapshot()
	if len(effects) != 1 {
		t.Fatalf("side effects = %v", effects)
	}
	if s := h.task(id).Status; s != domain.StatusCompleted {
		t.Fatalf("status = %s", s)
	}
}

func TestExecutionKeepsFailing(t *testing.T) {
	h := newHarnessWith(t, Config{MaxAttempts: 2})
	id := h.toApproval()
	h.tools.failNext(100)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.bus.clearQueue()

	if err := h.o.AdvanceTask(h.ctx, id); err == nil {
		t.Fatal("first execution failure should be returned")
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatalf("last attempt should fail the task, got %v", err)
	}
	got := h.task(id)
	if got.Status != domain.StatusFailed || got.FailureReason != msgReasonExecuteFailed || got.ClosureNotifiedAt == nil {
		t.Fatalf("task = %+v", got)
	}
	if r := h.reports(boss); len(r) != 1 || r[0].Status != domain.StatusFailed {
		t.Fatalf("reports = %+v", r)
	}
	mustContain(t, h.lastText(xiaoming), "處理失敗", msgReasonExecuteFailed)
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if calls, _ := h.tools.snapshot(); len(calls) != 2 {
		t.Fatalf("tool calls = %d", len(calls))
	}
}

func TestTaskWithoutPlannedActionsCompletes(t *testing.T) {
	h := newHarness(t)
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		out, _ := defaultDraft(ctx, in, call)
		out.Draft.PlannedActions = nil
		return out, nil
	})
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drain()
	if got := h.task(id); got.Status != domain.StatusCompleted {
		t.Fatalf("status = %s", got.Status)
	}
	text := h.lastText(xiaoming)
	mustContain(t, text, "已結案")
	if strings.Contains(text, "已執行") {
		t.Errorf("notice lists actions that never ran: %q", text)
	}
}

func TestClosureNotificationIsRetried(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.mock.FailNext(1, errTest)

	errs := h.drainErrs()
	if len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("drain errors = %v", errs)
	}
	got := h.task(id)
	if got.Status != domain.StatusCompleted || got.ClosureNotifiedAt != nil {
		t.Fatalf("task = %s notified %v", got.Status, got.ClosureNotifiedAt)
	}

	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := h.task(id); got.ClosureNotifiedAt == nil {
		t.Fatal("closure not marked")
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d", n)
	}
	closing := 0
	for _, s := range h.texts(xiaoming) {
		if strings.Contains(s, "已結案") {
			closing++
		}
	}
	if closing != 1 {
		t.Fatalf("closing notices = %d", closing)
	}
	if calls, _ := h.tools.snapshot(); len(calls) != 1 {
		t.Fatalf("tool calls = %d", len(calls))
	}
	if n := countOf(h.eventTypes(id), domain.TaskEventNotified); n != 1 {
		t.Fatalf("notified events = %d", n)
	}
}

func TestAdvanceNoops(t *testing.T) {
	h := newHarness(t)
	if err := h.o.AdvanceTask(h.ctx, "no-such-task"); err != nil {
		t.Fatalf("unknown task: %v", err)
	}
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionReject))
	seq := h.mock.LastSeq()
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatalf("revision requested: %v", err)
	}
	// WAITING_APPROVAL with the card delivered is a no-op too.
	h2 := newHarness(t)
	id2 := h2.toApproval()
	seq2 := h2.mock.LastSeq()
	if err := h2.o.AdvanceTask(h2.ctx, id2); err != nil {
		t.Fatal(err)
	}
	if h.mock.LastSeq() != seq || h2.mock.LastSeq() != seq2 || len(h.agent.calls()) != 1 {
		t.Fatal("a no-op advance did something")
	}
}

func TestTransitionGuardsTheStateMachine(t *testing.T) {
	h := newHarness(t)
	id := h.dispatch()
	_, err := h.o.transition(h.ctx, ports.TaskTransition{
		TaskID: id, From: []domain.TaskStatus{domain.StatusDispatched}, To: domain.StatusCompleted,
	})
	if !errors.Is(err, errIllegalTransition) {
		t.Fatalf("err = %v, want errIllegalTransition", err)
	}
	if s := h.task(id).Status; s != domain.StatusDispatched {
		t.Fatalf("status = %s", s)
	}
}

// ---- routing ---------------------------------------------------------------------

func TestRoutingPrefersTheSourceChannel(t *testing.T) {
	h := newHarness(t)
	slack := &recordingAdapter{channel: domain.ChannelSlack}
	if err := h.channels.Register(slack); err != nil {
		t.Fatal(err)
	}
	// The boss also uses Slack; 王小明 has mock (older binding) and Slack.
	for _, id := range []domain.Identity{
		{EmployeeID: demodata.EmpBoss, Channel: domain.ChannelSlack, ExternalUserID: "U-BOSS"},
		{EmployeeID: demodata.EmpXiaoming, Channel: domain.ChannelSlack, ExternalUserID: "U-MING"},
	} {
		if err := h.store.Employees.BindIdentity(h.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	h.handle(domain.IncomingEvent{
		ID: "s1", Channel: domain.ChannelSlack, ExternalUserID: "U-BOSS", Kind: domain.EventText, Text: demoRequest,
	})
	h.drain()

	sent := slack.messages()
	if len(sent) != 2 || sent[0].to != "U-BOSS" || sent[1].to != "U-MING" || sent[1].msg.Kind != domain.MessageApprovalCard {
		t.Fatalf("slack messages = %+v", sent)
	}
	if n := len(h.mock.All()); n != 0 {
		t.Fatalf("mock channel got %d messages", n)
	}
}

func TestRoutingFallsBackToAnotherChannel(t *testing.T) {
	h := newHarness(t)
	line := &recordingAdapter{channel: domain.ChannelLINE}
	if err := h.channels.Register(line); err != nil {
		t.Fatal(err)
	}
	// The boss is on LINE; 王小明 is only reachable on the mock channel.
	if err := h.store.Employees.BindIdentity(h.ctx, domain.Identity{
		EmployeeID: demodata.EmpBoss, Channel: domain.ChannelLINE, ExternalUserID: "U-line-boss",
	}); err != nil {
		t.Fatal(err)
	}
	h.handle(domain.IncomingEvent{
		ID: "l1", Channel: domain.ChannelLINE, ExternalUserID: "U-line-boss", Kind: domain.EventText, Text: demoRequest,
	})
	h.drain()
	card := h.lastCard(xiaoming)
	h.click(xiaoming, action(t, card, domain.ActionApprove))
	h.drain()

	var kinds []domain.MessageKind
	for _, m := range line.messages() {
		if m.to != "U-line-boss" {
			t.Errorf("LINE message to %s", m.to)
		}
		kinds = append(kinds, m.msg.Kind)
	}
	if !slices.Equal(kinds, []domain.MessageKind{domain.MessageText, domain.MessageTaskReport}) {
		t.Fatalf("boss on LINE got %v, want ack + report", kinds)
	}
	if n := len(h.mock.Messages(boss)); n != 0 {
		t.Fatalf("boss got %d messages on the mock channel", n)
	}
}

func TestErrNoRoute(t *testing.T) {
	h := newHarness(t)
	id := h.dispatch()
	h.bus.clearQueue()
	h.channels.remove(domain.ChannelMock)

	err := h.o.AdvanceTask(h.ctx, id)
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("err = %v, want ErrNoRoute", err)
	}
	if !strings.Contains(err.Error(), "王小明") || !strings.Contains(err.Error(), demodata.EmpXiaoming) {
		t.Errorf("error does not name the employee: %v", err)
	}
	if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.CardDeliveredRevision != 0 {
		t.Fatalf("task = %s delivered r%d", got.Status, got.CardDeliveredRevision)
	}
	// Once the channel is back the card goes out.
	if err := h.channels.Register(h.mock); err != nil {
		t.Fatal(err)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if len(h.cards(xiaoming)) != 1 {
		t.Fatal("card not delivered after the channel came back")
	}
}
