package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- one worker per inbound event ------------------------------------------------

// A plan that runs past the old two-minute grace (one LLM time-out and a
// retry) is not handed out again with the default settings.
func TestSlowPlanIsNotHandedOutAgainWithDefaults(t *testing.T) {
	h := newHarness(t)
	calls := 0
	h.sup.setPlan(func(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		calls++
		if calls == 1 {
			h.clock.Advance(2*time.Minute + 30*time.Second)
			if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
				t.Errorf("reconcile during planning: n=%d err=%v", n, err)
			}
		}
		return dispatchTo(demodata.EmpXiaoming)(in)
	})
	h.accept(h.textEvent(boss, demoRequest))
	h.drain()
	if calls != 1 || len(h.texts(boss)) != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("plan calls %d, boss texts %q, tasks %d", calls, h.texts(boss), len(h.bossTasks()))
	}
}

// A copy handed out while the original is still running (the reconciler
// ran past the grace) is dropped once the original has processed the event:
// one plan, one answer.
func TestCopyOfAProcessedEventIsDropped(t *testing.T) {
	h := newHarness(t)
	calls := 0
	h.sup.setPlan(func(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		calls++
		if calls == 1 {
			h.clock.Advance(DefaultIncomingGrace + 10*time.Second)
			if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
				t.Errorf("reconcile during planning: n=%d err=%v", n, err)
			}
		}
		return dispatchTo(demodata.EmpXiaoming)(in)
	})
	h.accept(h.textEvent(boss, demoRequest))
	h.drain()
	if calls != 1 || len(h.texts(boss)) != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("plan calls %d, boss texts %q, tasks %d", calls, h.texts(boss), len(h.bossTasks()))
	}
}

// A slow plan that finally fails is apologised for once; no copy dispatches
// the request afterwards (which would contradict the apology).
func TestSlowFailingPlanIsAnsweredOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stall time.Duration
	}{
		{"within the grace", 3*time.Minute + 10*time.Second}, // 3 x 60s time-outs plus back-off
		{"past the grace", DefaultIncomingGrace + 10*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			calls := 0
			h.sup.setPlan(func(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
				calls++
				if calls == 1 {
					h.clock.Advance(tc.stall)
					if _, err := h.o.Reconcile(h.ctx); err != nil {
						t.Errorf("reconcile: %v", err)
					}
					return nil, errors.New("llm: chat: giving up after 3 attempts")
				}
				return dispatchTo(demodata.EmpXiaoming)(in)
			})
			h.accept(h.textEvent(boss, demoRequest))
			h.drain()
			texts := h.texts(boss)
			if calls != 1 || len(texts) != 1 || texts[0] != msgPlanFailed || len(h.bossTasks()) != 0 {
				t.Fatalf("plan calls %d, boss texts %q, tasks %d", calls, texts, len(h.bossTasks()))
			}
		})
	}
}

// Copies queued behind a busy lane are dropped once the event was abandoned
// and its sender asked to send it again.
func TestAbandonedEventIsNotProcessedByQueuedCopies(t *testing.T) {
	h := newHarnessWith(t, Config{MaxIncomingDeliveries: 2, IncomingGrace: time.Minute})
	h.accept(h.textEvent(boss, demoRequest)) // copy 1, still queued
	h.clock.Advance(time.Minute)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 { // copy 2
		t.Fatalf("second delivery: n=%d err=%v", n, err)
	}
	h.clock.Advance(time.Minute)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 { // abandoned
		t.Fatalf("abandoning pass: n=%d err=%v", n, err)
	}
	h.drain()
	if n := len(h.sup.planCalls()); n != 0 || len(h.bossTasks()) != 0 {
		t.Fatalf("abandoned event processed: plan calls %d, tasks %d", n, len(h.bossTasks()))
	}
	if texts := h.texts(boss); len(texts) != 1 || !strings.Contains(texts[0], "請再傳送一次") {
		t.Fatalf("boss texts = %q", texts)
	}
}

// A worker that starts on an event stamps it, so the reconciler does not
// hand out a copy while the event is being handled, however long it waited
// in its lane before.
func TestStartedEventIsNotHandedOutDuringItsHandling(t *testing.T) {
	h := newHarness(t)
	h.sup.setPlan(func(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		h.clock.Advance(incomingTimeout(DefaultIncomingGrace) - time.Second)
		if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
			t.Errorf("reconcile during handling: n=%d err=%v", n, err)
		}
		return dispatchTo(demodata.EmpXiaoming)(in)
	})
	h.accept(h.textEvent(boss, demoRequest))
	h.clock.Advance(DefaultIncomingGrace - time.Second) // queued behind slow work
	h.drain()
	if n := len(h.sup.planCalls()); n != 1 || len(h.texts(boss)) != 1 {
		t.Fatalf("plan calls %d, boss texts %q", n, h.texts(boss))
	}
}

// heldCopy takes the oldest queued message off the bus without delivering
// it, like a copy waiting in a busy lane, and returns a function that
// delivers it.
func (h *harness) heldCopy() func() error {
	h.t.Helper()
	msg, handler, ok := h.bus.pop()
	if !ok || msg.Topic != ports.TopicIncomingEvent {
		h.t.Fatalf("no incoming copy queued (got %q)", msg.Topic)
	}
	return func() error { return handler(h.ctx, msg) }
}

// The original copy waits in a busy lane past the grace; the reconciler
// hands the event out again and that copy is being handled when the
// original finally comes up. Another copy is busy with the event, so the
// original is dropped: one supervisor turn, one reply, one task.
func TestCopyOfAnEarlierHandOutIsDropped(t *testing.T) {
	h := newHarness(t)
	h.accept(h.textEvent(boss, demoRequest))
	original := h.heldCopy() // delivery 1, not started yet

	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 { // delivery 2
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	var plans atomic.Int32
	h.o.supervisor = ctxSupervisor{h.sup, func(context.Context) (*ports.SupervisorPlan, error) {
		if plans.Add(1) == 1 {
			// Delivery 2 is being handled: the original comes up now, as on
			// another replica whose lane just freed.
			if err := original(); err != nil {
				t.Errorf("original copy: %v", err)
			}
		}
		return dispatchTo(demodata.EmpXiaoming)(ports.SupervisorInput{})
	}}
	h.drain()
	if n := plans.Load(); n != 1 || len(h.texts(boss)) != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("supervisor turns %d, boss texts %q, tasks %d; want one each", n, h.texts(boss), len(h.bossTasks()))
	}
}

// A failed re-publish gives its claim back: the original copy, which never
// lost its turn, is still handled when it comes up.
func TestOriginalCopyIsHandledAfterAFailedRepublish(t *testing.T) {
	h := newHarness(t)
	h.accept(h.textEvent(boss, demoRequest))
	original := h.heldCopy()

	h.clock.Advance(DefaultIncomingGrace)
	h.bus.failNext(1, ports.ErrBusFull)
	if n, err := h.o.Reconcile(h.ctx); n != 0 || !errors.Is(err, ports.ErrBusFull) {
		t.Fatalf("reconcile with a full bus: n=%d err=%v", n, err)
	}
	if err := original(); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if n := len(h.sup.planCalls()); n != 1 || len(h.texts(boss)) != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("plan calls %d, boss texts %q, tasks %d; want the original handled once", n, h.texts(boss), len(h.bossTasks()))
	}
	// Processed: the next pass hands nothing out.
	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("reconcile after handling: n=%d err=%v", n, err)
	}
}

// ctxSupervisor plans with a function that sees the handler's context.
type ctxSupervisor struct {
	*fakeSupervisor
	plan func(ctx context.Context) (*ports.SupervisorPlan, error)
}

func (s ctxSupervisor) Plan(ctx context.Context, _ ports.SupervisorInput) (*ports.SupervisorPlan, error) {
	return s.plan(ctx)
}

func TestIncomingTimeoutEndsBeforeTheGrace(t *testing.T) {
	for _, tc := range []struct{ grace, timeout time.Duration }{
		{DefaultIncomingGrace, 4*time.Minute + 30*time.Second},
		{time.Minute, 50 * time.Second},
		{time.Hour, time.Hour - 30*time.Second},
	} {
		if got := incomingTimeout(tc.grace); got != tc.timeout {
			t.Errorf("incomingTimeout(%v) = %v, want %v", tc.grace, got, tc.timeout)
		}
	}
	for _, grace := range []time.Duration{DefaultIncomingGrace, time.Minute, 600 * time.Millisecond, time.Hour} {
		if got := incomingTimeout(grace) + incomingMarkTimeout(grace) + incomingSkewTolerance(grace); got != grace {
			t.Errorf("grace %v: handling + mark + skew = %v", grace, got)
		}
		if incomingMarkTimeout(grace) > cleanupTimeout || incomingSkewTolerance(grace) <= 0 {
			t.Errorf("grace %v: mark %v, skew %v", grace, incomingMarkTimeout(grace), incomingSkewTolerance(grace))
		}
	}
	if incomingMarkTimeout(DefaultIncomingGrace) != 10*time.Second || incomingSkewTolerance(DefaultIncomingGrace) != 20*time.Second {
		t.Errorf("defaults: mark %v, skew %v; README promises 10s and 20s",
			incomingMarkTimeout(DefaultIncomingGrace), incomingSkewTolerance(DefaultIncomingGrace))
	}
	if DefaultIncomingGrace < 5*time.Minute {
		t.Errorf("DefaultIncomingGrace = %v: one supervisor turn (3 x 60s plus back-off) does not fit", DefaultIncomingGrace)
	}

	h := newHarness(t)
	h.o.supervisor = ctxSupervisor{h.sup, func(ctx context.Context) (*ports.SupervisorPlan, error) {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left > incomingTimeout(DefaultIncomingGrace) ||
			left < incomingTimeout(DefaultIncomingGrace)-time.Minute {
			t.Errorf("handling deadline in %v (set %v), want just under %v", left, ok, incomingTimeout(DefaultIncomingGrace))
		}
		return &ports.SupervisorPlan{Reply: "好的。"}, nil
	}}
	h.accept(h.textEvent(boss, "早安"))
	h.drain()
}

// Handling cut off by its deadline answers nothing and leaves the event to
// be handled again.
func TestIncomingHandlingCutOffIsRetried(t *testing.T) {
	h := newHarnessWith(t, Config{IncomingGrace: 600 * time.Millisecond})
	h.o.supervisor = ctxSupervisor{h.sup, func(ctx context.Context) (*ports.SupervisorPlan, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errTest
		}
	}}
	h.accept(h.textEvent(boss, demoRequest))
	errs := h.drainErrs()
	if len(errs) != 1 || !errors.Is(errs[0], context.DeadlineExceeded) {
		t.Fatalf("handler errors = %v, want a deadline", errs)
	}
	if n := len(h.mock.Messages(boss)); n != 0 {
		t.Fatalf("boss got %d messages from a handling that was cut off", n)
	}
	h.o.supervisor = h.sup
	// Cut off by its own deadline, the copy keeps the event: the bus retries
	// it, and nobody else gets it before the grace has passed.
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("reconcile right after the cut-off: n=%d err=%v", n, err)
	}
	h.clock.Advance(600 * time.Millisecond)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	h.drain()
	if len(h.bossTasks()) != 1 || len(h.texts(boss)) != 1 {
		t.Fatalf("tasks %d, boss texts %q", len(h.bossTasks()), h.texts(boss))
	}
}

// failingStartInbox fails StartProcessing, like an unreachable database.
type failingStartInbox struct{ ports.EventInbox }

func (failingStartInbox) StartProcessing(context.Context, domain.ChannelType, string, int, time.Time, time.Duration) (bool, error) {
	return false, errTest
}

func TestStartProcessingFailureIsRetried(t *testing.T) {
	h := newHarness(t)
	h.o.inbox = failingStartInbox{h.store.Inbox}
	h.accept(h.textEvent(boss, demoRequest))
	if errs := h.drainErrs(); len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("handler errors = %v", errs)
	}
	if len(h.sup.planCalls()) != 0 || len(h.mock.Messages(boss)) != 0 {
		t.Fatal("handled an event without starting it")
	}
}

// ---- re-publishing ----------------------------------------------------------------

// A full bus during reconcile passes does not use up the deliveries of the
// events that never reached it.
func TestFailedRepublishKeepsTheDeliveries(t *testing.T) {
	h := newHarnessWith(t, Config{MaxIncomingDeliveries: 3, IncomingGrace: time.Minute})
	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming))
	h.accept(h.textEvent(boss, demoRequest))
	h.accept(h.textEvent(boss, "請小明約大安科技下週三開會"))
	h.bus.clearQueue() // both original hand-outs lost

	for pass := range 4 {
		h.clock.Advance(time.Minute)
		h.bus.failNext(1, ports.ErrBusFull) // the first publish of the pass fails
		if n, err := h.o.Reconcile(h.ctx); n != 0 || !errors.Is(err, ports.ErrBusFull) {
			t.Fatalf("pass %d: n=%d err=%v", pass, n, err)
		}
	}
	if n := len(h.bus.history(ports.TopicIncomingEvent)); n != 2 {
		t.Fatalf("incoming publishes = %d, want the two originals", n)
	}
	h.clock.Advance(time.Minute)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 2 {
		t.Fatalf("pass with room on the bus: n=%d err=%v", n, err)
	}
	h.drain()
	if n := len(h.bossTasks()); n != 2 {
		t.Fatalf("tasks = %d, want 2", n)
	}
	for _, s := range h.texts(boss) {
		if strings.Contains(s, "沒有處理成功") {
			t.Errorf("an event was abandoned although it never reached a worker: %q", s)
		}
	}
}

// ---- unstorable text --------------------------------------------------------------

// strictInbox refuses what PostgreSQL refuses: NUL characters and invalid
// UTF-8 in the stored event.
type strictInbox struct{ ports.EventInbox }

func (s strictInbox) Record(ctx context.Context, ev domain.IncomingEvent, now time.Time) (bool, error) {
	b, err := json.Marshal(ev)
	if err != nil {
		return false, err
	}
	if strings.Contains(string(b), `\u0000`) || strings.Contains(string(b), `�`) {
		return false, errors.New("invalid byte sequence for encoding UTF8")
	}
	return s.EventInbox.Record(ctx, ev, now)
}

func TestAcceptCleansUserText(t *testing.T) {
	h := newHarness(t)
	h.o.inbox = strictInbox{h.store.Inbox}
	ev := h.textEvent(boss, "請小明整理大安科技\x00上季的報價\xff")
	h.accept(ev)

	published := h.bus.history(ports.TopicIncomingEvent)
	if len(published) != 1 {
		t.Fatalf("published = %d", len(published))
	}
	var queued ports.IncomingEventPayload
	if err := json.Unmarshal(published[0].Payload, &queued); err != nil {
		t.Fatal(err)
	}
	if queued.Event.Text != "請小明整理大安科技上季的報價" {
		t.Fatalf("queued text = %q", queued.Event.Text)
	}
	h.drain()
	tasks := h.bossTasks()
	if len(tasks) != 1 || tasks[0].OriginalRequest != "請小明整理大安科技上季的報價" {
		t.Fatalf("tasks = %+v", tasks)
	}
}

// ---- conversation retention -------------------------------------------------------

// countingConversations counts Purge calls and can fail them.
type countingConversations struct {
	ports.ConversationRepository
	mu      sync.Mutex
	cutoffs []time.Time
	fail    bool
}

func (c *countingConversations) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	c.mu.Lock()
	c.cutoffs = append(c.cutoffs, cutoff)
	fail := c.fail
	c.mu.Unlock()
	if fail {
		return 0, errTest
	}
	return c.ConversationRepository.Purge(ctx, cutoff)
}

func TestReconcilerPurgesOldConversationTurns(t *testing.T) {
	h := newHarness(t)
	convos := &countingConversations{ConversationRepository: h.store.Conversations}
	h.o.convos = convos
	inbox := &countingInbox{EventInbox: h.store.Inbox}
	h.o.inbox = inbox
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "好的。"}, nil
	})
	h.say(boss, "很久以前")
	h.clock.Advance(time.Hour)
	h.say(boss, "後來")

	h.clock.Advance(DefaultConversationRetention - time.Hour + time.Second)
	last := h.o.purgeIfDue(h.ctx, time.Time{})
	if len(convos.cutoffs) != 1 || !convos.cutoffs[0].Equal(h.clock.Now().Add(-DefaultConversationRetention)) {
		t.Fatalf("conversation purges = %v", convos.cutoffs)
	}
	turns, err := h.store.Conversations.RecentTurns(h.ctx, demodata.EmpBoss, time.Time{}, 100)
	if err != nil || len(turns) != 2 || turns[0].Content != "後來" {
		t.Fatalf("turns left = %+v (%v)", turns, err)
	}

	// A failing conversation purge does not keep the inbox from being purged.
	convos.fail = true
	h.clock.Advance(inboxPurgeInterval)
	if got := h.o.purgeIfDue(h.ctx, last); !got.Equal(h.clock.Now()) || inbox.purges != 2 || len(convos.cutoffs) != 2 {
		t.Fatalf("second pass: inbox purges %d conversation purges %d", inbox.purges, len(convos.cutoffs))
	}
	if _, err := h.o.PurgeConversations(h.ctx); !errors.Is(err, errTest) {
		t.Fatalf("PurgeConversations error = %v", err)
	}
}

// ---- which copy handles an event --------------------------------------------------

// A lane backlogged past the grace: the reconciler hands the event out twice
// more while the first copy still waits. The first copy to reach a worker
// handles the event, whichever hand-out it came from; the later copies are
// dropped, and the event is never abandoned.
func TestBackloggedLaneDoesNotStarveTheEvent(t *testing.T) {
	h := newHarness(t)
	h.accept(h.textEvent(boss, demoRequest))
	copy1 := h.heldCopy()
	h.clock.Advance(DefaultIncomingGrace + time.Second)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 { // delivery 2
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	copy2 := h.heldCopy()
	h.clock.Advance(DefaultIncomingGrace + time.Second)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 { // delivery 3
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	copy3 := h.heldCopy()

	for i, deliver := range []func() error{copy1, copy2, copy3} {
		if err := deliver(); err != nil {
			t.Fatalf("copy %d: %v", i+1, err)
		}
	}
	h.drain()
	for range DefaultMaxIncomingDeliveries {
		h.clock.Advance(DefaultIncomingGrace + time.Second)
		if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
			t.Fatalf("reconcile after handling: n=%d err=%v", n, err)
		}
	}
	h.drain()
	texts := h.texts(boss)
	if n := len(h.sup.planCalls()); n != 1 || len(texts) != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("plan calls %d, boss texts %q, tasks %d; want the first copy handled once", n, texts, len(h.bossTasks()))
	}
	if strings.Contains(texts[0], "請再傳送一次") {
		t.Fatalf("the event was abandoned: %q", texts[0])
	}
}

// A handling interrupted by the worker's own shutdown gives the event up:
// the next reconcile pass hands it out at once, not a grace after the start.
func TestShutdownGivesTheEventUpAtOnce(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.o.supervisor = ctxSupervisor{h.sup, func(pctx context.Context) (*ports.SupervisorPlan, error) {
		h.clock.Advance(10 * time.Second)
		cancel() // the bus cancels in-flight handlers at shutdown
		<-pctx.Done()
		return nil, pctx.Err()
	}}
	h.accept(h.textEvent(boss, demoRequest))
	msg, handler, _ := h.bus.pop()
	h.clock.Advance(2 * time.Minute) // queued behind other work, then started
	if err := handler(ctx, msg); err == nil {
		t.Fatal("interrupted handling reported success")
	}
	if n := len(h.mock.Messages(boss)); n != 0 {
		t.Fatalf("boss got %d messages from an interrupted handling", n)
	}

	h.o.supervisor = h.sup
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile right after the shutdown: n=%d err=%v, want the event handed out", n, err)
	}
	h.drain()
	if n := len(h.sup.planCalls()); n != 1 || len(h.texts(boss)) != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("plan calls %d, boss texts %q, tasks %d", n, h.texts(boss), len(h.bossTasks()))
	}
}

// An ordinary failure keeps the event with the copy that failed: the bus
// retries that copy, and the reconciler waits for the grace.
func TestFailedHandlingKeepsTheEvent(t *testing.T) {
	h := newHarness(t)
	h.accept(h.textEvent(boss, demoRequest))
	msg, handler, _ := h.bus.pop()
	h.o.employees = failingEmployees{h.store.Employees}
	if err := handler(h.ctx, msg); !errors.Is(err, errTest) {
		t.Fatalf("handler error = %v", err)
	}
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("reconcile after an ordinary failure: n=%d err=%v", n, err)
	}
	h.o.employees = h.store.Employees
	if err := handler(h.ctx, msg); err != nil { // the bus's retry of the same copy
		t.Fatal(err)
	}
	if n := len(h.sup.planCalls()); n != 1 || len(h.bossTasks()) != 1 {
		t.Fatalf("plan calls %d, tasks %d", n, len(h.bossTasks()))
	}
}

// failingEmployees cannot resolve senders, like an unreachable database.
type failingEmployees struct{ ports.EmployeeRepository }

func (failingEmployees) FindByIdentity(context.Context, domain.ChannelType, string) (*domain.Employee, error) {
	return nil, errTest
}

// slowStartInbox takes stall (on the fake clock) inside StartProcessing.
type slowStartInbox struct {
	ports.EventInbox
	clock *fakeClock
	stall time.Duration
}

func (s slowStartInbox) StartProcessing(ctx context.Context, ch domain.ChannelType, id string, delivery int, now time.Time,
	busyFor time.Duration) (bool, error) {
	s.clock.Advance(s.stall)
	return s.EventInbox.StartProcessing(ctx, ch, id, delivery, now, busyFor)
}

// The time StartProcessing takes comes out of the handling budget: the
// handling still ends incomingTimeout after the copy began to start.
func TestSlowStartProcessingShortensTheHandling(t *testing.T) {
	h := newHarness(t)
	const stall = 40 * time.Second
	h.o.inbox = slowStartInbox{EventInbox: h.store.Inbox, clock: h.clock, stall: stall}
	h.o.supervisor = ctxSupervisor{h.sup, func(ctx context.Context) (*ports.SupervisorPlan, error) {
		deadline, ok := ctx.Deadline()
		want := incomingTimeout(DefaultIncomingGrace) - stall
		if left := time.Until(deadline); !ok || left > want || left < want-time.Minute {
			t.Errorf("handling deadline in %v (set %v), want just under %v", left, ok, want)
		}
		return &ports.SupervisorPlan{Reply: "好的。"}, nil
	}}
	h.accept(h.textEvent(boss, "早安"))
	h.drain()
	if n := len(h.texts(boss)); n != 1 {
		t.Fatalf("boss texts = %d", n)
	}

	// A start that took the whole budget handles nothing and is retried.
	h.o.inbox = slowStartInbox{EventInbox: h.store.Inbox, clock: h.clock, stall: incomingTimeout(DefaultIncomingGrace)}
	h.accept(h.textEvent(boss, "午安"))
	if errs := h.drainErrs(); len(errs) != 1 {
		t.Fatalf("handler errors = %v, want one", errs)
	}
	if n := len(h.texts(boss)); n != 1 {
		t.Fatalf("boss texts = %d: a copy without handling time was handled", n)
	}
}

// deadlineInbox records the time-out MarkProcessed was given.
type deadlineInbox struct {
	ports.EventInbox
	mu   sync.Mutex
	left time.Duration
}

func (d *deadlineInbox) MarkProcessed(ctx context.Context, ch domain.ChannelType, id string, now time.Time) error {
	if deadline, ok := ctx.Deadline(); ok {
		d.mu.Lock()
		d.left = time.Until(deadline)
		d.mu.Unlock()
	}
	return d.EventInbox.MarkProcessed(ctx, ch, id, now)
}

// Marking a handled event processed fits in the safety margin, next to the
// clock skew the design tolerates.
func TestMarkProcessedFitsInTheMargin(t *testing.T) {
	grace := time.Minute
	h := newHarnessWith(t, Config{IncomingGrace: grace})
	inbox := &deadlineInbox{EventInbox: h.store.Inbox}
	h.o.inbox = inbox
	h.accept(h.textEvent(boss, demoRequest))
	h.drain()
	inbox.mu.Lock()
	left := inbox.left
	inbox.mu.Unlock()
	if left <= 0 || left > incomingMarkTimeout(grace) || incomingMarkTimeout(grace) >= incomingSafetyMargin(grace) {
		t.Fatalf("mark time-out %v, want at most %v, inside the %v margin",
			left, incomingMarkTimeout(grace), incomingSafetyMargin(grace))
	}
}

// An event ID with an invalid UTF-8 byte: the inbox row, the queued copy
// and the task de-duplication key carry the same cleaned ID, so the event
// is marked processed and handled once.
func TestEventIDWithInvalidUTF8IsHandledOnce(t *testing.T) {
	h := newHarness(t)
	ev := h.textEvent(boss, demoRequest)
	ev.ID = "evt-\xff-1"
	ev.ExternalUserID = boss + "\x00"
	h.accept(ev)
	h.drain()
	h.clock.Advance(DefaultIncomingGrace)
	n, err := h.o.Reconcile(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.drain()
	if n != 0 || len(h.sup.planCalls()) != 1 || len(h.bossTasks()) != 1 || len(h.texts(boss)) != 1 {
		t.Fatalf("re-published %d; plan calls %d, tasks %d, boss texts %d; want 0/1/1/1",
			n, len(h.sup.planCalls()), len(h.bossTasks()), len(h.texts(boss)))
	}
	if key := h.bossTasks()[0].DedupKey; !strings.HasPrefix(key, "mock:evt--1:") {
		t.Fatalf("dedup key = %q", key)
	}
}

// ---- a full lane ----------------------------------------------------------------------

// laneFullBus refuses incoming-event publishes for one ordering key while
// full is set (that lane has no room) and accepts everything else.
type laneFullBus struct {
	*fakeBus
	fullKey string
	full    atomic.Bool
}

func (b *laneFullBus) Publish(ctx context.Context, topic, key string, payload []byte) error {
	if topic == ports.TopicIncomingEvent && key == b.fullKey && b.full.Load() {
		return ports.ErrBusFull
	}
	return b.fakeBus.Publish(ctx, topic, key, payload)
}

// One sender's lane is full. Another sender's stale event is still handed
// out in the same pass, and the refused event keeps its delivery count.
func TestFullLaneDoesNotHoldBackOtherSenders(t *testing.T) {
	h := newHarness(t)
	bus := &laneFullBus{fakeBus: newFakeBus(), fullKey: "mock:" + boss}
	bus.full.Store(true)
	o, err := New(Config{}, Deps{
		Tasks: h.store.Tasks, Employees: h.store.Employees, Inbox: h.store.Inbox, Conversations: h.store.Conversations,
		Channels: h.channels, Bus: bus, Supervisor: h.sup, Employee: h.agent, Tools: h.tools,
		Clock: h.clock, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The boss's two events are accepted first; their copies cannot be queued.
	for _, text := range []string{demoRequest, "請小明約宏遠電子下週三下午開會"} {
		if err := o.Accept(h.ctx, h.textEvent(boss, text)); err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(time.Second)
	}
	// A staff member's event is queued, but the copy is lost.
	if err := o.Accept(h.ctx, h.textEvent(xiaoming, "你好")); err != nil {
		t.Fatal(err)
	}
	bus.clearQueue()
	queued := len(bus.history(ports.TopicIncomingEvent)) // the lost copy

	h.clock.Advance(DefaultIncomingGrace + time.Second)
	n, err := o.Reconcile(h.ctx)
	if n != 1 || !errors.Is(err, ports.ErrBusFull) {
		t.Fatalf("pass with the boss's lane full: n=%d err=%v", n, err)
	}
	copies := bus.history(ports.TopicIncomingEvent)[queued:]
	var p ports.IncomingEventPayload
	if len(copies) != 1 || json.Unmarshal(copies[0].Payload, &p) != nil ||
		p.Event.ExternalUserID != xiaoming || p.Delivery != 2 {
		t.Fatalf("handed out = %d copies, first %+v", len(copies), p)
	}

	// The refused events kept their deliveries and their order.
	bus.full.Store(false)
	if n, err := o.Reconcile(h.ctx); n != 2 || err != nil {
		t.Fatalf("pass with room: n=%d err=%v", n, err)
	}
	copies = bus.history(ports.TopicIncomingEvent)[queued+1:]
	for i, want := range []string{demoRequest, "請小明約宏遠電子下週三下午開會"} {
		var p ports.IncomingEventPayload
		if err := json.Unmarshal(copies[i].Payload, &p); err != nil || p.Event.Text != want || p.Delivery != 2 {
			t.Fatalf("copy %d = %+v (%v), want %q at delivery 2", i, p, err, want)
		}
	}
}

// Any other publish failure stops the pass and releases the rest.
func TestClosedBusStopsTheEventPass(t *testing.T) {
	h := newHarness(t)
	h.accept(h.textEvent(boss, demoRequest))
	h.accept(h.textEvent(xiaoming, "你好"))
	h.bus.clearQueue()
	h.clock.Advance(DefaultIncomingGrace + time.Second)
	h.bus.failNext(1, ports.ErrBusClosed)
	if n, err := h.o.Reconcile(h.ctx); n != 0 || !errors.Is(err, ports.ErrBusClosed) {
		t.Fatalf("pass on a closed bus: n=%d err=%v", n, err)
	}
	if n, err := h.o.Reconcile(h.ctx); n != 2 || err != nil {
		t.Fatalf("next pass: n=%d err=%v", n, err)
	}
	for _, m := range h.bus.history(ports.TopicIncomingEvent)[2:] {
		var p ports.IncomingEventPayload
		if err := json.Unmarshal(m.Payload, &p); err != nil || p.Delivery != 2 {
			t.Fatalf("copy = %+v (%v), want delivery 2", p, err)
		}
	}
}
