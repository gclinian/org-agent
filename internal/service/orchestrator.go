// Package service is the core of org-agent: the orchestrator that turns
// inbound chat events into tasks, drives every task through its state
// machine (drafting, approval, execution, closing report) and routes
// messages to employees on whichever channel reaches them.
//
// The orchestrator keeps no state of its own. Everything it needs lives in
// the TaskRepository, and every unit of work is a bus message that only
// points at stored state, so any number of replicas can run side by side:
// compare-and-swap transitions, work leases with fencing attempts, card
// revisions and tool idempotency keys make every step safe to repeat.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Defaults applied by New to zero (or negative) Config fields.
const (
	DefaultLease          = 3 * time.Minute
	DefaultMaxAttempts    = 3
	DefaultReconcileGrace = 30 * time.Second
	DefaultReconcileBatch = 50
	DefaultRecentTasks    = 10
)

// Config tunes the orchestrator. Zero values select the defaults above.
type Config struct {
	// Lease is how long one drafting run may hold a task.
	Lease time.Duration
	// MaxAttempts is the number of attempts per phase (drafting, execution)
	// before the task FAILS.
	MaxAttempts int
	// ReconcileGrace is how long a task may sit untouched before the
	// reconciler nudges it.
	ReconcileGrace time.Duration
	// ReconcileBatch is the maximum number of tasks one reconcile pass
	// publishes.
	ReconcileBatch int
	// RecentTasks is how many of a supervisor's latest tasks are shown to
	// the supervisor agent.
	RecentTasks int
}

func (c Config) withDefaults() Config {
	if c.Lease <= 0 {
		c.Lease = DefaultLease
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.ReconcileGrace <= 0 {
		c.ReconcileGrace = DefaultReconcileGrace
	}
	if c.ReconcileBatch <= 0 {
		c.ReconcileBatch = DefaultReconcileBatch
	}
	if c.RecentTasks <= 0 {
		c.RecentTasks = DefaultRecentTasks
	}
	return c
}

// Deps are the ports the orchestrator drives. Every field except Logger is
// required; a nil Logger means slog.Default().
type Deps struct {
	Tasks      ports.TaskRepository
	Employees  ports.EmployeeRepository
	Inbox      ports.EventInbox
	Channels   ports.ChannelRegistry
	Bus        ports.EventBus
	Supervisor ports.SupervisorAgent
	Employee   ports.EmployeeAgent
	Tools      ports.ToolRegistry
	Clock      ports.Clock
	Logger     *slog.Logger
}

func (d Deps) validate() error {
	var missing []error
	check := func(name string, absent bool) {
		if absent {
			missing = append(missing, fmt.Errorf("service: dependency %s is required", name))
		}
	}
	check("Tasks", d.Tasks == nil)
	check("Employees", d.Employees == nil)
	check("Inbox", d.Inbox == nil)
	check("Channels", d.Channels == nil)
	check("Bus", d.Bus == nil)
	check("Supervisor", d.Supervisor == nil)
	check("Employee", d.Employee == nil)
	check("Tools", d.Tools == nil)
	check("Clock", d.Clock == nil)
	return errors.Join(missing...)
}

// Orchestrator is the task state machine and approval workflow. It is safe
// for concurrent use and holds no per-task state in memory.
type Orchestrator struct {
	cfg        Config
	tasks      ports.TaskRepository
	employees  ports.EmployeeRepository
	inbox      ports.EventInbox
	channels   ports.ChannelRegistry
	bus        ports.EventBus
	supervisor ports.SupervisorAgent
	employee   ports.EmployeeAgent
	tools      ports.ToolRegistry
	clock      ports.Clock
	log        *slog.Logger
}

// New returns an orchestrator. It fails when a required dependency is
// missing.
func New(cfg Config, deps Deps) (*Orchestrator, error) {
	if err := deps.validate(); err != nil {
		return nil, err
	}
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Orchestrator{
		cfg:        cfg.withDefaults(),
		tasks:      deps.Tasks,
		employees:  deps.Employees,
		inbox:      deps.Inbox,
		channels:   deps.Channels,
		bus:        deps.Bus,
		supervisor: deps.Supervisor,
		employee:   deps.Employee,
		tools:      deps.Tools,
		clock:      deps.Clock,
		log:        log,
	}, nil
}

// Accept is the webhook edge: it de-duplicates ev and queues it on
// TopicIncomingEvent. A duplicate is dropped silently (nil). When the event
// cannot be queued it is forgotten again, so the platform's redelivery is
// accepted, and the error is returned wrapped (errors.Is(err,
// ports.ErrBusFull) holds for a full queue).
func (o *Orchestrator) Accept(ctx context.Context, ev domain.IncomingEvent) error {
	log := o.log.With(slog.String("channel", ev.Channel.String()), slog.String("event_id", ev.ID))
	first, err := o.inbox.MarkSeen(ctx, ev.Channel, ev.ID)
	if err != nil {
		return fmt.Errorf("mark event %s seen: %w", ev.ID, err)
	}
	if !first {
		log.Debug("duplicate event dropped")
		return nil
	}
	err = o.publishIncoming(ctx, ev)
	if err == nil {
		return nil
	}
	// The forget must happen even when the request context is gone,
	// otherwise the redelivered event would be dropped as a duplicate.
	if ferr := o.inbox.Forget(context.WithoutCancel(ctx), ev.Channel, ev.ID); ferr != nil {
		log.Error("cannot forget unqueued event; its redelivery will be dropped", slog.Any("error", ferr))
	}
	return fmt.Errorf("queue event %s: %w", ev.ID, err)
}

func (o *Orchestrator) publishIncoming(ctx context.Context, ev domain.IncomingEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("encode event: %w", err)
	}
	key := ev.Channel.String() + ":" + ev.ExternalUserID
	return o.bus.Publish(ctx, ports.TopicIncomingEvent, key, payload)
}

// publishAdvance asks some worker to look at the task.
func (o *Orchestrator) publishAdvance(ctx context.Context, taskID string) error {
	payload, err := json.Marshal(ports.TaskAdvancePayload{TaskID: taskID})
	if err != nil {
		return fmt.Errorf("encode advance payload: %w", err)
	}
	if err := o.bus.Publish(ctx, ports.TopicTaskAdvance, taskID, payload); err != nil {
		return fmt.Errorf("publish advance of task %s: %w", taskID, err)
	}
	return nil
}

// nudge publishes an advance after a state change that is already durable.
// A failure is logged, not returned: the task's stored state says what to do
// next and the reconciler will publish it again after the grace period.
func (o *Orchestrator) nudge(ctx context.Context, taskID string) {
	if err := o.publishAdvance(ctx, taskID); err != nil {
		o.log.Warn("cannot queue task; the reconciler will pick it up",
			slog.String("task_id", taskID), slog.Any("error", err))
	}
}

// Subscribe registers the orchestrator's handlers for TopicIncomingEvent and
// TopicTaskAdvance on bus.
func (o *Orchestrator) Subscribe(bus ports.EventBus) error {
	if err := bus.Subscribe(ports.TopicIncomingEvent, o.onIncoming); err != nil {
		return fmt.Errorf("subscribe %s: %w", ports.TopicIncomingEvent, err)
	}
	if err := bus.Subscribe(ports.TopicTaskAdvance, o.onAdvance); err != nil {
		return fmt.Errorf("subscribe %s: %w", ports.TopicTaskAdvance, err)
	}
	return nil
}

func (o *Orchestrator) onIncoming(ctx context.Context, msg ports.BusMessage) error {
	var ev domain.IncomingEvent
	if err := json.Unmarshal(msg.Payload, &ev); err != nil {
		o.log.Error("dropping undecodable incoming event",
			slog.String("message_id", msg.ID), slog.Any("error", err))
		return nil
	}
	return o.HandleIncoming(ctx, ev)
}

func (o *Orchestrator) onAdvance(ctx context.Context, msg ports.BusMessage) error {
	var p ports.TaskAdvancePayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil || p.TaskID == "" {
		o.log.Error("dropping undecodable task advance",
			slog.String("message_id", msg.ID), slog.Any("error", err))
		return nil
	}
	return o.AdvanceTask(ctx, p.TaskID)
}

// Reconcile publishes TopicTaskAdvance for every task that looks stuck and
// returns how many were published. It stops at the first publish failure.
func (o *Orchestrator) Reconcile(ctx context.Context) (int, error) {
	ids, err := o.tasks.ListNeedingAttention(ctx, o.clock.Now(), o.cfg.ReconcileGrace, o.cfg.ReconcileBatch)
	if err != nil {
		return 0, fmt.Errorf("list tasks needing attention: %w", err)
	}
	for i, id := range ids {
		if err := o.publishAdvance(ctx, id); err != nil {
			return i, err
		}
	}
	return len(ids), nil
}

// RunReconciler calls Reconcile immediately and then every interval until
// ctx is done. Errors are logged; it never panics. A non-positive interval
// falls back to Config.ReconcileGrace.
func (o *Orchestrator) RunReconciler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = o.cfg.ReconcileGrace
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		o.reconcileOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (o *Orchestrator) reconcileOnce(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			o.log.Error("reconcile pass panicked", slog.Any("panic", r))
		}
	}()
	n, err := o.Reconcile(ctx)
	switch {
	case err != nil && ctx.Err() == nil:
		o.log.Error("reconcile pass failed", slog.Int("published", n), slog.Any("error", err))
	case n > 0:
		o.log.Info("reconciler re-queued tasks", slog.Int("published", n))
	}
}

// errIllegalTransition marks a status change the state machine forbids:
// a programming error, never a runtime condition.
var errIllegalTransition = errors.New("illegal task status transition")

// transition validates tr against the state machine, stamps it with the
// clock and applies it. ports.ErrConflict passes through wrapped.
func (o *Orchestrator) transition(ctx context.Context, tr ports.TaskTransition) (*domain.Task, error) {
	for _, from := range tr.From {
		if from != tr.To && !domain.CanTransition(from, tr.To) {
			return nil, fmt.Errorf("task %s: %w: %s -> %s", tr.TaskID, errIllegalTransition, from, tr.To)
		}
	}
	tr.Now = o.clock.Now()
	t, err := o.tasks.Transition(ctx, tr)
	if err != nil {
		return nil, fmt.Errorf("transition task %s to %s: %w", tr.TaskID, tr.To, err)
	}
	return t, nil
}

// recordEvent appends an audit entry stamped by the clock.
func (o *Orchestrator) recordEvent(ctx context.Context, ev domain.TaskEvent) error {
	ev.CreatedAt = o.clock.Now()
	if err := o.tasks.AppendEvent(ctx, ev); err != nil {
		return fmt.Errorf("record %s event on task %s: %w", ev.Type, ev.TaskID, err)
	}
	return nil
}

// statusEvent is the audit entry of a status change made by actor.
func statusEvent(actor string, fields map[string]any) *domain.TaskEvent {
	return &domain.TaskEvent{Type: domain.TaskEventStatusChanged, Actor: actor, Payload: jsonPayload(fields)}
}

// jsonPayload encodes an audit payload. The values used in this package are
// strings, numbers and plain structs, which always encode; should encoding
// ever fail the event is still recorded, only without a payload.
func jsonPayload(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{"payload_error":"unencodable"}`)
	}
	return b
}

func intPtr(n int) *int { return &n }

func strPtr(s string) *string { return &s }
