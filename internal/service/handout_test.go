package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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

func (failingStartInbox) StartProcessing(context.Context, domain.ChannelType, string, time.Time) (bool, error) {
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
	var queued domain.IncomingEvent
	if err := json.Unmarshal(published[0].Payload, &queued); err != nil {
		t.Fatal(err)
	}
	if queued.Text != "請小明整理大安科技上季的報價" {
		t.Fatalf("queued text = %q", queued.Text)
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
