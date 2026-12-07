package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- giving up a delivery -----------------------------------------------------------

// One transient card failure, then the process is down for 11 minutes and
// the first attempt after the restart fails once more: two failures are not
// an outage, so the task does not FAIL.
func TestTwoTransientFailuresAcrossADowntimeKeepTheTask(t *testing.T) {
	h := newHarness(t)
	f := h.flaky()
	f.setFail(xiaoming, 1)
	id := h.dispatch()
	h.drainErrs()
	h.clock.Advance(11 * time.Minute)
	f.setFail(xiaoming, 1)
	if err := h.o.AdvanceTask(h.ctx, id); err == nil {
		t.Fatal("a failed card delivery was not returned for a retry")
	}
	got := h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.DeliveryFailures != 2 {
		t.Fatalf("task = %s with %d failures", got.Status, got.DeliveryFailures)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := h.task(id); got.CardDeliveredRevision != 1 || len(h.cards(xiaoming)) != 1 || got.DeliveryFailures != 0 {
		t.Fatalf("card r%d, cards %d, failures %d", got.CardDeliveredRevision, len(h.cards(xiaoming)), got.DeliveryFailures)
	}
}

// Past the time-out a card is given up only once enough deliveries failed.
func TestCardIsGivenUpAfterTimeAndAttempts(t *testing.T) {
	h := newHarness(t)
	f := h.flaky()
	f.setFail(xiaoming, -1)
	id := h.dispatch()
	h.drainErrs() // failure 1
	h.clock.Advance(DefaultDeliveryTimeout + time.Minute)
	failDeliveries(h, id, DefaultMinDeliveryAttempts-2) // failures 2 .. MinDeliveryAttempts-1
	if s := h.task(id).Status; s != domain.StatusWaitingApproval {
		t.Fatalf("gave up after %d failures: %s", DefaultMinDeliveryAttempts-1, s)
	}
	_ = h.o.AdvanceTask(h.ctx, id) // failure MinDeliveryAttempts: given up
	if got := h.task(id); got.Status != domain.StatusFailed {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestDeliveryExpiry(t *testing.T) {
	h := newHarness(t)
	now := h.clock.Now()
	since := now.Add(-DefaultDeliveryTimeout)
	for _, tc := range []struct {
		name     string
		since    *time.Time
		failures int
		min      int
		want     bool
	}{
		{"no failure run", nil, 0, 1, false},
		{"long and often", &since, 5, 5, true},
		{"long, not often", &since, 4, 5, false},
		{"often, not long", ptrTime(now.Add(-time.Minute)), 9, 5, false},
		// A row last written by an older replica carries no count.
		{"run without a count", &since, 0, 1, true},
	} {
		o := *h.o
		o.cfg.MinDeliveryAttempts = tc.min
		task := &domain.Task{DeliveryFailedSince: tc.since, DeliveryFailures: tc.failures}
		if got := o.deliveryExpired(task, now); got != tc.want {
			t.Errorf("%s: expired = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// ---- one worker sends the closing messages -------------------------------------------

// gateAdapter blocks the first closing report it sends until released.
type gateAdapter struct {
	*flakyAdapter
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gateAdapter) SendMessage(ctx context.Context, to string, msg domain.OutboundMessage) error {
	if msg.Kind == domain.MessageTaskReport {
		first := false
		g.once.Do(func() { first = true })
		if first {
			close(g.entered)
			<-g.release
		}
	}
	return g.flakyAdapter.SendMessage(ctx, to, msg)
}

// Two workers advancing the same closed task at the same time (two
// replicas' reconcilers) send the report and the notice once.
func TestConcurrentClosureSendsOnce(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	f.setFail(boss, 1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drainErrs()
	if got := h.task(id); got.Status != domain.StatusCompleted || got.ReportDeliveredAt != nil {
		t.Fatalf("setup: %s report %v", got.Status, got.ReportDeliveredAt)
	}
	gate := &gateAdapter{flakyAdapter: f, entered: make(chan struct{}), release: make(chan struct{})}
	h.channels.remove(domain.ChannelMock)
	if err := h.channels.Register(gate); err != nil {
		t.Fatal(err)
	}

	first := make(chan error, 1)
	go func() { first <- h.o.AdvanceTask(h.ctx, id) }()
	<-gate.entered // worker A is sending the report
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Errorf("worker B: %v", err)
	}
	close(gate.release)
	if err := <-first; err != nil {
		t.Fatalf("worker A: %v", err)
	}

	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d, want 1", n)
	}
	if n := closingNotices(h); n != 1 {
		t.Fatalf("closing notices = %d, want 1", n)
	}
	if n := countOf(h.eventTypes(id), domain.TaskEventNotified); n != 1 {
		t.Fatalf("notified events = %d, want 1", n)
	}
}

// A worker holding an outdated snapshot (read before another worker
// delivered the report) does not send the report again.
func TestStaleSnapshotDoesNotResendTheReport(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	f.setFail(xiaoming, 1)
	h.drainErrs() // the report went out, the notice failed
	stale := h.task(id)
	if stale.ReportDeliveredAt == nil || stale.ClosureNotifiedAt != nil {
		t.Fatalf("setup: report %v closure %v", stale.ReportDeliveredAt, stale.ClosureNotifiedAt)
	}
	stale.ReportDeliveredAt = nil

	if err := h.o.notifyClosure(h.ctx, stale); err != nil {
		t.Fatal(err)
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d, want 1", n)
	}
	if n := closingNotices(h); n != 1 {
		t.Fatalf("closing notices = %d", n)
	}
	mustContain(t, h.lastText(xiaoming), "已同步回報給林志豪")
}

// A closure that is already notified, or held by another worker, is left
// alone.
func TestClosureClaimedElsewhereIsLeftAlone(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	f.setFail(boss, 1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drainErrs()
	if _, err := h.store.Tasks.ClaimClosure(h.ctx, id, h.clock.Now(), closureHold); err != nil {
		t.Fatal(err)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := len(h.reports(boss)); n != 0 {
		t.Fatalf("reports = %d while another worker holds the closure", n)
	}
	h.clock.Advance(closureHold)
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := len(h.reports(boss)); n != 1 || h.task(id).ClosureNotifiedAt == nil {
		t.Fatalf("after the claim expired: reports %d", n)
	}
	if err := h.o.notifyClosure(h.ctx, h.task(id)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d after the closure was notified", n)
	}
}

// A card push that reached the assignee but reported an error comes back
// only after the assignee approved and another worker started closing the
// task. The late failure belongs to a revision the task has left: it is
// dropped without a retry, records no failure, and leaves the closing
// worker's claim alone, so the closing messages go out once.
func TestLateCardFailureLeavesTheClosureAlone(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	cardSnap := h.task(id) // worker A read this and pushed the card
	f := h.flaky()
	gate := &gateAdapter{flakyAdapter: f, entered: make(chan struct{}), release: make(chan struct{})}
	h.channels.remove(domain.ChannelMock)
	if err := h.channels.Register(gate); err != nil {
		t.Fatal(err)
	}

	// The card arrived; the assignee approves. Worker B executes and starts
	// sending the closing report (held at the gate).
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	bDone := make(chan []error, 1)
	go func() { bDone <- h.drainErrs() }()
	<-gate.entered

	// Worker A's card push now returns its error.
	f.setFail(xiaoming, 1)
	if err := h.o.deliverCard(h.ctx, cardSnap); err != nil {
		t.Fatalf("late card failure returned for a retry: %v", err)
	}
	got := h.task(id)
	if got.ClosureClaimedUntil == nil || got.DeliveryFailures != 0 || got.DeliveryFailedSince != nil {
		t.Fatalf("after the late card failure: claim %v, failures %d since %v",
			got.ClosureClaimedUntil, got.DeliveryFailures, got.DeliveryFailedSince)
	}
	// A reconciler nudge meanwhile finds the closure taken.
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatalf("advance while B closes: %v", err)
	}
	close(gate.release)
	if errs := <-bDone; len(errs) > 0 {
		t.Fatalf("worker B: %v", errs)
	}

	if n := len(h.reports(boss)); n != 1 {
		t.Errorf("closing reports to the boss = %d, want 1", n)
	}
	if n := closingNotices(h); n != 1 {
		t.Errorf("closing notices = %d, want 1", n)
	}
	if n := countOf(h.eventTypes(id), domain.TaskEventNotified); n != 1 {
		t.Errorf("task.notified events = %d, want 1", n)
	}
}

// failingReports fails BuildReport the given number of times.
type failingReports struct {
	*fakeSupervisor
	mu   sync.Mutex
	left int
}

func (f *failingReports) BuildReport(ctx context.Context, in ports.ReportInput) (domain.TaskReport, error) {
	f.mu.Lock()
	fail := f.left > 0
	if fail {
		f.left--
	}
	f.mu.Unlock()
	if fail {
		return domain.TaskReport{}, errTest
	}
	return f.fakeSupervisor.BuildReport(ctx, in)
}

// A closing attempt that fails before anything was sent gives its claim
// back: the next attempt sends at once instead of waiting for the hold.
func TestFailedClosingAttemptReleasesItsClaim(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.o.supervisor = &failingReports{fakeSupervisor: h.sup, left: 1}
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	if errs := h.drainErrs(); len(errs) != 1 || !errors.Is(errs[0], errTest) {
		t.Fatalf("handler errors = %v, want the report failure", errs)
	}
	got := h.task(id)
	if got.Status != domain.StatusCompleted || got.ClosureClaimedUntil != nil {
		t.Fatalf("after the failed attempt: %s, claim %v", got.Status, got.ClosureClaimedUntil)
	}
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := len(h.reports(boss)); n != 1 || closingNotices(h) != 1 || h.task(id).ClosureNotifiedAt == nil {
		t.Fatalf("reports %d, notices %d after the retry", n, closingNotices(h))
	}
}

// A closer whose claim expired and was taken over does not release its
// successor's claim when it fails.
func TestExpiredCloserDoesNotReleaseTheSuccessorsClaim(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	f := h.flaky()
	f.setFail(boss, 1)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drainErrs() // the report failed; the task is COMPLETED and unclaimed
	first, err := h.store.Tasks.ClaimClosure(h.ctx, id, h.clock.Now(), closureHold)
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(closureHold + time.Second)
	second, err := h.store.Tasks.ClaimClosure(h.ctx, id, h.clock.Now(), closureHold)
	if err != nil {
		t.Fatal(err)
	}
	h.o.releaseClosure(h.ctx, first)
	if got := h.task(id).ClosureClaimedUntil; got == nil || !got.Equal(*second.ClosureClaimedUntil) {
		t.Fatalf("claim after the old closer's release = %v, want %v", got, second.ClosureClaimedUntil)
	}
}
