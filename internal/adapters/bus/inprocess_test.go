package bus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// fixedClock is a deterministic ports.Clock.
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

var testNow = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// testTimeout bounds every wait so a bug fails the test instead of hanging.
const testTimeout = 5 * time.Second

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// syncBuffer is a concurrency-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func newBus(t *testing.T, cfg Config) *InProcess {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = quietLogger()
	}
	if cfg.Clock == nil {
		cfg.Clock = fixedClock{testNow}
	}
	if cfg.BaseBackoff == 0 {
		cfg.BaseBackoff = time.Millisecond
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = 4 * time.Millisecond
	}
	b := NewInProcess(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = b.Close(ctx)
	})
	return b
}

func mustSubscribe(t *testing.T, b *InProcess, topic string, h ports.BusHandler) {
	t.Helper()
	if err := b.Subscribe(topic, h); err != nil {
		t.Fatalf("Subscribe(%q): %v", topic, err)
	}
}

func mustStart(t *testing.T, b *InProcess) {
	t.Helper()
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func mustPublish(t *testing.T, b *InProcess, topic, key string, payload []byte) {
	t.Helper()
	if err := b.Publish(context.Background(), topic, key, payload); err != nil {
		t.Fatalf("Publish(%q, %q): %v", topic, key, err)
	}
}

func mustClose(t *testing.T, b *InProcess) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := b.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func wait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// keysOnDifferentLanes returns n keys that hash to distinct lanes.
func keysOnDifferentLanes(t *testing.T, n, lanes int) []string {
	t.Helper()
	seen := map[int]bool{}
	var keys []string
	for i := 0; len(keys) < n && i < 10000; i++ {
		k := fmt.Sprintf("key-%d", i)
		if l := laneIndex(k, lanes); !seen[l] {
			seen[l] = true
			keys = append(keys, k)
		}
	}
	if len(keys) < n {
		t.Fatalf("could not find %d keys on distinct lanes", n)
	}
	return keys
}

func TestLaneIndexStable(t *testing.T) {
	for _, k := range []string{"", "a", "line:U123", "task-42"} {
		first := laneIndex(k, 8)
		if first < 0 || first >= 8 {
			t.Fatalf("laneIndex(%q) = %d out of range", k, first)
		}
		for range 10 {
			if got := laneIndex(k, 8); got != first {
				t.Fatalf("laneIndex(%q) unstable: %d then %d", k, first, got)
			}
		}
	}
	// FNV-1a of the empty string is the offset basis 2166136261.
	if got, want := laneIndex("", 7), int(uint32(2166136261)%7); got != want {
		t.Fatalf("laneIndex(\"\", 7) = %d, want %d (FNV-1a)", got, want)
	}
}

func TestSameKeyOrdering(t *testing.T) {
	const perKey = 200
	keys := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	b := newBus(t, Config{Workers: 3, QueueSize: perKey * len(keys)})

	var mu sync.Mutex
	got := map[string][]int{}
	inFlight := map[string]int{}
	var violations atomic.Int32
	done := make(chan struct{})
	var total atomic.Int32
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		mu.Lock()
		inFlight[m.Key]++
		if inFlight[m.Key] > 1 {
			violations.Add(1)
		}
		mu.Unlock()
		runtime.Gosched()
		var n int
		if _, err := fmt.Sscanf(string(m.Payload), "%d", &n); err != nil {
			return fmt.Errorf("bad payload: %w", err)
		}
		mu.Lock()
		got[m.Key] = append(got[m.Key], n)
		inFlight[m.Key]--
		mu.Unlock()
		if total.Add(1) == perKey*int32(len(keys)) {
			close(done)
		}
		return nil
	})
	mustStart(t, b)
	// Interleave keys in publish order.
	for i := range perKey {
		for _, k := range keys {
			mustPublish(t, b, "t", k, []byte(fmt.Sprint(i)))
		}
	}
	wait(t, done, "all deliveries")
	if v := violations.Load(); v != 0 {
		t.Fatalf("%d concurrent deliveries for the same key", v)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, k := range keys {
		seq := got[k]
		if len(seq) != perKey {
			t.Fatalf("key %s: %d deliveries, want %d", k, len(seq), perKey)
		}
		for i, n := range seq {
			if n != i {
				t.Fatalf("key %s: position %d got %d (out of order)", k, i, n)
			}
		}
	}
}

func TestDifferentKeysRunConcurrently(t *testing.T) {
	b := newBus(t, Config{Workers: 4})
	keys := keysOnDifferentLanes(t, 2, 4)
	var barrier sync.WaitGroup
	barrier.Add(2)
	release := make(chan struct{})
	both := make(chan struct{})
	go func() { barrier.Wait(); close(both) }()
	mustSubscribe(t, b, "t", func(ctx context.Context, _ ports.BusMessage) error {
		barrier.Done()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	mustStart(t, b)
	mustPublish(t, b, "t", keys[0], nil)
	mustPublish(t, b, "t", keys[1], nil)
	// Both handlers can only reach the barrier if they are in flight at once.
	wait(t, both, "two handlers in flight at once")
	close(release)
	mustClose(t, b)
	if s := b.Stats(); s.Delivered != 2 {
		t.Fatalf("Delivered = %d, want 2", s.Delivered)
	}
}

func TestSlowKeyDoesNotStallRetriesOrOtherLanes(t *testing.T) {
	b := newBus(t, Config{Workers: 4})
	keys := keysOnDifferentLanes(t, 2, 4)
	slow, fast := keys[0], keys[1]

	release := make(chan struct{})
	slowStarted := make(chan struct{})
	fastOK := make(chan int, 1)
	mustSubscribe(t, b, "t", func(ctx context.Context, m ports.BusMessage) error {
		if m.Key == slow {
			close(slowStarted)
			<-release
			return nil
		}
		if m.Attempt < 3 {
			return errors.New("transient")
		}
		fastOK <- m.Attempt
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", slow, nil)
	wait(t, slowStarted, "slow handler")
	mustPublish(t, b, "t", fast, nil)
	if got := wait(t, fastOK, "fast key to succeed after retries"); got != 3 {
		t.Fatalf("fast key succeeded on attempt %d, want 3", got)
	}
	close(release)
	mustClose(t, b)
}

func TestRetryDoesNotBlockLane(t *testing.T) {
	// One lane only: a message waiting for its retry timer must not hold up
	// the next message on the same lane.
	b := newBus(t, Config{Workers: 1, BaseBackoff: time.Hour, MaxBackoff: time.Hour})
	second := make(chan struct{})
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		if m.Key == "fails" {
			return errors.New("boom")
		}
		close(second)
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "fails", nil)
	mustPublish(t, b, "t", "ok", nil)
	wait(t, second, "second message while first waits for retry")
	mustClose(t, b) // drops the hour-long retry
	if s := b.Stats(); s.Retried != 1 || s.Delivered != 1 || s.Failed != 1 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestRetryThenSuccess(t *testing.T) {
	b := newBus(t, Config{MaxAttempts: 5})
	attempts := make(chan ports.BusMessage, 10)
	done := make(chan struct{})
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		attempts <- m
		if m.Attempt < 3 {
			return fmt.Errorf("attempt %d failed", m.Attempt)
		}
		close(done)
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "k", []byte("x"))
	wait(t, done, "success")
	mustClose(t, b)
	close(attempts)
	var seen []int
	var id string
	for m := range attempts {
		seen = append(seen, m.Attempt)
		if id == "" {
			id = m.ID
		} else if m.ID != id {
			t.Fatalf("redelivery changed ID: %s vs %s", m.ID, id)
		}
		if !m.PublishedAt.Equal(testNow) || string(m.Payload) != "x" {
			t.Fatalf("redelivery changed message: %+v", m)
		}
	}
	if fmt.Sprint(seen) != "[1 2 3]" {
		t.Fatalf("attempts = %v, want [1 2 3]", seen)
	}
	s := b.Stats()
	if s.Published != 1 || s.Delivered != 1 || s.Failed != 2 || s.Retried != 2 || s.DeadLettered != 0 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestDeadLetter(t *testing.T) {
	logs := &syncBuffer{}
	var calls atomic.Int32
	dl := make(chan ports.BusMessage, 4)
	dlErr := make(chan error, 4)
	b := newBus(t, Config{
		MaxAttempts: 3,
		Logger:      slog.New(slog.NewTextHandler(logs, nil)),
		OnDeadLetter: func(m ports.BusMessage, err error) {
			calls.Add(1)
			dl <- m
			dlErr <- err
		},
	})
	var handled atomic.Int32
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		handled.Add(1)
		return fmt.Errorf("always fails (attempt %d)", m.Attempt)
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "dead-key", nil)
	m := wait(t, dl, "dead letter")
	err := <-dlErr
	mustClose(t, b)

	if m.Attempt != 3 || m.Key != "dead-key" || m.Topic != "t" {
		t.Fatalf("dead-lettered message = %+v", m)
	}
	if err == nil || !strings.Contains(err.Error(), "attempt 3") {
		t.Fatalf("dead-letter error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("OnDeadLetter called %d times, want 1", calls.Load())
	}
	if handled.Load() != 3 {
		t.Fatalf("handler called %d times, want 3", handled.Load())
	}
	s := b.Stats()
	if s.Failed != 3 || s.Retried != 2 || s.DeadLettered != 1 || s.Delivered != 0 {
		t.Fatalf("stats = %+v", s)
	}
	out := logs.String()
	for _, want := range []string{"level=ERROR", "dead-lettered", "topic=t", "key=dead-key", "id=" + m.ID, "always fails"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
}

func TestPanicRecovery(t *testing.T) {
	dlErr := make(chan error, 1)
	b := newBus(t, Config{MaxAttempts: 2, OnDeadLetter: func(_ ports.BusMessage, err error) { dlErr <- err }})
	ok := make(chan int, 1)
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		if m.Key == "recovers" && m.Attempt == 2 {
			ok <- m.Attempt
			return nil
		}
		panic("kaboom " + m.Key)
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "recovers", nil)
	if got := wait(t, ok, "redelivery after panic"); got != 2 {
		t.Fatalf("attempt = %d", got)
	}
	mustPublish(t, b, "t", "always", nil)
	err := wait(t, dlErr, "dead letter after panics")
	if !strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "kaboom always") {
		t.Fatalf("panic error = %v", err)
	}
	mustClose(t, b)
}

func TestErrBusFull(t *testing.T) {
	b := newBus(t, Config{Workers: 1, QueueSize: 2})
	mustSubscribe(t, b, "t", func(context.Context, ports.BusMessage) error { return nil })
	// Not started: messages wait in the lane, so the third overflows.
	mustPublish(t, b, "t", "k", nil)
	mustPublish(t, b, "t", "other", nil)
	if err := b.Publish(context.Background(), "t", "k", nil); !errors.Is(err, ports.ErrBusFull) {
		t.Fatalf("err = %v, want ErrBusFull", err)
	}
	if s := b.Stats(); s.Queued != 2 || s.Published != 2 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestPublishBeforeStartIsDelivered(t *testing.T) {
	b := newBus(t, Config{})
	got := make(chan string, 1)
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		got <- string(m.Payload)
		return nil
	})
	mustPublish(t, b, "t", "k", []byte("early"))
	mustStart(t, b)
	if v := wait(t, got, "early message"); v != "early" {
		t.Fatalf("payload = %q", v)
	}
}

func TestPublishErrors(t *testing.T) {
	b := newBus(t, Config{})
	mustSubscribe(t, b, "t", func(context.Context, ports.BusMessage) error { return nil })
	if err := b.Publish(context.Background(), "nobody", "k", nil); !errors.Is(err, ErrNoSubscriber) {
		t.Fatalf("err = %v, want ErrNoSubscriber", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Publish(ctx, "t", "k", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestSubscribeValidation(t *testing.T) {
	h := func(context.Context, ports.BusMessage) error { return nil }
	b := newBus(t, Config{})
	if err := b.Subscribe("t", nil); err == nil {
		t.Fatal("nil handler accepted")
	}
	if err := b.Subscribe("", h); err == nil {
		t.Fatal("empty topic accepted")
	}
	mustSubscribe(t, b, "t", h)
	if err := b.Subscribe("t", h); err == nil {
		t.Fatal("duplicate topic accepted")
	}
	mustStart(t, b)
	if err := b.Subscribe("u", h); err == nil {
		t.Fatal("subscribe after Start accepted")
	}
	if err := b.Start(context.Background()); err == nil {
		t.Fatal("second Start accepted")
	}
	mustClose(t, b)
	if err := b.Start(context.Background()); err == nil {
		t.Fatal("Start after Close accepted")
	}
}

func TestPublishAfterClose(t *testing.T) {
	b := newBus(t, Config{})
	mustSubscribe(t, b, "t", func(context.Context, ports.BusMessage) error { return nil })
	mustStart(t, b)
	mustClose(t, b)
	if err := b.Publish(context.Background(), "t", "k", nil); !errors.Is(err, ports.ErrBusClosed) {
		t.Fatalf("err = %v, want ErrBusClosed", err)
	}
	// Idempotent.
	mustClose(t, b)
}

func TestCloseWithoutStart(t *testing.T) {
	b := newBus(t, Config{})
	mustSubscribe(t, b, "t", func(context.Context, ports.BusMessage) error { return nil })
	mustPublish(t, b, "t", "k", nil)
	mustClose(t, b)
	mustClose(t, b)
	if err := b.Publish(context.Background(), "t", "k", nil); !errors.Is(err, ports.ErrBusClosed) {
		t.Fatalf("err = %v, want ErrBusClosed", err)
	}
}

func TestCloseDrainsQueuedAndWaitsForInFlight(t *testing.T) {
	b := newBus(t, Config{Workers: 1, QueueSize: 16})
	started := make(chan struct{})
	release := make(chan struct{})
	var handled atomic.Int32
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		if m.Key == "first" {
			close(started)
			<-release
		}
		handled.Add(1)
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "first", nil)
	wait(t, started, "first handler")
	for i := range 5 {
		mustPublish(t, b, "t", fmt.Sprint("queued-", i), nil)
	}

	closed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		closed <- b.Close(ctx)
	}()
	// Close must reject new work right away, even while it is waiting.
	deadline := time.Now().Add(testTimeout)
	for {
		err := b.Publish(context.Background(), "t", "late", nil)
		if errors.Is(err, ports.ErrBusClosed) {
			break
		}
		if err != nil && !errors.Is(err, ports.ErrBusFull) {
			t.Fatalf("Publish during Close: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("Publish kept succeeding during Close")
		}
		runtime.Gosched()
	}
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while a handler was in flight", err)
	default:
	}
	close(release)
	if err := wait(t, closed, "Close"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// "first" + 5 queued + any "late" accepted before Close began.
	s := b.Stats()
	if int(s.Published) != int(handled.Load()) || handled.Load() < 6 {
		t.Fatalf("handled %d of %d published (stats %+v)", handled.Load(), s.Published, s)
	}
	if s.Queued != 0 {
		t.Fatalf("Queued = %d after drain", s.Queued)
	}
}

func TestCloseDropsWaitingRetries(t *testing.T) {
	logs := &syncBuffer{}
	b := newBus(t, Config{
		BaseBackoff: time.Hour, MaxBackoff: time.Hour,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	failed := make(chan struct{})
	mustSubscribe(t, b, "t", func(context.Context, ports.BusMessage) error {
		defer close(failed)
		return errors.New("fail once")
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "k", nil)
	wait(t, failed, "failure")
	// The retry is scheduled after the handler returns; wait until it is.
	deadline := time.Now().Add(testTimeout)
	for b.Stats().Retried == 0 {
		if time.Now().After(deadline) {
			t.Fatal("retry never scheduled")
		}
		runtime.Gosched()
	}
	mustClose(t, b) // returns promptly despite the hour-long timer
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "retry dropped") {
		t.Fatalf("expected a dropped-retry warning:\n%s", out)
	}
}

func TestCloseExpiredContextCancelsHandlers(t *testing.T) {
	b := newBus(t, Config{})
	started := make(chan struct{})
	handlerErr := make(chan error, 1)
	mustSubscribe(t, b, "t", func(ctx context.Context, _ ports.BusMessage) error {
		close(started)
		<-ctx.Done()
		handlerErr <- ctx.Err()
		return ctx.Err()
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "k", nil)
	wait(t, started, "handler")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close err = %v, want context.Canceled", err)
	}
	if err := wait(t, handlerErr, "handler cancellation"); !errors.Is(err, context.Canceled) {
		t.Fatalf("handler ctx err = %v", err)
	}
	// A later Close is a no-op.
	mustClose(t, b)
}

func TestHardStopThroughStartContext(t *testing.T) {
	b := newBus(t, Config{Workers: 1, QueueSize: 8})
	started := make(chan struct{})
	handlerErr := make(chan error, 1)
	var calls atomic.Int32
	mustSubscribe(t, b, "t", func(ctx context.Context, _ ports.BusMessage) error {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			handlerErr <- ctx.Err()
			return ctx.Err()
		}
		return nil
	})
	runCtx, stop := context.WithCancel(context.Background())
	if err := b.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, b, "t", "k", nil)
	wait(t, started, "handler")
	mustPublish(t, b, "t", "k", nil) // queued behind the blocked handler
	stop()
	if err := wait(t, handlerErr, "handler cancellation"); !errors.Is(err, context.Canceled) {
		t.Fatalf("handler ctx err = %v", err)
	}
	deadline := time.Now().Add(testTimeout)
	for !errors.Is(b.Publish(context.Background(), "t", "k", nil), ports.ErrBusClosed) {
		if time.Now().After(deadline) {
			t.Fatal("Publish still accepted after hard stop")
		}
		runtime.Gosched()
	}
	mustClose(t, b)
	if calls.Load() != 1 {
		t.Fatalf("handler ran %d times; hard stop must not drain", calls.Load())
	}
}

func TestHandlerTimeout(t *testing.T) {
	errs := make(chan error, 1)
	b := newBus(t, Config{HandlerTimeout: 20 * time.Millisecond, MaxAttempts: 1})
	mustSubscribe(t, b, "t", func(ctx context.Context, _ ports.BusMessage) error {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("no deadline on handler context")
		}
		<-ctx.Done()
		errs <- ctx.Err()
		return ctx.Err()
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "k", nil)
	if err := wait(t, errs, "timeout"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ctx err = %v, want DeadlineExceeded", err)
	}
}

func TestNegativeHandlerTimeoutDisablesDeadline(t *testing.T) {
	got := make(chan bool, 1)
	b := newBus(t, Config{HandlerTimeout: -1})
	mustSubscribe(t, b, "t", func(ctx context.Context, _ ports.BusMessage) error {
		_, ok := ctx.Deadline()
		got <- ok
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "k", nil)
	if wait(t, got, "delivery") {
		t.Fatal("handler context has a deadline despite negative HandlerTimeout")
	}
}

func TestPayloadIsolation(t *testing.T) {
	b := newBus(t, Config{MaxAttempts: 2})
	got := make(chan string, 2)
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		got <- string(m.Payload)
		if m.Attempt == 1 {
			m.Payload[0] = 'X' // must not leak into the redelivery
			return errors.New("retry")
		}
		return nil
	})
	buf := []byte("hello")
	mustPublish(t, b, "t", "k", buf)
	copy(buf, "WORLD") // caller reuses its buffer before delivery
	mustStart(t, b)
	if v := wait(t, got, "first delivery"); v != "hello" {
		t.Fatalf("first payload = %q", v)
	}
	if v := wait(t, got, "redelivery"); v != "hello" {
		t.Fatalf("redelivery payload = %q", v)
	}
}

func TestMessageMetadata(t *testing.T) {
	b := newBus(t, Config{})
	got := make(chan ports.BusMessage, 2)
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		got <- m
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "k", nil)
	mustPublish(t, b, "t", "k", nil)
	a, c := wait(t, got, "msg 1"), wait(t, got, "msg 2")
	if a.ID == "" || a.ID == c.ID {
		t.Fatalf("IDs not unique: %q %q", a.ID, c.ID)
	}
	if a.Attempt != 1 || a.Topic != "t" || a.Key != "k" || !a.PublishedAt.Equal(testNow) {
		t.Fatalf("metadata = %+v", a)
	}
}

func TestStats(t *testing.T) {
	b := newBus(t, Config{MaxAttempts: 2})
	done := make(chan struct{}, 3)
	mustSubscribe(t, b, "t", func(_ context.Context, m ports.BusMessage) error {
		defer func() { done <- struct{}{} }()
		if m.Key == "bad" {
			return errors.New("nope")
		}
		return nil
	})
	mustPublish(t, b, "t", "good", nil)
	mustPublish(t, b, "t", "bad", nil)
	if s := b.Stats(); s.Queued != 2 || s.Published != 2 {
		t.Fatalf("before start: %+v", s)
	}
	mustStart(t, b)
	for range 3 { // good, bad#1, bad#2
		wait(t, done, "delivery")
	}
	mustClose(t, b)
	want := Stats{Published: 2, Delivered: 1, Failed: 2, Retried: 1, DeadLettered: 1, Queued: 0}
	if s := b.Stats(); s != want {
		t.Fatalf("stats = %+v, want %+v", s, want)
	}
}

func TestRetryBacksOffWhenLaneFull(t *testing.T) {
	// One lane with room for one message. The retry of "flaky" fires while
	// "blocker" is in flight and "filler" occupies the lane, so it must back
	// off again without consuming an attempt.
	logs := &syncBuffer{}
	b := newBus(t, Config{Workers: 1, QueueSize: 1, MaxAttempts: 2, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	retried := make(chan int, 1)
	errs := make(chan error, 4)
	mustSubscribe(t, b, "t", func(ctx context.Context, m ports.BusMessage) error {
		switch m.Key {
		case "flaky":
			if m.Attempt == 1 {
				if err := b.Publish(ctx, "t", "blocker", nil); err != nil {
					errs <- err
				}
				return errors.New("first fails")
			}
			retried <- m.Attempt
		case "blocker":
			if err := b.Publish(ctx, "t", "filler", nil); err != nil {
				errs <- err
			}
			// Hold the lane full until the retry has observed it.
			deadline := time.Now().Add(testTimeout)
			for !strings.Contains(logs.String(), "lane full; delaying redelivery") {
				if time.Now().After(deadline) {
					errs <- errors.New("retry never found the lane full")
					return nil
				}
				time.Sleep(time.Millisecond) // polling the log sink
			}
		}
		return nil
	})
	mustStart(t, b)
	mustPublish(t, b, "t", "flaky", nil)
	select {
	case got := <-retried:
		if got != 2 {
			t.Fatalf("attempt = %d, want 2 (lane-full waits must not consume attempts)", got)
		}
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for retry")
	}
	mustClose(t, b)
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
	if s := b.Stats(); s.Retried != 1 || s.DeadLettered != 0 || s.Delivered != 3 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestBackoff(t *testing.T) {
	b := NewInProcess(Config{BaseBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, Logger: quietLogger()})
	cases := []struct {
		n        int
		min, max time.Duration
	}{
		{1, 50 * time.Millisecond, 100 * time.Millisecond},
		{2, 100 * time.Millisecond, 200 * time.Millisecond},
		{3, 200 * time.Millisecond, 400 * time.Millisecond},
		{5, 500 * time.Millisecond, time.Second},
		{50, 500 * time.Millisecond, time.Second},
	}
	for _, c := range cases {
		for range 100 {
			if d := b.backoff(c.n); d < c.min || d > c.max {
				t.Fatalf("backoff(%d) = %v, want in [%v, %v]", c.n, d, c.min, c.max)
			}
		}
	}
}

func TestDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.Workers != 8 || c.QueueSize != 256 || c.MaxAttempts != 5 || c.BaseBackoff != 500*time.Millisecond ||
		c.MaxBackoff != 30*time.Second || c.HandlerTimeout != 5*time.Minute || c.Logger == nil || c.Clock == nil {
		t.Fatalf("defaults = %+v", c)
	}
	if c := (Config{HandlerTimeout: -1}).withDefaults(); c.HandlerTimeout >= 0 {
		t.Fatalf("negative HandlerTimeout overwritten: %v", c.HandlerTimeout)
	}
}

func TestConcurrentPublishAndClose(t *testing.T) {
	b := newBus(t, Config{Workers: 4, QueueSize: 1024})
	var handled atomic.Int64
	mustSubscribe(t, b, "t", func(context.Context, ports.BusMessage) error {
		handled.Add(1)
		return nil
	})
	mustStart(t, b)
	var wg sync.WaitGroup
	var accepted atomic.Int64
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				err := b.Publish(context.Background(), "t", fmt.Sprint(g, "-", i), nil)
				switch {
				case err == nil:
					accepted.Add(1)
				case errors.Is(err, ports.ErrBusClosed), errors.Is(err, ports.ErrBusFull):
				default:
					t.Errorf("Publish: %v", err)
				}
			}
		})
	}
	mustClose(t, b)
	wg.Wait()
	if handled.Load() != accepted.Load() {
		t.Fatalf("handled %d, accepted %d: Close must drain every accepted message", handled.Load(), accepted.Load())
	}
}

func TestNoGoroutineLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 5 {
		b := NewInProcess(Config{Workers: 4, BaseBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond,
			MaxAttempts: 3, Logger: quietLogger()})
		inFlight := make(chan struct{}, 1)
		if err := b.Subscribe("t", func(ctx context.Context, m ports.BusMessage) error {
			switch m.Key {
			case "fail":
				return errors.New("fail")
			case "block":
				select {
				case inFlight <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		runCtx, stop := context.WithCancel(context.Background())
		if err := b.Start(runCtx); err != nil {
			t.Fatal(err)
		}
		for i := range 20 {
			mustPublish(t, b, "t", fmt.Sprint("k", i), nil)
		}
		mustPublish(t, b, "t", "fail", nil)
		mustPublish(t, b, "t", "block", nil)
		wait(t, inFlight, "blocking handler")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		err := b.Close(ctx)
		cancel()
		stop()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close: %v", err)
		}
	}
	// Also a bus that is only hard-stopped and then closed.
	b := NewInProcess(Config{Logger: quietLogger()})
	if err := b.Subscribe("t", func(context.Context, ports.BusMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(context.Background())
	if err := b.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	stop()
	mustClose(t, b)

	deadline := time.Now().Add(testTimeout)
	for {
		after := runtime.NumGoroutine()
		if after <= before {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutines: before %d, after %d\n%s", before, after, buf[:n])
		}
		time.Sleep(5 * time.Millisecond) // polling the runtime counter; nothing to synchronise on
	}
}
