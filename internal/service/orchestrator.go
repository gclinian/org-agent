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
	DefaultLease                 = 3 * time.Minute
	DefaultMaxAttempts           = 3
	DefaultReconcileGrace        = 30 * time.Second
	DefaultReconcileBatch        = 50
	DefaultRecentTasks           = 10
	DefaultIncomingGrace         = 5 * time.Minute
	DefaultMaxIncomingDeliveries = 5
	DefaultInboxRetention        = 7 * 24 * time.Hour
	DefaultDeliveryTimeout       = 10 * time.Minute
	DefaultMinDeliveryAttempts   = 5
	DefaultFeedbackWindow        = 30 * time.Minute
	DefaultConversationWindow    = 30 * time.Minute
	DefaultConversationTurns     = 8
	DefaultConversationRetention = 24 * time.Hour
)

// inboxPurgeInterval is how often RunReconciler purges the inbox and the
// conversation history. Purging is housekeeping, so once an hour is plenty.
const inboxPurgeInterval = time.Hour

// Config tunes the orchestrator. Zero values select the defaults above.
type Config struct {
	// Lease is how long one drafting run may hold a task. The agent itself
	// gets draftTimeout(Lease) of it; the rest is kept for storing the
	// draft and delivering its card.
	Lease time.Duration
	// MaxAttempts is the number of attempts per phase (drafting, execution)
	// before the task FAILS.
	MaxAttempts int
	// ReconcileGrace is how long a task may sit untouched before the
	// reconciler nudges it.
	ReconcileGrace time.Duration
	// ReconcileBatch is the maximum number of tasks, and separately of
	// inbound events, one reconcile pass publishes.
	ReconcileBatch int
	// RecentTasks is how many of a supervisor's latest tasks are shown to
	// the supervisor agent.
	RecentTasks int
	// IncomingGrace is how long an accepted inbound event may stay
	// unprocessed after it was last handed out (or a worker started on it)
	// before the reconciler hands it out again; it is also how long a copy
	// that started keeps every other copy away (StartProcessing busyFor).
	// The handling of one copy is cut off at incomingTimeout(IncomingGrace),
	// safely before that, so a copy is never handed out while the event is
	// still being handled (see incomingSafetyMargin). The
	// default covers one supervisor turn: an LLM call of up to three
	// attempts of 60s each, plus back-off.
	IncomingGrace time.Duration
	// MaxIncomingDeliveries is how often an inbound event is handed out
	// (the first time included) before it is abandoned and the sender is
	// asked to send it again.
	MaxIncomingDeliveries int
	// InboxRetention is how long processed inbound events are kept for
	// de-duplication before PurgeInbox deletes them.
	InboxRetention time.Duration
	// DeliveryTimeout bounds how long an approval card or a closing message
	// is retried, measured from the first failure of the current run
	// (Task.DeliveryFailedSince). Once it has passed AND the run counts at
	// least MinDeliveryAttempts failed rounds, an undeliverable card FAILS
	// the task and undeliverable closing messages are abandoned.
	DeliveryTimeout time.Duration
	// MinDeliveryAttempts is how many failed rounds the current run must
	// count (Task.DeliveryFailures) before it is given up. A round is one
	// task.advance message: its first delivery records a failure, the bus's
	// quick redeliveries of the same message record none. A new round comes
	// from the reconciler, which publishes again a task whose last recorded
	// failure is at least ReconcileGrace old, so rounds are at least a grace
	// apart. Time alone is not enough: two isolated rounds on either side of
	// a downtime are not an outage of the recipient's channel.
	MinDeliveryAttempts int
	// FeedbackWindow is how long after a rejection the text of a sender who
	// can also dispatch work is taken as revision feedback (unless it names
	// one of their subordinates); later texts are treated as new
	// instructions. Text the channel marks as explicit feedback
	// (IncomingEvent.ExplicitFeedback) and the text of senders who cannot
	// dispatch are not limited.
	FeedbackWindow time.Duration
	// ConversationWindow and ConversationTurns bound the conversation
	// history shown to the supervisor agent: turns of the last
	// ConversationWindow, at most ConversationTurns of them.
	ConversationWindow time.Duration
	ConversationTurns  int
	// ConversationRetention is how long conversation turns are kept before
	// the periodic purge deletes them. Only the last ConversationWindow is
	// ever read, and the turns hold what people typed.
	ConversationRetention time.Duration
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
	if c.IncomingGrace <= 0 {
		c.IncomingGrace = DefaultIncomingGrace
	}
	if c.MaxIncomingDeliveries <= 0 {
		c.MaxIncomingDeliveries = DefaultMaxIncomingDeliveries
	}
	if c.InboxRetention <= 0 {
		c.InboxRetention = DefaultInboxRetention
	}
	if c.DeliveryTimeout <= 0 {
		c.DeliveryTimeout = DefaultDeliveryTimeout
	}
	if c.MinDeliveryAttempts <= 0 {
		c.MinDeliveryAttempts = DefaultMinDeliveryAttempts
	}
	if c.FeedbackWindow <= 0 {
		c.FeedbackWindow = DefaultFeedbackWindow
	}
	if c.ConversationWindow <= 0 {
		c.ConversationWindow = DefaultConversationWindow
	}
	if c.ConversationTurns <= 0 {
		c.ConversationTurns = DefaultConversationTurns
	}
	if c.ConversationRetention <= 0 {
		c.ConversationRetention = DefaultConversationRetention
	}
	return c
}

// draftSafetyMargin is the part of the lease kept back from the employee
// agent: a sixth of the lease, at most one minute (30s of the default 3m
// lease). It is the time left inside the lease for storing the draft
// (WAITING_APPROVAL) and delivering its card, so a draft that uses its whole
// budget is not thrown away by a deadline that also kills its persistence.
func draftSafetyMargin(lease time.Duration) time.Duration {
	return min(lease/6, time.Minute)
}

// draftTimeout is how long the employee agent may draft: Lease minus
// draftSafetyMargin(Lease).
func draftTimeout(lease time.Duration) time.Duration {
	return lease - draftSafetyMargin(lease)
}

// Timing of one inbound event. Three durations, all derived from
// Config.IncomingGrace, keep two copies of an event from being handled at
// the same time:
//
//   - incomingTimeout(grace) = grace - incomingSafetyMargin(grace) bounds
//     the handling of one copy, measured from just before its
//     StartProcessing call (so a slow inbox call is taken out of the
//     handling, not added to it);
//   - incomingMarkTimeout(grace) bounds marking the event processed after
//     the handling, and fits inside the margin;
//   - the rest of the margin, incomingSkewTolerance(grace), is what the
//     design tolerates of clock skew between replicas.
//
// A copy that started is therefore done (handled and marked, or cut off)
// before grace has passed on its own clock. Another replica refuses every
// other copy for busyFor = grace after that start (StartProcessing) and
// hands the event out again only a grace after it (ClaimStale), both read
// on that replica's clock; as long as the clocks differ by less than the
// skew tolerance, no second copy runs while the first is still at work.
// With the default 5m grace: 4m30s of handling, 10s for the mark and 20s of
// clock skew.

// incomingSafetyMargin is the part of IncomingGrace kept back from the
// handling of one inbound event: a sixth of the grace, at most 30 seconds.
// It holds the time for marking the event processed and the clock skew the
// design tolerates.
func incomingSafetyMargin(grace time.Duration) time.Duration {
	return min(grace/6, 30*time.Second)
}

// incomingTimeout is how long the handling of one inbound event may take:
// IncomingGrace minus incomingSafetyMargin(IncomingGrace). A handling cut
// off by it answers nothing and fails, so the event is handled again later.
func incomingTimeout(grace time.Duration) time.Duration {
	return grace - incomingSafetyMargin(grace)
}

// incomingMarkTimeout bounds MarkProcessed after a handled event: a third of
// the safety margin (10s of the default 30s), never more than
// cleanupTimeout.
func incomingMarkTimeout(grace time.Duration) time.Duration {
	return min(incomingSafetyMargin(grace)/3, cleanupTimeout)
}

// incomingSkewTolerance is the clock skew between replicas that cannot make
// two copies of an event run at once: the safety margin minus the time
// marking it processed may take.
func incomingSkewTolerance(grace time.Duration) time.Duration {
	return incomingSafetyMargin(grace) - incomingMarkTimeout(grace)
}

// cleanupTimeout bounds work that must still happen after the handler's
// context ended: releasing a lease, storing a finished draft, marking an
// event processed.
const cleanupTimeout = 10 * time.Second

// detached returns a context that keeps ctx's values but not its
// cancellation, bounded by cleanupTimeout. It is for short bookkeeping that
// must not be lost because the delivery was cancelled (shutdown, handler
// time-out) right after the real work finished.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// Deps are the ports the orchestrator drives. Every field except Logger is
// required; a nil Logger means slog.Default().
type Deps struct {
	Tasks     ports.TaskRepository
	Employees ports.EmployeeRepository
	Inbox     ports.EventInbox
	// Conversations stores what supervisors and their agent said to each
	// other, so a clarifying question can be answered on any replica.
	Conversations ports.ConversationRepository
	Channels      ports.ChannelRegistry
	Bus           ports.EventBus
	Supervisor    ports.SupervisorAgent
	Employee      ports.EmployeeAgent
	Tools         ports.ToolRegistry
	Clock         ports.Clock
	Logger        *slog.Logger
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
	check("Conversations", d.Conversations == nil)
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
	convos     ports.ConversationRepository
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
		convos:     deps.Conversations,
		channels:   deps.Channels,
		bus:        deps.Bus,
		supervisor: deps.Supervisor,
		employee:   deps.Employee,
		tools:      deps.Tools,
		clock:      deps.Clock,
		log:        log,
	}, nil
}

// Accept is the webhook edge. It stores ev in the durable inbox before the
// webhook is acknowledged, then queues it on TopicIncomingEvent:
//
//   - what the user typed is cleaned first (domain.IncomingEvent.Sanitized):
//     a NUL character or invalid UTF-8 can neither make intake fail nor make
//     one storage backend behave differently from another. The event's ID,
//     channel and sender are cleaned the same way (domain.CleanText), so the
//     inbox row, the queued copy (which travels as JSON) and the task
//     de-duplication key all carry the same ID;
//   - an event without an ID gets a generated one, so it can be stored (it
//     is then never de-duplicated, as before);
//   - a duplicate (platform redelivery, a second replica) is dropped (nil);
//   - a storage failure is returned, so the webhook fails and the platform
//     may redeliver;
//   - a failed publish is only logged: the event is already durable and the
//     reconciler hands it out again after Config.IncomingGrace.
//
// The queued copy carries delivery 1, the hand-out Record just made (see
// onIncoming for how copies are told apart).
func (o *Orchestrator) Accept(ctx context.Context, ev domain.IncomingEvent) error {
	ev = ev.Sanitized()
	ev.ID = domain.CleanText(ev.ID)
	ev.Channel = domain.ChannelType(domain.CleanText(string(ev.Channel)))
	ev.ExternalUserID = domain.CleanText(ev.ExternalUserID)
	if ev.ID == "" {
		ev.ID = generatedEventPrefix + domain.NewID()
	}
	log := o.log.With(slog.String("channel", ev.Channel.String()), slog.String("event_id", ev.ID))
	first, err := o.inbox.Record(ctx, ev, o.clock.Now())
	if err != nil {
		return fmt.Errorf("record event %s: %w", ev.ID, err)
	}
	if !first {
		log.Debug("duplicate event dropped")
		return nil
	}
	if err := o.publishIncoming(ctx, ev, 1); err != nil {
		log.Warn("cannot queue accepted event; the reconciler will hand it out again",
			slog.Duration("after", o.cfg.IncomingGrace), slog.Any("error", err))
	}
	return nil
}

// generatedEventPrefix marks event IDs made up by Accept for platforms that
// send none.
const generatedEventPrefix = "local-"

// publishIncoming queues a copy of ev for the inbox hand-out numbered
// delivery (ports.IncomingEventPayload).
func (o *Orchestrator) publishIncoming(ctx context.Context, ev domain.IncomingEvent, delivery int) error {
	payload, err := json.Marshal(ports.IncomingEventPayload{Event: ev, Delivery: delivery})
	if err != nil {
		return fmt.Errorf("encode event: %w", err)
	}
	return o.bus.Publish(ctx, ports.TopicIncomingEvent, incomingKey(ev), payload)
}

// incomingKey is the ordering key of ev on TopicIncomingEvent: one lane per
// sender, so one user's events stay in order.
func incomingKey(ev domain.IncomingEvent) string {
	return ev.Channel.String() + ":" + ev.ExternalUserID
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

// onIncoming handles one queued copy of an inbound event and, once it was
// handled, marks the event processed in the inbox.
//
// The copy first tells the inbox it starts (StartProcessing with the copy's
// delivery number and busyFor = Config.IncomingGrace). Any copy may start,
// whichever hand-out it came from: the first to reach a worker handles the
// event. It is dropped only when the event is already processed (handled,
// or abandoned, by another copy) or while another copy is handling it: for
// busyFor after that copy started, unless it stopped. The handling itself
// is cut off at incomingTimeout(IncomingGrace) after the start, and the
// mark that follows is bounded by incomingMarkTimeout, so a copy is done
// before busyFor ends and before the reconciler may hand the event out
// again. Together this means at most one copy handles an event at a time
// and none does once it is processed, within the clock skew described at
// incomingSafetyMargin.
//
// A copy that fails returns its error and the bus retries that same copy,
// which may start again. Should the bus give up (or the process die), the
// reconciler hands the event out again a grace after the start. When the
// handling ended because the worker itself is shutting down (ctx was
// cancelled), the copy gives the event up at once (StopProcessing), so
// another replica's reconciler hands it out at its next pass instead of a
// full grace later.
func (o *Orchestrator) onIncoming(ctx context.Context, msg ports.BusMessage) error {
	var p ports.IncomingEventPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil || p.Event.Channel == "" {
		if err == nil {
			err = errors.New("payload has no event")
		}
		o.log.Error("dropping undecodable incoming event",
			slog.String("message_id", msg.ID), slog.Any("error", err))
		return nil
	}
	ev := p.Event
	start := o.clock.Now()
	if ev.ID != "" {
		proceed, err := o.inbox.StartProcessing(ctx, ev.Channel, ev.ID, p.Delivery, start, o.cfg.IncomingGrace)
		if err != nil {
			return fmt.Errorf("start processing event %s: %w", ev.ID, err)
		}
		if !proceed {
			o.log.Debug("copy dropped: the event is processed or another copy is handling it",
				slog.String("channel", ev.Channel.String()), slog.String("event_id", ev.ID),
				slog.Int("delivery", p.Delivery), slog.String("message_id", msg.ID))
			return nil
		}
	}
	budget := incomingTimeout(o.cfg.IncomingGrace) - o.clock.Now().Sub(start)
	if budget <= 0 {
		return fmt.Errorf("start processing event %s: the handling time ran out before it began", ev.ID)
	}
	hctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if err := o.HandleIncoming(hctx, ev); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			o.stopProcessing(ctx, ev, p.Delivery)
		}
		return err
	}
	o.markProcessed(ctx, ev)
	return nil
}

// stopProcessing gives up an event whose handling the worker's own
// shutdown interrupted, so that it is handed out again at the next
// reconcile pass. It runs detached from ctx, which is already cancelled. A
// failure is only logged: the event is then handed out a grace after its
// start, as after a crash.
func (o *Orchestrator) stopProcessing(ctx context.Context, ev domain.IncomingEvent, delivery int) {
	if ev.ID == "" {
		return
	}
	sctx, cancel := detached(ctx)
	defer cancel()
	log := o.log.With(slog.String("channel", ev.Channel.String()), slog.String("event_id", ev.ID),
		slog.Int("delivery", delivery))
	if err := o.inbox.StopProcessing(sctx, ev.Channel, ev.ID, delivery); err != nil {
		log.Warn("cannot give up an interrupted event; it is handed out again after the grace", slog.Any("error", err))
		return
	}
	log.Info("handling interrupted by shutdown; event given up for another worker")
}

// markProcessed records that ev needs no more processing. It runs detached
// from ctx, bounded by incomingMarkTimeout: the event was handled, and
// losing the mark to a cancellation would let the reconciler hand it out
// and process it a second time. A failure is logged, not returned, for the
// same reason: a redelivery now would repeat the replies just as surely as
// the reconciler will.
func (o *Orchestrator) markProcessed(ctx context.Context, ev domain.IncomingEvent) {
	if ev.ID == "" {
		return
	}
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), incomingMarkTimeout(o.cfg.IncomingGrace))
	defer cancel()
	if err := o.inbox.MarkProcessed(mctx, ev.Channel, ev.ID, o.clock.Now()); err != nil {
		o.log.Error("cannot mark event processed; the reconciler will process it again",
			slog.String("channel", ev.Channel.String()), slog.String("event_id", ev.ID), slog.Any("error", err))
	}
}

// onAdvance handles one delivery of a TopicTaskAdvance message. A
// redelivery (msg.Attempt > 1) is marked on the context, so a delivery that
// fails again is not recorded as another failure: the bus's quick retries
// of one message count as one failed round (see noteDeliveryFailure).
func (o *Orchestrator) onAdvance(ctx context.Context, msg ports.BusMessage) error {
	var p ports.TaskAdvancePayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil || p.TaskID == "" {
		o.log.Error("dropping undecodable task advance",
			slog.String("message_id", msg.ID), slog.Any("error", err))
		return nil
	}
	if msg.Attempt > 1 {
		ctx = context.WithValue(ctx, redeliveryKey{}, true)
	}
	return o.AdvanceTask(ctx, p.TaskID)
}

// redeliveryKey marks the context of a bus redelivery (onAdvance).
type redeliveryKey struct{}

// isRedelivery reports whether ctx belongs to a bus redelivery.
func isRedelivery(ctx context.Context) bool {
	marked, _ := ctx.Value(redeliveryKey{}).(bool)
	return marked
}

// Reconcile recovers work whose bus message was lost. It publishes
// TopicTaskAdvance for every task that looks stuck, then hands out again the
// inbound events that were accepted but not processed within
// Config.IncomingGrace of their last hand-out (abandoning those handed out
// more than Config.MaxIncomingDeliveries times). It returns how many
// messages were published, joined with what failed. Task publishing stops
// at the first failure, and inbound events are not claimed in such a pass.
// An inbound event whose sender's lane is full holds back only that
// sender's later events, not the other senders'; any other publish failure
// stops the pass (see reconcileEvents). Claimed events that could not be
// published are released, so a full bus does not use up their deliveries.
//
// Every copy carries the number of its hand-out (InboxEntry.Deliveries). A
// copy handed out again never makes an event handled twice: a worker drops a
// copy of an event that is processed or that another copy is handling, and
// the handling of a copy ends before the grace after which the reconciler
// may hand the event out again (see onIncoming and incomingSafetyMargin).
// An event a worker gave up at shutdown (StopProcessing) is handed out at
// the next pass.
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
	n, err := o.reconcileEvents(ctx)
	return len(ids) + n, err
}

// reconcileEvents re-publishes stale inbound events and returns how many it
// published. Claimed events that do not reach the bus are released (they
// keep their deliveries and are due again at once):
//
//   - when the sender's lane is full (ports.ErrBusFull), that event and every
//     later one of the batch from the same sender (same ordering key: they
//     must not overtake it) are released, and the pass goes on with the
//     other senders' events, whose lanes may have room;
//   - on any other publish failure (a closed bus, a cancelled context) that
//     event and every later one of the batch are released and the pass
//     stops.
func (o *Orchestrator) reconcileEvents(ctx context.Context) (int, error) {
	entries, err := o.inbox.ClaimStale(ctx, o.clock.Now(), o.cfg.IncomingGrace, o.cfg.ReconcileBatch)
	if err != nil {
		return 0, fmt.Errorf("claim stale inbound events: %w", err)
	}
	published := 0
	var errs []error
	full := map[string]bool{} // ordering keys whose lane was full in this pass
	for i, e := range entries {
		if full[incomingKey(e.Event)] {
			continue // released with the event its lane refused
		}
		if e.Deliveries > o.cfg.MaxIncomingDeliveries {
			if err := o.abandonEvent(ctx, e); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := o.publishIncoming(ctx, e.Event, e.Deliveries); err != nil {
			errs = append(errs, fmt.Errorf("re-publish event %s: %w", e.Event.ID, err))
			laneFull := errors.Is(err, ports.ErrBusFull)
			if laneFull {
				full[incomingKey(e.Event)] = true
			}
			var unsent []ports.InboxEntry
			for _, later := range entries[i:] {
				if laneFull && incomingKey(later.Event) != incomingKey(e.Event) {
					continue
				}
				if !laneFull && full[incomingKey(later.Event)] {
					continue // already released
				}
				unsent = append(unsent, later)
			}
			if err := o.releaseEvents(ctx, unsent); err != nil {
				errs = append(errs, err)
			}
			if laneFull {
				continue
			}
			break
		}
		o.log.Info("inbound event handed out again",
			slog.String("channel", e.Event.Channel.String()), slog.String("event_id", e.Event.ID),
			slog.Int("delivery", e.Deliveries))
		published++
	}
	return published, errors.Join(errs...)
}

// releaseEvents hands claims that never reached the bus back to the inbox.
// It runs detached from ctx, because a publish often fails for the very
// reason that ctx ended. An event that cannot be released is only claimed
// again after the grace, with one delivery used up.
func (o *Orchestrator) releaseEvents(ctx context.Context, entries []ports.InboxEntry) error {
	rctx, cancel := detached(ctx)
	defer cancel()
	var errs []error
	for _, e := range entries {
		if err := o.inbox.Release(rctx, e.Event.Channel, e.Event.ID); err != nil {
			errs = append(errs, fmt.Errorf("release event %s: %w", e.Event.ID, err))
		}
	}
	return errors.Join(errs...)
}

// abandonEvent gives up on an inbound event that failed too often: it is
// marked processed, logged as an error, and its sender is asked, once and
// best effort, to send it again. Being processed, the event is never handled
// any more: copies still queued are dropped when they come up.
func (o *Orchestrator) abandonEvent(ctx context.Context, e ports.InboxEntry) error {
	ev := e.Event
	log := o.log.With(slog.String("channel", ev.Channel.String()), slog.String("event_id", ev.ID),
		slog.String("kind", string(ev.Kind)), slog.Int("deliveries", e.Deliveries))
	if err := o.inbox.MarkProcessed(ctx, ev.Channel, ev.ID, o.clock.Now()); err != nil {
		// Not marked: it is claimed again later, and the sender is told then.
		return fmt.Errorf("abandon event %s: %w", ev.ID, err)
	}
	log.Error("inbound event abandoned after repeated processing failures")
	notice, ok := msgEventAbandoned(ev)
	if !ok {
		return nil
	}
	adapter, registered := o.channels.Get(ev.Channel)
	if !registered {
		log.Warn("cannot tell the sender: channel adapter not registered")
		return nil
	}
	if err := adapter.SendMessage(ctx, ev.ExternalUserID, domain.TextMessage(notice)); err != nil {
		log.Warn("cannot tell the sender that the event was abandoned", slog.Any("error", err))
	}
	return nil
}

// PurgeInbox deletes processed inbound events older than
// Config.InboxRetention and returns how many were removed. Unprocessed
// events are never purged. RunReconciler calls it about once an hour.
func (o *Orchestrator) PurgeInbox(ctx context.Context) (int64, error) {
	n, err := o.inbox.Purge(ctx, o.clock.Now().Add(-o.cfg.InboxRetention))
	if err != nil {
		return 0, fmt.Errorf("purge inbox: %w", err)
	}
	return n, nil
}

// PurgeConversations deletes conversation turns older than
// Config.ConversationRetention and returns how many were removed.
// RunReconciler calls it about once an hour, together with PurgeInbox.
func (o *Orchestrator) PurgeConversations(ctx context.Context) (int64, error) {
	if o.convos == nil {
		return 0, nil
	}
	n, err := o.convos.Purge(ctx, o.clock.Now().Add(-o.cfg.ConversationRetention))
	if err != nil {
		return 0, fmt.Errorf("purge conversations: %w", err)
	}
	return n, nil
}

// RunReconciler calls Reconcile immediately and then every interval until
// ctx is done, and purges the inbox and the conversation history on the
// first pass and then about once an hour. Errors are logged; it never
// panics. A non-positive interval falls back to Config.ReconcileGrace.
func (o *Orchestrator) RunReconciler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = o.cfg.ReconcileGrace
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastPurge time.Time
	for {
		o.reconcileOnce(ctx)
		lastPurge = o.purgeIfDue(ctx, lastPurge)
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
		o.log.Info("reconciler re-queued work", slog.Int("published", n))
	}
}

// purgeIfDue purges the inbox and the conversation history when
// inboxPurgeInterval has passed since lastPurge (or it never ran) and
// returns the time of the latest attempt. One failing purge does not keep
// the other from running, and neither is retried before the next interval:
// it is housekeeping.
func (o *Orchestrator) purgeIfDue(ctx context.Context, lastPurge time.Time) time.Time {
	now := o.clock.Now()
	if !lastPurge.IsZero() && now.Sub(lastPurge) < inboxPurgeInterval {
		return lastPurge
	}
	o.purge(ctx, "processed inbound events", o.PurgeInbox)
	o.purge(ctx, "conversation turns", o.PurgeConversations)
	return now
}

// purge runs one housekeeping purge and logs its outcome; it never panics.
func (o *Orchestrator) purge(ctx context.Context, what string, run func(context.Context) (int64, error)) {
	defer func() {
		if r := recover(); r != nil {
			o.log.Error("purge panicked", slog.String("what", what), slog.Any("panic", r))
		}
	}()
	n, err := run(ctx)
	switch {
	case err != nil && ctx.Err() == nil:
		o.log.Error("purge failed", slog.String("what", what), slog.Any("error", err))
	case n > 0:
		o.log.Info("purged "+what, slog.Int64("deleted", n))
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
