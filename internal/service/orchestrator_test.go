package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func TestNewValidatesDependencies(t *testing.T) {
	h := newHarness(t)
	full := Deps{
		Tasks: h.store.Tasks, Employees: h.store.Employees, Inbox: h.store.Inbox, Conversations: h.store.Conversations,
		Channels: h.channels, Bus: h.bus, Supervisor: h.sup, Employee: h.agent, Tools: h.tools, Clock: h.clock,
	}
	o, err := New(Config{}, full)
	if err != nil {
		t.Fatalf("complete deps: %v", err)
	}
	want := Config{
		Lease: DefaultLease, MaxAttempts: DefaultMaxAttempts, ReconcileGrace: DefaultReconcileGrace,
		ReconcileBatch: DefaultReconcileBatch, RecentTasks: DefaultRecentTasks,
		IncomingGrace: DefaultIncomingGrace, MaxIncomingDeliveries: DefaultMaxIncomingDeliveries,
		InboxRetention: DefaultInboxRetention, DeliveryTimeout: DefaultDeliveryTimeout,
		MinDeliveryAttempts: DefaultMinDeliveryAttempts,
		FeedbackWindow:      DefaultFeedbackWindow, ConversationWindow: DefaultConversationWindow,
		ConversationTurns: DefaultConversationTurns, ConversationRetention: DefaultConversationRetention,
	}
	if o.cfg != want || o.log == nil {
		t.Fatalf("defaults = %+v", o.cfg)
	}

	if _, err := New(Config{}, Deps{}); err == nil {
		t.Fatal("empty deps accepted")
	} else {
		for _, name := range []string{"Tasks", "Employees", "Inbox", "Conversations", "Channels", "Bus", "Supervisor", "Employee", "Tools", "Clock"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error does not name %s: %v", name, err)
			}
		}
	}
	missingClock := full
	missingClock.Clock = nil
	if _, err := New(Config{}, missingClock); err == nil || !strings.Contains(err.Error(), "Clock") {
		t.Fatalf("missing clock: %v", err)
	}
}

func TestAccept(t *testing.T) {
	h := newHarness(t)
	ev := domain.IncomingEvent{
		ID: "evt-a", Channel: domain.ChannelMock, ExternalUserID: boss, Kind: domain.EventText, Text: demoRequest,
	}
	for range 3 {
		if err := h.o.Accept(h.ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	msgs := h.bus.history(ports.TopicIncomingEvent)
	if len(msgs) != 1 || msgs[0].Key != "mock:"+boss {
		t.Fatalf("published = %+v", msgs)
	}
	var decoded ports.IncomingEventPayload
	if err := json.Unmarshal(msgs[0].Payload, &decoded); err != nil || decoded.Event.Text != demoRequest ||
		decoded.Event.ID != ev.ID || decoded.Delivery != 1 {
		t.Fatalf("payload = %s (%v), want the event as delivery 1", msgs[0].Payload, err)
	}
	// Delivering the queued event dispatches the task.
	h.drain()
	if len(h.bossTasks()) != 1 || len(h.cards(xiaoming)) != 1 {
		t.Fatal("accepted event was not processed")
	}
}

// The event is durable before the webhook is acknowledged: a full bus is
// no longer the platform's problem (no error, no forgetting); the
// reconciler hands the event out once the grace period has passed.
func TestAcceptKeepsTheEventWhenTheBusIsFull(t *testing.T) {
	h := newHarness(t)
	ev := domain.IncomingEvent{ID: "evt-b", Channel: domain.ChannelMock, ExternalUserID: boss, Kind: domain.EventText, Text: demoRequest}
	h.bus.failNext(1, ports.ErrBusFull)
	if err := h.o.Accept(h.ctx, ev); err != nil {
		t.Fatalf("err = %v, want nil: the event is stored", err)
	}
	// A platform redelivery is a duplicate now.
	if err := h.o.Accept(h.ctx, ev); err != nil {
		t.Fatal(err)
	}
	if n := len(h.bus.history(ports.TopicIncomingEvent)); n != 0 {
		t.Fatalf("published = %d", n)
	}
	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	h.drain()
	if len(h.bossTasks()) != 1 || len(h.texts(boss)) != 1 {
		t.Fatalf("tasks %d boss texts %q", len(h.bossTasks()), h.texts(boss))
	}
}

func TestAcceptWithoutEventIDIsNeverDeduplicated(t *testing.T) {
	h := newHarness(t)
	ev := domain.IncomingEvent{Channel: domain.ChannelMock, ExternalUserID: boss, Kind: domain.EventText, Text: "x"}
	for range 2 {
		if err := h.o.Accept(h.ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(h.bus.history(ports.TopicIncomingEvent)); n != 2 {
		t.Fatalf("published = %d", n)
	}
}

func TestSubscribeWiring(t *testing.T) {
	h := newHarness(t)
	bus := newFakeBus()
	if err := h.o.Subscribe(bus); err != nil {
		t.Fatal(err)
	}
	if err := h.o.Subscribe(bus); err == nil {
		t.Fatal("second Subscribe on the same bus should fail")
	}
	incoming, advance := bus.handlers[ports.TopicIncomingEvent], bus.handlers[ports.TopicTaskAdvance]
	if incoming == nil || advance == nil {
		t.Fatalf("handlers = %v", bus.handlers)
	}

	// Garbage is dropped, not retried.
	for _, payload := range []string{"{not json", `"a string"`, `{"delivery":1}`} {
		if err := incoming(h.ctx, ports.BusMessage{Payload: []byte(payload)}); err != nil {
			t.Errorf("incoming garbage %q: %v", payload, err)
		}
		if err := advance(h.ctx, ports.BusMessage{Payload: []byte(payload)}); err != nil {
			t.Errorf("advance garbage %q: %v", payload, err)
		}
	}
	if err := advance(h.ctx, ports.BusMessage{Payload: []byte(`{}`)}); err != nil {
		t.Errorf("advance without id: %v", err)
	}

	// A real incoming event is handled.
	payload, _ := json.Marshal(ports.IncomingEventPayload{Event: domain.IncomingEvent{
		ID: "e1", Channel: domain.ChannelMock, ExternalUserID: boss, Kind: domain.EventText, Text: demoRequest,
	}})
	if err := incoming(h.ctx, ports.BusMessage{Payload: payload}); err != nil {
		t.Fatal(err)
	}
	tasks := h.bossTasks()
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d", len(tasks))
	}
	// A real advance is handled.
	payload, _ = json.Marshal(ports.TaskAdvancePayload{TaskID: tasks[0].ID})
	if err := advance(h.ctx, ports.BusMessage{Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if s := h.task(tasks[0].ID).Status; s != domain.StatusWaitingApproval {
		t.Fatalf("status = %s", s)
	}
	// Handler errors propagate so the bus can redeliver.
	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming))
	h.agent.setDraft(failingDrafts(100))
	id := h.dispatch()
	payload, _ = json.Marshal(ports.TaskAdvancePayload{TaskID: id})
	if err := advance(h.ctx, ports.BusMessage{Payload: payload}); !errors.Is(err, errTest) {
		t.Fatalf("advance error = %v", err)
	}
}

func TestReconcile(t *testing.T) {
	h := newHarnessWith(t, Config{ReconcileGrace: time.Minute})
	delivered := h.toApproval()
	stuck := h.dispatch() // DISPATCHED, its advance message lost
	h.bus.clearQueue()
	before := len(h.bus.history(ports.TopicTaskAdvance))

	n, err := h.o.Reconcile(h.ctx)
	if err != nil || n != 0 {
		t.Fatalf("within grace: n=%d err=%v", n, err)
	}

	h.clock.Advance(time.Minute)
	n, err = h.o.Reconcile(h.ctx)
	if err != nil || n != 1 {
		t.Fatalf("after grace: n=%d err=%v", n, err)
	}
	adv := h.bus.history(ports.TopicTaskAdvance)[before:]
	if len(adv) != 1 || adv[0].Key != stuck {
		t.Fatalf("published = %+v", adv)
	}
	var p ports.TaskAdvancePayload
	if err := json.Unmarshal(adv[0].Payload, &p); err != nil || p.TaskID != stuck {
		t.Fatalf("payload = %s", adv[0].Payload)
	}
	h.drain()
	if s := h.task(stuck).Status; s != domain.StatusWaitingApproval {
		t.Fatalf("reconciled task status = %s", s)
	}
	if s := h.task(delivered).Status; s != domain.StatusWaitingApproval {
		t.Fatalf("other task status = %s", s)
	}

	// A full bus stops the pass with the error.
	h.dispatch()
	h.bus.clearQueue()
	h.clock.Advance(time.Minute)
	h.bus.failNext(1, ports.ErrBusFull)
	if n, err := h.o.Reconcile(h.ctx); !errors.Is(err, ports.ErrBusFull) || n != 0 {
		t.Fatalf("full bus: n=%d err=%v", n, err)
	}
}

func TestReconcileRespectsBatch(t *testing.T) {
	h := newHarnessWith(t, Config{ReconcileGrace: time.Second, ReconcileBatch: 2})
	for range 3 {
		h.dispatch()
	}
	h.bus.clearQueue()
	h.clock.Advance(time.Second)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestRunReconcilerRunsImmediatelyAndStops(t *testing.T) {
	h := newHarnessWith(t, Config{ReconcileGrace: time.Second})
	h.dispatch()
	h.bus.clearQueue()
	h.clock.Advance(time.Second)
	h.bus.signal = make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.o.RunReconciler(ctx, time.Hour)
	}()
	select {
	case <-h.bus.signal:
	case <-time.After(10 * time.Second):
		t.Fatal("the first reconcile pass did not run")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunReconciler did not stop")
	}
	if n := h.bus.pending(); n != 1 {
		t.Fatalf("queued = %d", n)
	}
}

func TestRunReconcilerSurvivesErrors(t *testing.T) {
	h := newHarnessWith(t, Config{ReconcileGrace: time.Second})
	h.dispatch()
	h.bus.clearQueue()
	h.clock.Advance(time.Second)
	h.bus.failNext(1, ports.ErrBusFull)

	h.o.reconcileOnce(h.ctx) // a failing pass is logged, not raised
	if n := h.bus.pending(); n != 0 {
		t.Fatalf("queued = %d", n)
	}
	h.o.reconcileOnce(h.ctx) // the next pass succeeds
	if n := h.bus.pending(); n != 1 {
		t.Fatalf("queued = %d", n)
	}

	ctx, cancel := context.WithCancel(h.ctx)
	cancel()
	h.o.RunReconciler(ctx, 0) // non-positive interval falls back; returns once ctx is done
}
