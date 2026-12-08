package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- idempotency keys and card content -------------------------------------------

func TestTaskMessagesCarryIdempotencyKeys(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drain()

	// Acknowledgements answer a user action and carry no key; the three
	// task messages carry one stable key each.
	if got := h.keyedTo(boss); !slices.Equal(got, []string{"", id + ":report"}) {
		t.Errorf("boss keys = %q", got)
	}
	if got := h.keyedTo(xiaoming); !slices.Equal(got, []string{id + ":card:r1", "", id + ":closing-notice"}) {
		t.Errorf("assignee keys = %q", got)
	}
}

// A card the platform accepted although the send reported an error is
// re-sent under the same key, so LINE can drop the copy.
func TestResentCardKeepsItsKey(t *testing.T) {
	h := newHarness(t)
	f := h.flaky()
	f.lossy = true
	f.setFail(xiaoming, 1)
	id := h.dispatch()
	if errs := h.drainErrs(); len(errs) != 1 {
		t.Fatalf("drain errors = %v", errs)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	keys := h.keyedTo(xiaoming)
	if len(keys) != 2 || keys[0] != id+":card:r1" || keys[1] != keys[0] {
		t.Fatalf("card keys = %q", keys)
	}
}

func TestCardShowsNotesAndAlternatives(t *testing.T) {
	h := newHarness(t)
	loc := demodata.Location()
	alt := domain.TimeSlot{Start: time.Date(2026, 12, 16, 14, 0, 0, 0, loc), End: time.Date(2026, 12, 16, 15, 0, 0, 0, loc)}
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		out, err := defaultDraft(ctx, in, call)
		out.Draft.Notes = "指定的 15:00 沒有空檔，改提 13:00。"
		out.Draft.AlternativeSlots = []domain.TimeSlot{alt}
		return out, err
	})
	h.toApproval()
	card := h.lastCard(xiaoming)
	if card.Notes != "指定的 15:00 沒有空檔，改提 13:00。" || len(card.AlternativeSlots) != 1 || !card.AlternativeSlots[0].Start.Equal(alt.Start) {
		t.Fatalf("card = %+v", card)
	}
	text := h.mock.Messages(xiaoming)[0].Text
	mustContain(t, text, "備註：指定的 15:00 沒有空檔", "其他可行時段：")
}

// ---- closing messages ---------------------------------------------------------------

func closingNotices(h *harness) int {
	n := 0
	for _, s := range h.texts(xiaoming) {
		if strings.Contains(s, "已結案") {
			n++
		}
	}
	return n
}

// The boss gets exactly one report however often the assignee's notice
// fails, across bus retries and reconcile passes; the notice then arrives
// once.
func TestReportIsSentOnceWhileTheNoticeFails(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	f.setFail(xiaoming, -1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	if errs := h.drainErrs(); len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("drain errors = %v", errs)
	}
	for range 3 { // bus retries
		if err := h.o.AdvanceTask(h.ctx, id); !errors.Is(err, errTest) {
			t.Fatalf("retry: %v", err)
		}
	}
	for range 3 { // reconcile passes
		h.clock.Advance(DefaultReconcileGrace)
		if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
			t.Fatalf("reconcile: n=%d err=%v", n, err)
		}
		if errs := h.drainErrs(); len(errs) != 1 {
			t.Fatalf("drain errors = %v", errs)
		}
	}
	got := h.task(id)
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("boss got %d reports, want 1", n)
	}
	if got.ReportDeliveredAt == nil || got.ClosureNotifiedAt != nil || got.DeliveryFailedSince == nil {
		t.Fatalf("task = report %v closure %v failing %v", got.ReportDeliveredAt, got.ClosureNotifiedAt, got.DeliveryFailedSince)
	}

	f.setFail(xiaoming, 0)
	h.clock.Advance(DefaultReconcileGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	h.drain()
	got = h.task(id)
	if got.ClosureNotifiedAt == nil || got.DeliveryFailedSince != nil {
		t.Fatalf("task = closure %v failing %v", got.ClosureNotifiedAt, got.DeliveryFailedSince)
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("boss got %d reports", n)
	}
	if n := closingNotices(h); n != 1 {
		t.Fatalf("closing notices = %d", n)
	}
	mustContain(t, h.lastText(xiaoming), "已同步回報給林志豪")
	if n := countOf(h.eventTypes(id), domain.TaskEventNotified); n != 1 {
		t.Fatalf("notified events = %d", n)
	}
}

// failDeliveries retries a task whose delivery keeps failing n times, the
// way the bus redelivers a failed advance, and fails the test should one of
// them not fail.
func failDeliveries(h *harness, id string, n int) {
	h.t.Helper()
	for i := range n {
		if err := h.o.AdvanceTask(h.ctx, id); err == nil {
			h.t.Fatalf("retry %d of %d did not fail", i+1, n)
		}
	}
}

func abandoned(h *harness, taskID string) []map[string]any {
	var out []map[string]any
	for _, ev := range h.events(taskID) {
		if ev.Type != domain.TaskEventDeliveryAbandoned {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestClosingNoticeIsAbandonedAfterTheTimeout(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	f.setFail(xiaoming, -1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drainErrs()
	failDeliveries(h, id, DefaultMinDeliveryAttempts-2) // enough attempts; only time is missing

	h.clock.Advance(DefaultDeliveryTimeout - time.Second)
	if err := h.o.AdvanceTask(h.ctx, id); err == nil {
		t.Fatal("gave up before the time-out")
	}
	h.clock.Advance(time.Second)
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatalf("past the time-out: %v", err)
	}
	got := h.task(id)
	if got.ClosureNotifiedAt == nil {
		t.Fatal("closure not marked")
	}
	ab := abandoned(h, id)
	if len(ab) != 1 || ab[0]["what"] != "closing_notice" || ab[0]["to"] != demodata.EmpXiaoming {
		t.Fatalf("abandoned = %+v", ab)
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d", n)
	}
	h.clock.Advance(time.Hour)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("reconcile after giving up: n=%d err=%v", n, err)
	}
}

// When the report itself cannot be delivered in time, it is abandoned too,
// and the assignee's notice does not claim the boss was told.
func TestReportIsAbandonedAfterTheTimeout(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	f.setFail(boss, -1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	if errs := h.drainErrs(); len(errs) != 1 {
		t.Fatalf("drain errors = %v", errs)
	}
	if n := closingNotices(h); n != 0 {
		t.Fatal("notice sent before the report")
	}
	failDeliveries(h, id, DefaultMinDeliveryAttempts-2)
	h.clock.Advance(DefaultDeliveryTimeout)
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	got := h.task(id)
	if got.ClosureNotifiedAt == nil || got.ReportDeliveredAt != nil {
		t.Fatalf("closure %v report %v", got.ClosureNotifiedAt, got.ReportDeliveredAt)
	}
	ab := abandoned(h, id)
	if len(ab) != 1 || ab[0]["what"] != "closing_report" || ab[0]["to"] != demodata.EmpBoss {
		t.Fatalf("abandoned = %+v", ab)
	}
	notice := h.lastText(xiaoming)
	mustContain(t, notice, "已結案", "結案回報無法送達林志豪")
	if strings.Contains(notice, "已同步回報") {
		t.Errorf("notice claims a report that never arrived: %q", notice)
	}
	if slices.Contains(h.eventTypes(id), domain.TaskEventNotified) {
		t.Error("recorded as notified although the assigner was not")
	}
}

// A closing notice nobody can route is abandoned at once; the report went
// to the boss on another channel.
func TestUnroutableClosingNoticeIsAbandonedAtOnce(t *testing.T) {
	h := newHarness(t)
	line := &recordingAdapter{channel: domain.ChannelLINE}
	if err := h.channels.Register(line); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Employees.BindIdentity(h.ctx, domain.Identity{
		EmployeeID: demodata.EmpBoss, Channel: domain.ChannelLINE, ExternalUserID: "U-boss",
	}); err != nil {
		t.Fatal(err)
	}
	h.handle(lineText("l1", demoRequest))
	h.drain()
	card := h.lastCard(xiaoming)
	h.click(xiaoming, action(t, card, domain.ActionApprove))
	h.channels.remove(domain.ChannelMock) // 王小明 is unreachable from now on
	h.drain()

	got := h.task(card.TaskID)
	if got.Status != domain.StatusCompleted || got.ClosureNotifiedAt == nil {
		t.Fatalf("task = %s closure %v", got.Status, got.ClosureNotifiedAt)
	}
	ab := abandoned(h, card.TaskID)
	if len(ab) != 1 || ab[0]["what"] != "closing_notice" {
		t.Fatalf("abandoned = %+v", ab)
	}
	var reports int
	for _, m := range line.messages() {
		if m.msg.Kind == domain.MessageTaskReport {
			reports++
		}
	}
	if reports != 1 {
		t.Fatalf("reports on LINE = %d", reports)
	}
}

// ---- approval card delivery ---------------------------------------------------------

func TestUndeliverableCardFailsTheTaskAfterTheTimeout(t *testing.T) {
	h := newHarness(t)
	f := h.flaky()
	f.setFail(xiaoming, -1)
	id := h.dispatch()
	if errs := h.drainErrs(); len(errs) != 1 {
		t.Fatalf("drain errors = %v", errs)
	}
	got := h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.DeliveryFailedSince == nil {
		t.Fatalf("task = %s failing %v", got.Status, got.DeliveryFailedSince)
	}
	failDeliveries(h, id, DefaultMinDeliveryAttempts-3) // the bus retries at once

	// Within the time-out the reconciler keeps trying.
	h.clock.Advance(DefaultDeliveryTimeout / 2)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	if errs := h.drainErrs(); len(errs) != 1 {
		t.Fatalf("drain errors = %v", errs)
	}
	if s := h.task(id).Status; s != domain.StatusWaitingApproval {
		t.Fatalf("status = %s", s)
	}

	h.clock.Advance(DefaultDeliveryTimeout / 2)
	_ = h.o.AdvanceTask(h.ctx, id) // the assignee's closing notice fails too, and is retried
	got = h.task(id)
	if got.Status != domain.StatusFailed || !strings.Contains(got.FailureReason, "審批卡片一直無法送達承辦人王小明") {
		t.Fatalf("task = %s %q", got.Status, got.FailureReason)
	}
	reports := h.reports(boss)
	if len(reports) != 1 || reports[0].Status != domain.StatusFailed || reports[0].FailureReason != got.FailureReason {
		t.Fatalf("boss reports = %+v", reports)
	}
	if ab := abandoned(h, id); len(ab) != 1 || ab[0]["what"] != "approval_card" {
		t.Fatalf("abandoned = %+v", ab)
	}
	if n := len(h.cards(xiaoming)); n != 0 {
		t.Fatalf("cards = %d", n)
	}
}

// ---- approved actions that cannot run --------------------------------------------

const slotTaken = "會議時段 12/16（三）14:00–15:00 與行事曆上的「週會」12/16（三）13:30–14:30 時間重疊，無法建立會議。"

func TestRejectedFirstActionLeadsToARedraft(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.tools.reject = func(in ports.ToolInput) error {
		if strings.HasSuffix(in.IdempotencyKey, ":r1:a0") {
			return ports.NewToolArgumentError(toolMeeting, "%s", slotTaken)
		}
		return nil
	}
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drain()

	got := h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.Revision != 2 || got.CardDeliveredRevision != 2 {
		t.Fatalf("task = %s r%d delivered r%d", got.Status, got.Revision, got.CardDeliveredRevision)
	}
	fb, _ := got.LatestFeedback()
	if fb.Revision != 1 || !fb.FromSystem() || fb.Text != "核准後執行時發現原方案無法執行："+slotTaken {
		t.Fatalf("feedback = %+v", fb)
	}
	card := h.lastCard(xiaoming)
	if card.Revision != 2 || !card.RevisionNoteFromSystem || !strings.Contains(card.RevisionNote, slotTaken) {
		t.Fatalf("new card = %+v", card)
	}
	if text := card.PlainText(); !strings.Contains(text, "系統通知：核准後執行時發現原方案無法執行："+slotTaken) {
		t.Fatalf("card text:\n%s", text)
	}
	notice := strings.Join(h.texts(xiaoming), "\n")
	mustContain(t, notice, "無法照原方案執行", slotTaken, "新的審批卡片")
	for _, s := range []string{card.RevisionNote, notice} {
		if strings.Contains(s, "請重新查詢") || strings.Contains(s, "請改選") {
			t.Errorf("text shown to the assignee carries instructions for the agent: %q", s)
		}
	}
	calls, effects := h.tools.snapshot()
	if len(calls) != 1 || len(effects) != 0 {
		t.Fatalf("tool calls %d effects %v: a rejected action must not be retried or take effect", len(calls), effects)
	}
	if n := len(h.reports(boss)); n != 0 {
		t.Fatal("reported a task that is being redrafted")
	}
	types := h.eventTypes(id)
	if countOf(types, domain.TaskEventError) != 0 {
		t.Errorf("a rejected action was counted as a failed attempt: %v", types)
	}

	h.click(xiaoming, action(t, card, domain.ActionApprove))
	h.drain()
	if s := h.task(id).Status; s != domain.StatusCompleted {
		t.Fatalf("status = %s", s)
	}
	if _, effects := h.tools.snapshot(); len(effects) != 1 || effects[id+":r2:a0"] != 1 {
		t.Fatalf("effects = %v", effects)
	}
}

func TestRejectedLaterActionFailsTheTask(t *testing.T) {
	h := newHarness(t)
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		out, err := defaultDraft(ctx, in, call)
		out.Draft.PlannedActions = append(out.Draft.PlannedActions, domain.PlannedAction{
			Tool: toolMeeting, Arguments: json.RawMessage(`{"second":true}`), Description: "建立追蹤會議",
		})
		return out, err
	})
	id := h.toApproval()
	h.tools.reject = func(in ports.ToolInput) error {
		if strings.HasSuffix(in.IdempotencyKey, ":a1") {
			return ports.NewToolArgumentError(toolMeeting, "%s", slotTaken)
		}
		return nil
	}
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drain()

	got := h.task(id)
	if got.Status != domain.StatusFailed {
		t.Fatalf("status = %s", got.Status)
	}
	if !strings.Contains(got.FailureReason, "已完成：已建立會議「大安科技報價討論」") ||
		!strings.Contains(got.FailureReason, "「建立追蹤會議」無法執行") || !strings.Contains(got.FailureReason, slotTaken) {
		t.Fatalf("reason = %q", got.FailureReason)
	}
	if got.Result == nil || len(got.Result.Actions) != 1 {
		t.Fatalf("result = %+v", got.Result)
	}
	if calls, _ := h.tools.snapshot(); len(calls) != 2 {
		t.Fatalf("tool calls = %d", len(calls))
	}
	if r := h.reports(boss); len(r) != 1 || r[0].Status != domain.StatusFailed {
		t.Fatalf("reports = %+v", r)
	}
}

// ---- drafting under cancellation and deadlines ------------------------------------

func TestCancelledDraftReleasesTheLeaseAtOnce(t *testing.T) {
	h := newHarness(t)
	id := h.dispatch()
	h.bus.clearQueue()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.agent.setDraft(func(dctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		cancel() // shutdown reached the handler
		<-dctx.Done()
		return nil, dctx.Err()
	})
	if err := h.o.AdvanceTask(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	got := h.task(id)
	if got.Status != domain.StatusDispatched || got.LeaseExpiresAt != nil || got.Attempt != 1 {
		t.Fatalf("task = %s lease %v attempt %d", got.Status, got.LeaseExpiresAt, got.Attempt)
	}
	types := h.eventTypes(id)
	if n := len(types); n < 2 || types[n-2] != domain.TaskEventError || types[n-1] != domain.TaskEventStatusChanged {
		t.Fatalf("audit log = %v", types)
	}
	// No need to wait for the lease: the next delivery drafts right away,
	// with a fresh attempt number.
	h.agent.setDraft(nil)
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if calls := h.agent.calls(); calls[len(calls)-1].Task.Attempt != 2 {
		t.Fatalf("attempt = %d", calls[len(calls)-1].Task.Attempt)
	}
}

func TestCancelledLastDraftAttemptFailsTheTask(t *testing.T) {
	h := newHarnessWith(t, Config{MaxAttempts: 1})
	id := h.dispatch()
	h.bus.clearQueue()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.agent.setDraft(func(dctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		cancel()
		return nil, context.Canceled
	})
	_ = h.o.AdvanceTask(ctx, id)
	if got := h.task(id); got.Status != domain.StatusFailed || got.LeaseExpiresAt != nil {
		t.Fatalf("task = %s lease %v", got.Status, got.LeaseExpiresAt)
	}
}

// A draft that finished just as the handler's context ended is stored, not
// thrown away; only its card waits for the next delivery.
func TestFinishedDraftSurvivesTheEndOfTheContext(t *testing.T) {
	h := newHarness(t)
	id := h.dispatch()
	h.bus.clearQueue()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.agent.setDraft(func(dctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		out, err := defaultDraft(dctx, in, call)
		cancel()
		return out, err
	})
	if err := h.o.AdvanceTask(ctx, id); err == nil {
		t.Fatal("the card cannot have been delivered on a dead context")
	}
	got := h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.Revision != 1 || got.CardDeliveredRevision != 0 {
		t.Fatalf("task = %s r%d delivered r%d", got.Status, got.Revision, got.CardDeliveredRevision)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if len(h.cards(xiaoming)) != 1 || len(h.agent.calls()) != 1 {
		t.Fatalf("cards %d drafts %d", len(h.cards(xiaoming)), len(h.agent.calls()))
	}
}

func TestDraftTimeoutLeavesAMarginInsideTheLease(t *testing.T) {
	for _, tc := range []struct{ lease, margin time.Duration }{
		{3 * time.Minute, 30 * time.Second},
		{time.Minute, 10 * time.Second},
		{time.Hour, time.Minute},
	} {
		if got := draftSafetyMargin(tc.lease); got != tc.margin {
			t.Errorf("margin(%v) = %v, want %v", tc.lease, got, tc.margin)
		}
		if got := draftTimeout(tc.lease); got != tc.lease-tc.margin {
			t.Errorf("draftTimeout(%v) = %v", tc.lease, got)
		}
	}

	h := newHarnessWith(t, Config{Lease: time.Hour})
	id := h.dispatch()
	h.bus.clearQueue()
	h.agent.setDraft(func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error) {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left > 59*time.Minute || left < 58*time.Minute {
			t.Errorf("draft deadline in %v, want just under 59m", left)
		}
		return defaultDraft(ctx, in, call)
	})
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
}

// A tool explanation that still ends in a request to the caller (an older
// tool, or another one) is shown as the fact alone.
func TestActionRejectedTextsStateTheProblemOnly(t *testing.T) {
	old := "會議時段 12/16（三）14:00–15:00 已經開始或已過，無法建立會議，請改選其他時段。"
	want := "會議時段 12/16（三）14:00–15:00 已經開始或已過，無法建立會議。"
	if got := msgActionRejectedFeedback(old); got != "核准後執行時發現原方案無法執行："+want {
		t.Errorf("feedback = %q", got)
	}
	task := domain.Task{ID: "0123456789abcdef", Title: "約大安科技開會"}
	if got := msgActionRejected(task, old); !strings.Contains(got, want) || strings.Contains(got, "請改選") {
		t.Errorf("assignee notice = %q", got)
	}
	if got := msgActionRejectedFeedback(slotTaken); got != "核准後執行時發現原方案無法執行："+slotTaken {
		t.Errorf("feedback = %q", got)
	}
	if got := statedProblem("時段已滿"); got != "時段已滿。" {
		t.Errorf("statedProblem = %q", got)
	}
}

// A quoted meeting title that contains 「，請」 is part of the fact, not a
// request to the caller: only a request outside the quotes is dropped.
func TestStatedProblemKeepsQuotedTitles(t *testing.T) {
	quoted := "會議時段 12/17（四）10:00–11:00 與行事曆上的「部門週會，請準時出席」12/17（四）09:30–10:30 時間重疊，無法建立會議。"
	if got := statedProblem(quoted); got != quoted {
		t.Errorf("statedProblem cut inside the title: %q", got)
	}
	withRequest := "與行事曆上的「部門週會，請準時出席」時間重疊，無法建立會議，請改選其他時段。"
	if got, want := statedProblem(withRequest), "與行事曆上的「部門週會，請準時出席」時間重疊，無法建立會議。"; got != want {
		t.Errorf("statedProblem = %q, want %q", got, want)
	}
}

// ---- bus redeliveries ------------------------------------------------------------------

// A failed delivery is recorded once per bus message: the first delivery of
// a task.advance message records it, the bus's redeliveries of the same
// message do not, although they still fail (and so keep being retried).
func TestBusRedeliveryIsNotAnotherDeliveryFailure(t *testing.T) {
	h := newHarness(t)
	f := h.flaky()
	f.setFail(xiaoming, -1)
	id := h.dispatch()
	if errs := h.drainErrs(); len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("drain errors = %v", errs)
	}
	if n := h.task(id).DeliveryFailures; n != 1 {
		t.Fatalf("failures after attempt 1 = %d", n)
	}
	payload, err := json.Marshal(ports.TaskAdvancePayload{TaskID: id})
	if err != nil {
		t.Fatal(err)
	}
	advance := func(attempt int) error {
		return h.o.onAdvance(h.ctx, ports.BusMessage{
			ID: "advance", Topic: ports.TopicTaskAdvance, Key: id, Payload: payload, Attempt: attempt,
		})
	}
	if err := advance(3); !errors.Is(err, errTest) {
		t.Fatalf("attempt 3 = %v, want the delivery error for a retry", err)
	}
	got := h.task(id)
	if got.DeliveryFailures != 1 || got.Status != domain.StatusWaitingApproval || got.CardDeliveredRevision != 0 {
		t.Fatalf("after attempt 3: failures %d status %s card r%d", got.DeliveryFailures, got.Status, got.CardDeliveredRevision)
	}
	if err := advance(1); !errors.Is(err, errTest) {
		t.Fatalf("attempt 1 of a new message = %v", err)
	}
	if n := h.task(id).DeliveryFailures; n != 2 {
		t.Fatalf("failures after a new message = %d, want 2", n)
	}
}
