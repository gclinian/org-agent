package app_test

// End-to-end scenarios for delivery retries and revision feedback, with the
// real in-process bus: a failing delivery counts once per bus message, not
// once per bus retry, so a short outage before a sleep or restart does not
// give a card or a closing report up; and thanks, a second reject with a
// comment and two rejected cards are each taken as what they are. Like the
// other scenarios they run on the memory backend and on PostgreSQL.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/internal/service"
)

// outage fails every send of one message kind while down is set (the
// network is gone) and counts the failed sends.
type outage struct {
	kind   domain.MessageKind
	down   atomic.Bool
	failed atomic.Int32
}

func (o *outage) wrap() harnessOption {
	return withWrapChannel(func(a ports.ChannelAdapter) ports.ChannelAdapter { return outageChannel{a, o} })
}

type outageChannel struct {
	ports.ChannelAdapter
	o *outage
}

func (c outageChannel) SendMessage(ctx context.Context, to string, msg domain.OutboundMessage) error {
	if msg.Kind == c.o.kind && c.o.down.Load() {
		c.o.failed.Add(1)
		return errNetworkDown
	}
	return c.ChannelAdapter.SendMessage(ctx, to, msg)
}

var errNetworkDown = errors.New("dial tcp: network is unreachable")

// waitFailedSends waits until the outage has failed n sends, then a moment
// longer, so the bus has given the message up and no handler is still
// recording.
func (o *outage) waitFailedSends(h *harness, n int32) {
	h.t.Helper()
	deadline := time.Now().Add(stepTimeout)
	for o.failed.Load() < n {
		if time.Now().After(deadline) {
			h.t.Fatalf("%d failed sends of %s, want %d\n%s", o.failed.Load(), o.kind, n, h.dump())
		}
		time.Sleep(10 * time.Millisecond)
	}
	quiet()
	if got := o.failed.Load(); got != n {
		h.t.Fatalf("%d failed sends of %s, want exactly %d", got, o.kind, n)
	}
}

// reconcileRound runs one reconcile pass that must queue exactly the task.
func (h *harness) reconcileRound() {
	h.t.Helper()
	if n, err := h.app.Orchestrator.Reconcile(context.Background()); err != nil || n != 1 {
		h.t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
}

// busAttempts is the default BUS_MAX_ATTEMPTS: one message and its retries.
const busAttempts = 5

// reconcileInterval is the reconcile interval (and so the reconcile grace)
// of the delivery scenarios: long enough that the background reconciler
// never runs during a scenario, which drives the passes itself.
const reconcileInterval = 5 * time.Minute

func withReconcileInterval() harnessOption {
	return withEnv(map[string]string{"RECONCILE_INTERVAL": reconcileInterval.String()})
}

// TestCardOutageCountsOnceThroughBusRetries: the card push fails through a
// whole burst of bus retries, which is one failed round. The laptop then
// sleeps for 11 minutes and the first round after waking fails too: two
// rounds, so the card is not given up, and once the network is back the
// card arrives and the flow completes.
func TestCardOutageCountsOnceThroughBusRetries(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		cards := &outage{kind: domain.MessageApprovalCard}
		cards.down.Store(true)
		h := newHarness(t, backend, cards.wrap(), withReconcileInterval())

		h.say(boss, demoRequest)
		cards.waitFailedSends(h, busAttempts)
		tasks := h.bossTasks()
		if len(tasks) != 1 {
			t.Fatalf("tasks = %d", len(tasks))
		}
		id := tasks[0].ID
		if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.DeliveryFailures != 1 {
			t.Fatalf("after the burst: %s with %d failures, want WAITING_APPROVAL with 1", got.Status, got.DeliveryFailures)
		}

		h.clock.Advance(11 * time.Minute)
		h.reconcileRound()
		cards.waitFailedSends(h, 2*busAttempts)
		if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.DeliveryFailures != 2 {
			t.Fatalf("after the round on waking: %s with %d failures (%q), want WAITING_APPROVAL with 2",
				got.Status, got.DeliveryFailures, got.FailureReason)
		}

		cards.down.Store(false)
		h.clock.Advance(reconcileInterval + time.Second)
		before := h.lastSeq()
		h.reconcileRound()
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1)).Message.Card
		report := h.approveAndReport(xiaoming, card, before)
		if report.Status != domain.StatusCompleted {
			t.Fatalf("report status = %s", report.Status)
		}
	})
}

// TestReportOutageCountsOnceThroughBusRetries: the same for the closing
// report to the boss. Two failed rounds 11 minutes apart abandon nothing,
// and the report arrives once the network is back.
func TestReportOutageCountsOnceThroughBusRetries(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		reports := &outage{kind: domain.MessageTaskReport}
		h := newHarness(t, backend, reports.wrap(), withReconcileInterval())

		h.say(boss, demoRequest)
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1)).Message.Card
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
		reports.down.Store(true)
		h.click(xiaoming, mustAction(t, card, domain.ActionApprove))
		reports.waitFailedSends(h, busAttempts)
		check := func(failures int) {
			t.Helper()
			got := h.task(card.TaskID)
			if got.Status != domain.StatusCompleted || got.DeliveryFailures != failures || got.ClosureNotifiedAt != nil {
				t.Fatalf("task = %s with %d failures, notified %v; want COMPLETED with %d, not notified",
					got.Status, got.DeliveryFailures, got.ClosureNotifiedAt, failures)
			}
			if n := countEvents(h.events(card.TaskID), domain.TaskEventDeliveryAbandoned); n != 0 {
				t.Fatalf("%d deliveries abandoned", n)
			}
		}
		check(1)

		h.clock.Advance(11 * time.Minute)
		h.reconcileRound()
		reports.waitFailedSends(h, 2*busAttempts)
		check(2)

		reports.down.Store(false)
		h.clock.Advance(reconcileInterval + time.Second)
		h.reconcileRound()
		h.wait(boss, 0, "the closing report", isKind(domain.MessageTaskReport))
		h.waitTask(card.TaskID, "marked notified", func(t *domain.Task) bool { return t.ClosureNotifiedAt != nil })
		quiet()
		if n := countKind(h.mock.Messages(boss), domain.MessageTaskReport); n != 1 {
			t.Fatalf("boss got %d reports, want 1", n)
		}
		notice := h.wait(xiaoming, 0, "the closing notice", func(r mock.Record) bool {
			return r.IdempotencyKey == card.TaskID+":closing-notice"
		})
		if !strings.Contains(notice.Text, "已同步回報給林志豪") {
			t.Errorf("closing notice = %q", notice.Text)
		}
	})
}

// TestSpacedFailedRoundsGiveTheCardUp: rounds a reconcile interval apart
// that fail for longer than the delivery time-out, at least the minimum
// number of them, still give the card up and FAIL the task. The time-out
// alone (from the third round on) is not enough.
func TestSpacedFailedRoundsGiveTheCardUp(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		const attempts = 2 // short bus bursts keep the scenario fast
		cards := &outage{kind: domain.MessageApprovalCard}
		cards.down.Store(true)
		h := newHarness(t, backend, cards.wrap(), withEnv(map[string]string{
			"BUS_MAX_ATTEMPTS": "2", "RECONCILE_INTERVAL": reconcileInterval.String(),
		}))

		h.say(boss, demoRequest)
		cards.waitFailedSends(h, attempts)
		id := h.bossTasks()[0].ID
		spacing := reconcileInterval
		for round := 2; round < service.DefaultMinDeliveryAttempts; round++ {
			h.clock.Advance(spacing)
			h.reconcileRound()
			cards.waitFailedSends(h, int32(round*attempts))
			if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.DeliveryFailures != round {
				t.Fatalf("round %d: %s with %d failures", round, got.Status, got.DeliveryFailures)
			}
		}
		// The last round: the minimum count and the time-out are both reached.
		h.clock.Advance(spacing)
		h.reconcileRound()
		got := h.waitStatus(id, domain.StatusFailed)
		if !strings.Contains(got.FailureReason, "審批卡片一直無法送達承辦人王小明") {
			t.Fatalf("failure reason = %q", got.FailureReason)
		}
		report := h.wait(boss, 0, "the failure report", isKind(domain.MessageTaskReport)).Message.Report
		if report.Status != domain.StatusFailed {
			t.Fatalf("report status = %s", report.Status)
		}
	})
}

// events returns the task's audit log.
func (h *harness) events(taskID string) []domain.TaskEvent {
	h.t.Helper()
	events, err := h.app.Tasks.ListEvents(context.Background(), taskID)
	if err != nil {
		h.t.Fatalf("list events: %v", err)
	}
	return events
}

// TestCourtesyAfterRejectPromptKeepsTheRealFeedback: the assignee answers
// the reject prompt with 「好的」 and then types the change. 「好的」 is not
// taken as feedback; the change is, and the new card follows it.
func TestCourtesyAfterRejectPromptKeepsTheRealFeedback(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		nextThu := time.Date(2026, 12, 17, 10, 0, 0, 0, h.loc)
		h.say(boss, demoRequest)
		first := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		card := first.Message.Card
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
		h.click(xiaoming, mustAction(t, card, domain.ActionReject))
		prompt := h.wait(xiaoming, first.Seq, "the feedback prompt", isKind(domain.MessageText))
		h.waitStatus(card.TaskID, domain.StatusRevisionRequested)

		h.say(xiaoming, "好的")
		again := h.wait(xiaoming, prompt.Seq, "the request for the change", isKind(domain.MessageText))
		if !strings.HasPrefix(again.Text, "好的。") || !strings.Contains(again.Text, "還在等您的修改意見") {
			t.Fatalf("answer to 好的 = %q", again.Text)
		}
		if got := h.task(card.TaskID); got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
			t.Fatalf("after 好的: %s %+v", got.Status, got.Feedback)
		}

		h.say(xiaoming, demoFeedback)
		revised := h.wait(xiaoming, again.Seq, "the revised card", isCardRevision(2)).Message.Card
		if revised.Meeting == nil || !revised.Meeting.Start.Equal(nextThu) {
			t.Fatalf("revised meeting = %+v, want %s", revised.Meeting, nextThu)
		}
		got := h.task(card.TaskID)
		if len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback || got.Feedback[0].Revision != 1 {
			t.Fatalf("feedback = %+v, want only %q", got.Feedback, demoFeedback)
		}
	})
}

// TestRejectThenRejectWithComment: a plain reject, then a reject click on
// the same card carrying a comment (mockcli `/reject <text>`). The comment
// is the feedback.
func TestRejectThenRejectWithComment(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, demoRequest)
		first := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		card := first.Message.Card
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
		reject := mustAction(t, card, domain.ActionReject)
		h.click(xiaoming, reject)
		prompt := h.wait(xiaoming, first.Seq, "the feedback prompt", isKind(domain.MessageText))
		h.waitStatus(card.TaskID, domain.StatusRevisionRequested)

		before := prompt.Seq
		h.webhook(map[string]any{"user_id": xiaoming, "type": "action", "action_data": reject.Encode(), "comment": demoFeedback})
		ack := h.wait(xiaoming, before, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "收到您的修改意見") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		h.wait(xiaoming, ack.Seq, "the revised card", isCardRevision(2))
		got := h.task(card.TaskID)
		if len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback {
			t.Fatalf("feedback = %+v", got.Feedback)
		}
	})
}

// TestManagerTwoRejectsPromise: 張美玲, a manager who is also an assignee,
// rejects two cards more than the feedback window apart. She is not told
// that her next message goes to the first card (it would be planned as an
// instruction) but how to give its feedback.
func TestManagerTwoRejectsPromise(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		meiling := demodata.MockMeiling
		h.say(boss, "請美玲整理大安科技上季的報價")
		a := h.wait(meiling, 0, "the first card", isCardRevision(1)).Message.Card
		h.say(boss, "請美玲約宏遠電子下週三下午開會")
		b := h.wait(meiling, 0, "the second card", func(r mock.Record) bool {
			return isCardRevision(1)(r) && r.Message.Card.TaskID != a.TaskID
		}).Message.Card
		h.waitEvents(a.TaskID, domain.TaskEventCardSent, 1)
		h.waitEvents(b.TaskID, domain.TaskEventCardSent, 1)

		before := h.lastSeq()
		h.click(meiling, mustAction(t, a, domain.ActionReject))
		first := h.wait(meiling, before, "the first feedback prompt", isKind(domain.MessageText))
		h.waitStatus(a.TaskID, domain.StatusRevisionRequested)
		h.clock.Advance(40 * time.Minute)
		before = first.Seq
		h.click(meiling, mustAction(t, b, domain.ActionReject))
		prompt := h.wait(meiling, before, "the second feedback prompt", isKind(domain.MessageText))
		h.waitStatus(b.TaskID, domain.StatusRevisionRequested)
		h.clock.Advance(time.Second)
		h.say(meiling, demoFeedback)
		ack := h.wait(meiling, prompt.Seq, "the feedback acknowledgement", isKind(domain.MessageText))

		for _, text := range []string{prompt.Text, ack.Text} {
			if strings.Contains(text, "下一則訊息會當成它的修改意見") || strings.Contains(text, "會再請您提供") {
				t.Errorf("promised her next message to the first card: %q", text)
			}
			if !strings.Contains(text, domain.ShortID(a.TaskID)) || !strings.Contains(text, "仍在等您的修改意見") ||
				!strings.Contains(text, "再按一次「退回修改」") {
				t.Errorf("does not say how to give the first card's feedback: %q", text)
			}
		}
		if got := h.task(b.TaskID); len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback {
			t.Fatalf("second task feedback = %+v", got.Feedback)
		}
	})
}

// TestManagerCourtesyRestartsTheFeedbackWindow: 張美玲 rejects her own card
// and, late in the feedback window, answers the prompt with 「好的」. She is
// told to type the change, so the window starts again: the change she types
// after the original window has passed is still her feedback.
func TestManagerCourtesyRestartsTheFeedbackWindow(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		meiling := demodata.MockMeiling
		h.say(boss, "請美玲約宏遠電子下週三下午開會")
		first := h.wait(meiling, 0, "the approval card", isCardRevision(1))
		card := first.Message.Card
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
		h.click(meiling, mustAction(t, card, domain.ActionReject))
		prompt := h.wait(meiling, first.Seq, "the feedback prompt", isKind(domain.MessageText))
		h.waitStatus(card.TaskID, domain.StatusRevisionRequested)

		h.clock.Advance(25 * time.Minute)
		h.say(meiling, "好的")
		again := h.wait(meiling, prompt.Seq, "the request for the change", isKind(domain.MessageText))
		if !strings.Contains(again.Text, "請直接輸入需要修改的地方") {
			t.Fatalf("answer to 好的 = %q", again.Text)
		}

		// 35 minutes after the reject, 10 after being told to type the change.
		h.clock.Advance(10 * time.Minute)
		h.say(meiling, demoFeedback)
		h.wait(meiling, again.Seq, "the revised card", isCardRevision(2))
		got := h.task(card.TaskID)
		if len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback {
			t.Fatalf("feedback = %+v, want only %q", got.Feedback, demoFeedback)
		}
	})
}
