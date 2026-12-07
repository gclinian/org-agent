// Package bus provides EventBus implementations.
//
// InProcess is a partitioned, in-memory worker pool deliberately shaped like
// a Kafka consumer group: every topic has a fixed number of ordering lanes,
// a message's key picks its lane, and each lane is drained by exactly one
// goroutine. That keeps per-key ordering while different keys run in
// parallel, and lets a NATS JetStream or Kafka adapter replace it later
// without changing any handler.
//
// Messages live only in memory. This is safe by design: every message is
// just a pointer to state stored in PostgreSQL, handlers are idempotent, and
// a reconciler re-publishes any work that did not complete. Losing a queued
// message on a crash, or a waiting retry on shutdown, delays work; it never
// loses it.
package bus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Default configuration values used when a Config field is zero.
const (
	DefaultWorkers        = 8
	DefaultQueueSize      = 256
	DefaultMaxAttempts    = 5
	DefaultBaseBackoff    = 500 * time.Millisecond
	DefaultMaxBackoff     = 30 * time.Second
	DefaultHandlerTimeout = 5 * time.Minute
)

// ErrNoSubscriber is returned by Publish for a topic that has no handler.
var ErrNoSubscriber = errors.New("event bus topic has no subscriber")

// Config tunes an InProcess bus. The zero value is usable: every zero field
// falls back to its default.
type Config struct {
	// Workers is the number of ordering lanes (one goroutine each) per topic.
	// Default 8.
	Workers int
	// QueueSize is the buffered capacity of each lane. Default 256.
	QueueSize int
	// MaxAttempts is the number of deliveries of one message before it is
	// dead-lettered. Default 5.
	MaxAttempts int
	// BaseBackoff is the delay before the first retry; it doubles with each
	// attempt (with jitter) up to MaxBackoff. Default 500ms.
	BaseBackoff time.Duration
	// MaxBackoff caps the retry delay. Default 30s.
	MaxBackoff time.Duration
	// HandlerTimeout bounds each delivery's context. Zero means the default
	// of 5 minutes; a negative value disables the timeout.
	HandlerTimeout time.Duration
	// Logger receives structured logs. Nil means slog.Default().
	Logger *slog.Logger
	// Clock stamps PublishedAt. Nil means ports.SystemClock{}.
	Clock ports.Clock
	// OnDeadLetter, when set, is called once for a message after its final
	// failed attempt, with the error of that attempt. It runs on the lane's
	// goroutine, so it should return quickly.
	OnDeadLetter func(msg ports.BusMessage, err error)
}

func (c Config) withDefaults() Config {
	if c.Workers <= 0 {
		c.Workers = DefaultWorkers
	}
	if c.QueueSize <= 0 {
		c.QueueSize = DefaultQueueSize
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.BaseBackoff <= 0 {
		c.BaseBackoff = DefaultBaseBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = DefaultMaxBackoff
	}
	if c.MaxBackoff < c.BaseBackoff {
		c.MaxBackoff = c.BaseBackoff
	}
	if c.HandlerTimeout == 0 {
		c.HandlerTimeout = DefaultHandlerTimeout
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Clock == nil {
		c.Clock = ports.SystemClock{}
	}
	return c
}

// Stats is a snapshot of an InProcess bus's counters.
type Stats struct {
	// Published counts messages accepted by Publish.
	Published uint64
	// Delivered counts successful handler invocations.
	Delivered uint64
	// Failed counts handler invocations that returned an error or panicked.
	Failed uint64
	// Retried counts redeliveries scheduled after a failure.
	Retried uint64
	// DeadLettered counts messages that exhausted MaxAttempts.
	DeadLettered uint64
	// Queued is the number of messages currently waiting in lanes (not
	// counting in-flight deliveries or retries waiting on a timer).
	Queued int
}

// topic is one subscribed topic: its handler and its ordering lanes.
type topic struct {
	name    string
	handler ports.BusHandler
	lanes   []chan ports.BusMessage
}

// retry is a redelivery waiting on a timer.
type retry struct {
	msg   ports.BusMessage
	lane  chan ports.BusMessage
	waits int // times the retry found its lane full; adds to the backoff
	timer *time.Timer
}

// InProcess is an in-memory, partitioned ports.EventBus. Create it with
// NewInProcess; it is safe for concurrent use.
type InProcess struct {
	cfg Config
	log *slog.Logger

	// mu guards every field below, and every send on a lane: sends happen
	// only while mu is held and closing is false, which is what makes
	// closing the lanes safe.
	mu          sync.Mutex
	topics      map[string]*topic
	started     bool
	closing     bool // no more sends; lanes are closed
	closeCalled bool
	retries     map[*retry]struct{}
	cancel      context.CancelFunc // cancels runCtx (handler contexts)
	workersDone chan struct{}      // closed when every lane goroutine exited
	superDone   chan struct{}      // closed when the supervisor exited
	finished    chan struct{}      // closed when the first Close returned

	// retryWG counts retry timers that are scheduled or whose callback is
	// running, so Close can wait for all of them.
	retryWG sync.WaitGroup

	published, delivered, failed, retried, deadLettered atomic.Uint64
}

var _ ports.EventBus = (*InProcess)(nil)

// NewInProcess returns a bus configured by cfg (zero fields take defaults).
func NewInProcess(cfg Config) *InProcess {
	cfg = cfg.withDefaults()
	return &InProcess{
		cfg:      cfg,
		log:      cfg.Logger.With("component", "event_bus"),
		topics:   make(map[string]*topic),
		retries:  make(map[*retry]struct{}),
		finished: make(chan struct{}),
	}
}

// Subscribe implements ports.EventBus. It registers the single handler of
// topicName and must be called before Start.
func (b *InProcess) Subscribe(topicName string, handler ports.BusHandler) error {
	if topicName == "" {
		return errors.New("bus: subscribe: empty topic")
	}
	if handler == nil {
		return fmt.Errorf("bus: subscribe %q: nil handler", topicName)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closeCalled || b.closing:
		return fmt.Errorf("bus: subscribe %q: %w", topicName, ports.ErrBusClosed)
	case b.started:
		return fmt.Errorf("bus: subscribe %q: bus already started", topicName)
	}
	if _, dup := b.topics[topicName]; dup {
		return fmt.Errorf("bus: subscribe %q: topic already has a handler", topicName)
	}
	t := &topic{name: topicName, handler: handler, lanes: make([]chan ports.BusMessage, b.cfg.Workers)}
	for i := range t.lanes {
		t.lanes[i] = make(chan ports.BusMessage, b.cfg.QueueSize)
	}
	b.topics[topicName] = t
	return nil
}

// Publish implements ports.EventBus. It never waits for a handler: the
// message is copied into the lane chosen by key and Publish returns. It
// returns ports.ErrBusClosed once Close has begun (or Start's context was
// cancelled), ErrNoSubscriber for an unknown topic, and ports.ErrBusFull
// when the lane has no room. Publishing before Start is allowed.
func (b *InProcess) Publish(ctx context.Context, topicName, key string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("bus: publish %q: %w", topicName, err)
	}
	msg := ports.BusMessage{
		ID:          domain.NewID(),
		Topic:       topicName,
		Key:         key,
		Payload:     bytes.Clone(payload),
		Attempt:     1,
		PublishedAt: b.cfg.Clock.Now(),
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closing {
		return ports.ErrBusClosed
	}
	t, ok := b.topics[topicName]
	if !ok {
		return fmt.Errorf("bus: publish %q: %w", topicName, ErrNoSubscriber)
	}
	select {
	case t.lanes[laneIndex(key, len(t.lanes))] <- msg:
		b.published.Add(1)
		b.log.DebugContext(ctx, "message published", "topic", topicName, "key", key, "id", msg.ID)
		return nil
	default:
		b.log.WarnContext(ctx, "lane full, message rejected", "topic", topicName, "key", key)
		return fmt.Errorf("bus: publish %q: %w", topicName, ports.ErrBusFull)
	}
}

// laneIndex maps key to a lane with a stable FNV-1a hash.
func laneIndex(key string, lanes int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key)) // hash.Hash.Write never returns an error
	return int(h.Sum32() % uint32(lanes))
}

// Start implements ports.EventBus. It launches one goroutine per lane.
// Cancelling ctx is a hard stop: handler contexts are cancelled, waiting
// retries are dropped and the workers exit without draining their lanes.
// Use Close for a graceful stop.
func (b *InProcess) Start(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closeCalled || b.closing:
		return fmt.Errorf("bus: start: %w", ports.ErrBusClosed)
	case b.started:
		return errors.New("bus: start: already started")
	}
	b.started = true

	runCtx, cancel := context.WithCancel(ctx)
	b.cancel = cancel
	b.workersDone = make(chan struct{})
	b.superDone = make(chan struct{})

	var workers sync.WaitGroup
	for _, t := range b.topics {
		for i, lane := range t.lanes {
			workers.Go(func() { b.runLane(runCtx, t, i, lane) })
		}
	}
	go func() {
		workers.Wait()
		close(b.workersDone)
	}()
	// The supervisor turns a cancelled run context into a shutdown, so
	// Publish fails fast instead of filling lanes nobody drains. Close always
	// cancels runCtx at the end, so the supervisor always exits.
	go func() {
		defer close(b.superDone)
		<-runCtx.Done()
		b.mu.Lock()
		hard := !b.closing
		b.shutdownLocked()
		b.mu.Unlock()
		if hard && ctx.Err() != nil {
			b.log.Warn("event bus hard-stopped by its context", "error", context.Cause(ctx))
		}
	}()

	b.log.Info("event bus started", "topics", len(b.topics), "lanes_per_topic", b.cfg.Workers)
	return nil
}

// shutdownLocked stops accepting messages: it closes every lane (workers
// then drain what is left and exit) and drops retries waiting on a timer.
// It is idempotent. b.mu must be held.
//
// Dropping waiting retries is safe by design: a message is only a pointer to
// state in PostgreSQL, and the reconciler re-publishes any work that did not
// complete.
func (b *InProcess) shutdownLocked() {
	if b.closing {
		return
	}
	b.closing = true
	for _, t := range b.topics {
		for _, lane := range t.lanes {
			close(lane)
		}
	}
	for r := range b.retries {
		if r.timer.Stop() {
			delete(b.retries, r)
			b.retryWG.Done()
			b.log.Warn("pending retry dropped at shutdown; the reconciler will re-publish it",
				"topic", r.msg.Topic, "key", r.msg.Key, "id", r.msg.ID, "attempt", r.msg.Attempt)
		}
		// When Stop reports false the callback is already running; it will
		// see closing, drop the retry and release retryWG itself.
	}
}

// Close implements ports.EventBus. It is graceful: Publish fails with
// ports.ErrBusClosed immediately, queued messages and in-flight deliveries
// are allowed to finish, and retries waiting on a timer are dropped with a
// warning. If ctx is done first, handler contexts are cancelled and Close
// returns ctx's error once the workers have exited (handlers must honour
// their context for that to be prompt). Close is idempotent, safe to call
// without Start, and no goroutine started by the bus outlives it.
func (b *InProcess) Close(ctx context.Context) error {
	b.mu.Lock()
	if b.closeCalled {
		b.mu.Unlock()
		select {
		case <-b.finished:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("bus: close: %w", ctx.Err())
		}
	}
	b.closeCalled = true
	defer close(b.finished)

	started := b.started
	if !started {
		dropped := b.queuedLocked()
		b.shutdownLocked()
		b.mu.Unlock()
		if dropped > 0 {
			b.log.Warn("event bus closed before start; queued messages dropped", "dropped", dropped)
		}
		b.retryWG.Wait()
		return nil
	}
	b.shutdownLocked()
	b.mu.Unlock()

	var err error
	select {
	case <-b.workersDone:
	case <-ctx.Done():
		err = fmt.Errorf("bus: close: %w", ctx.Err())
		b.log.Warn("event bus close deadline reached; cancelling in-flight handlers", "error", ctx.Err())
		b.cancel()
		<-b.workersDone
	}
	b.cancel()
	<-b.superDone
	b.retryWG.Wait()
	b.log.Info("event bus closed", "forced", err != nil)
	return err
}

// Stats returns a snapshot of the bus counters and the current queue depth.
func (b *InProcess) Stats() Stats {
	b.mu.Lock()
	queued := b.queuedLocked()
	b.mu.Unlock()
	return Stats{
		Published:    b.published.Load(),
		Delivered:    b.delivered.Load(),
		Failed:       b.failed.Load(),
		Retried:      b.retried.Load(),
		DeadLettered: b.deadLettered.Load(),
		Queued:       queued,
	}
}

func (b *InProcess) queuedLocked() int {
	n := 0
	for _, t := range b.topics {
		for _, lane := range t.lanes {
			n += len(lane)
		}
	}
	return n
}

// runLane delivers the messages of one lane, one at a time, until the lane
// is closed and drained (graceful) or runCtx is cancelled (hard stop).
func (b *InProcess) runLane(runCtx context.Context, t *topic, idx int, lane chan ports.BusMessage) {
	for {
		// Prefer stopping over taking more work once the context is gone.
		if runCtx.Err() != nil {
			return
		}
		select {
		case <-runCtx.Done():
			return
		case msg, ok := <-lane:
			if !ok {
				return
			}
			b.deliver(runCtx, t, lane, msg)
		}
	}
}

// deliver runs the handler once and decides what happens on failure.
func (b *InProcess) deliver(runCtx context.Context, t *topic, lane chan ports.BusMessage, msg ports.BusMessage) {
	log := b.log.With("topic", msg.Topic, "key", msg.Key, "id", msg.ID, "attempt", msg.Attempt)
	start := time.Now()
	err := b.invoke(runCtx, t.handler, msg)
	if err == nil {
		b.delivered.Add(1)
		log.Debug("message handled", "duration", time.Since(start))
		return
	}
	b.failed.Add(1)

	if msg.Attempt >= b.cfg.MaxAttempts {
		b.deadLettered.Add(1)
		log.Error("message dead-lettered after final attempt", "error", err)
		b.notifyDeadLetter(msg, err)
		return
	}
	log.Warn("handler failed; scheduling redelivery", "error", err)
	next := msg
	next.Attempt++
	b.scheduleRetry(&retry{msg: next, lane: lane})
}

// invoke calls handler with a per-delivery context and converts a panic
// into an error.
func (b *InProcess) invoke(runCtx context.Context, handler ports.BusHandler, msg ports.BusMessage) (err error) {
	ctx, cancel := runCtx, context.CancelFunc(func() {})
	if b.cfg.HandlerTimeout > 0 {
		ctx, cancel = context.WithTimeout(runCtx, b.cfg.HandlerTimeout)
	}
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("handler panicked", "topic", msg.Topic, "key", msg.Key, "id", msg.ID,
				"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			if e, ok := r.(error); ok {
				err = fmt.Errorf("handler panic: %w", e)
			} else {
				err = fmt.Errorf("handler panic: %v", r)
			}
		}
	}()
	// Each delivery gets its own copy so a handler that mutates the payload
	// cannot corrupt a later redelivery.
	msg.Payload = bytes.Clone(msg.Payload)
	return handler(ctx, msg)
}

func (b *InProcess) notifyDeadLetter(msg ports.BusMessage, err error) {
	if b.cfg.OnDeadLetter == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("OnDeadLetter callback panicked", "id", msg.ID, "panic", fmt.Sprint(r))
		}
	}()
	b.cfg.OnDeadLetter(msg, err)
}

// backoff returns the delay before retry number n (n >= 1): BaseBackoff
// doubled n-1 times, capped at MaxBackoff, with "equal jitter" (a random
// value in [d/2, d]).
func (b *InProcess) backoff(n int) time.Duration {
	d := b.cfg.BaseBackoff
	for i := 1; i < n && d < b.cfg.MaxBackoff; i++ {
		d *= 2
	}
	d = min(d, b.cfg.MaxBackoff)
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + rand.N(d-half+1)
}

// scheduleRetry arms a timer that re-enqueues r.msg on its lane, so a
// waiting retry never blocks the lane.
func (b *InProcess) scheduleRetry(r *retry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.armLocked(r)
}

func (b *InProcess) armLocked(r *retry) {
	if b.closing {
		b.log.Warn("retry dropped at shutdown; the reconciler will re-publish it",
			"topic", r.msg.Topic, "key", r.msg.Key, "id", r.msg.ID, "attempt", r.msg.Attempt)
		return
	}
	if r.waits == 0 {
		b.retried.Add(1)
	}
	delay := b.backoff(r.msg.Attempt - 1 + r.waits)
	b.retryWG.Add(1)
	b.retries[r] = struct{}{}
	// The callback takes b.mu, so it cannot observe r before r.timer is set.
	r.timer = time.AfterFunc(delay, func() { b.fireRetry(r) })
}

// fireRetry is the timer callback: it re-enqueues the message, or backs off
// again (without consuming an attempt) when the lane is full.
func (b *InProcess) fireRetry(r *retry) {
	defer b.retryWG.Done()
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.retries, r)
	if b.closing {
		b.log.Warn("retry dropped at shutdown; the reconciler will re-publish it",
			"topic", r.msg.Topic, "key", r.msg.Key, "id", r.msg.ID, "attempt", r.msg.Attempt)
		return
	}
	select {
	case r.lane <- r.msg:
	default:
		b.log.Warn("lane full; delaying redelivery", "topic", r.msg.Topic, "key", r.msg.Key, "id", r.msg.ID)
		r.waits++
		b.armLocked(r)
	}
}
