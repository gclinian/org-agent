package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ErrNoRoute means an employee has no platform account on any registered
// channel, so nothing can be delivered to them. The returned error wraps it
// and names the employee.
var ErrNoRoute = errors.New("no registered channel reaches the employee")

// route picks the account that reaches emp: the one on preferred (the
// task's source channel) when that channel is registered, otherwise the
// oldest binding whose channel is registered. This is what lets a boss on
// LINE dispatch to a subordinate who only uses another platform.
func (o *Orchestrator) route(ctx context.Context, preferred domain.ChannelType, emp domain.Employee) (ports.ChannelAdapter, domain.Identity, error) {
	ids, err := o.employees.ListIdentities(ctx, emp.ID)
	if err != nil {
		return nil, domain.Identity{}, fmt.Errorf("list identities of %s: %w", emp.ID, err)
	}
	var (
		fallback   ports.ChannelAdapter
		fallbackID domain.Identity
	)
	for _, id := range ids {
		adapter, ok := o.channels.Get(id.Channel)
		if !ok {
			continue
		}
		if id.Channel == preferred {
			return adapter, id, nil
		}
		if fallback == nil {
			fallback, fallbackID = adapter, id
		}
	}
	if fallback == nil {
		return nil, domain.Identity{}, fmt.Errorf("%w: %s (%s)", ErrNoRoute, emp.Name, emp.ID)
	}
	return fallback, fallbackID, nil
}

// sendTo delivers msg to emp, routed relative to task's source channel, and
// returns the channel used.
func (o *Orchestrator) sendTo(ctx context.Context, task *domain.Task, emp domain.Employee, msg domain.OutboundMessage) (domain.ChannelType, error) {
	adapter, id, err := o.route(ctx, task.SourceChannel, emp)
	if err != nil {
		return "", err
	}
	if err := adapter.SendMessage(ctx, id.ExternalUserID, msg); err != nil {
		return id.Channel, fmt.Errorf("send %s to %s via %s: %w", msg.Kind, emp.ID, id.Channel, err)
	}
	o.log.Info("message delivered",
		slog.String("task_id", task.ID),
		slog.String("employee_id", emp.ID),
		slog.String("channel", id.Channel.String()),
		slog.String("kind", string(msg.Kind)))
	return id.Channel, nil
}

// Idempotency keys of the three task messages. Each names one logical
// delivery, so a channel that can de-duplicate (LINE's X-Line-Retry-Key)
// drops a re-send of a message it already accepted. The durable flags
// (CardDeliveredRevision, ReportDeliveredAt, ClosureNotifiedAt) remain the
// main guard: LINE remembers a key for only 24 hours.
func cardKey(t *domain.Task) string   { return fmt.Sprintf("%s:card:r%d", t.ID, t.Revision) }
func reportKey(t *domain.Task) string { return t.ID + ":report" }
func noticeKey(t *domain.Task) string { return t.ID + ":closing-notice" }

// deliverCard sends the approval card of the task's current revision to the
// assignee. A failure is returned, and the card stays marked undelivered,
// so the redelivery (or the reconciler) sends it again; it is recorded once
// per bus message (see noteDeliveryFailure). Once deliveries have failed
// for Config.DeliveryTimeout and in at least Config.MinDeliveryAttempts
// rounds, the task FAILS instead and the assigner is told through the
// closing report. An assignee nobody
// can reach is treated the same way, not failed at once: their account may
// be bound in the meantime.
func (o *Orchestrator) deliverCard(ctx context.Context, task *domain.Task) error {
	assigner, assignee, err := o.parties(ctx, task)
	if err != nil {
		return err
	}
	card := buildCard(task, assigner, assignee)
	channel, err := o.sendTo(ctx, task, assignee, domain.CardMessage(card).WithIdempotencyKey(cardKey(task)))
	if err != nil {
		return o.cardUndelivered(ctx, task, assignee,
			fmt.Errorf("deliver card r%d of task %s: %w", task.Revision, task.ID, err))
	}
	if err := o.tasks.MarkCardDelivered(ctx, task.ID, task.Revision); err != nil {
		return fmt.Errorf("mark card r%d of task %s delivered: %w", task.Revision, task.ID, err)
	}
	return o.recordEvent(ctx, domain.TaskEvent{
		TaskID:  task.ID,
		Type:    domain.TaskEventCardSent,
		Actor:   domain.ActorSystem,
		Payload: jsonPayload(map[string]any{"revision": task.Revision, "channel": channel, "to": assignee.ID}),
	})
}

// cardUndelivered handles a failed card delivery: it returns cause for a
// retry, or, once the run of failures is given up (see
// noteDeliveryFailure), abandons the card and FAILS the task (nil).
//
// A failure that comes back after the task has moved on (the card reached
// the assignee although the push reported an error, and they already
// acted on it) concerns a card that no longer matters: it is logged and
// dropped (nil), with no failure recorded and no retry.
func (o *Orchestrator) cardUndelivered(ctx context.Context, task *domain.Task, assignee domain.Employee, cause error) error {
	failing, expired, err := o.noteDeliveryFailure(ctx, task)
	if errors.Is(err, ports.ErrConflict) {
		o.log.Debug("card delivery failed after the task moved on; nothing to retry",
			slog.String("task_id", task.ID), slog.Int("revision", task.Revision), slog.Any("error", cause))
		return nil
	}
	if err != nil {
		return errors.Join(cause, err)
	}
	if !expired {
		return cause
	}
	o.recordAbandoned(ctx, failing, "approval_card", assignee.ID, cause)
	reason := msgReasonCardUndeliverable(assignee)
	return o.closeFailed(ctx, ports.TaskTransition{
		TaskID:         task.ID,
		From:           []domain.TaskStatus{domain.StatusWaitingApproval},
		To:             domain.StatusFailed,
		ExpectRevision: intPtr(task.Revision),
		Patch:          ports.TaskPatch{FailureReason: strPtr(reason)},
		Event:          statusEvent(domain.ActorSystem, map[string]any{"reason": "card_undeliverable", "revision": task.Revision}),
	})
}

// noteDeliveryFailure records a failed delivery made for task (in its
// status and revision) and reports whether the current run of failures is
// to be given up: it has lasted at least Config.DeliveryTimeout AND counts
// at least Config.MinDeliveryAttempts failed rounds. A wrapped
// ports.ErrConflict means the task has moved on since: nothing was recorded
// and the failed delivery is moot.
//
// A failure is recorded at most once per bus message: on a redelivery
// (isRedelivery) nothing is recorded and the run is reported as not given
// up, so the caller returns the delivery error and the bus keeps retrying.
// A redelivery never needs to give up: had the run been long enough, the
// message's first delivery would have given it up.
func (o *Orchestrator) noteDeliveryFailure(ctx context.Context, task *domain.Task) (*domain.Task, bool, error) {
	if isRedelivery(ctx) {
		o.log.Debug("delivery failed again on a bus redelivery; not counted",
			slog.String("task_id", task.ID), slog.String("status", string(task.Status)))
		return task, false, nil
	}
	now := o.clock.Now()
	t, err := o.tasks.RecordDeliveryFailure(ctx, task.ID, task.Status, task.Revision, now)
	if err != nil {
		return nil, false, fmt.Errorf("record delivery failure of task %s: %w", task.ID, err)
	}
	return t, o.deliveryExpired(t, now), nil
}

// deliveryExpired reports whether the task's current run of failed
// deliveries is long and frequent enough to be given up. A run is never
// counted as fewer than one failure: a row last written by an older replica
// may carry DeliveryFailedSince without a count.
func (o *Orchestrator) deliveryExpired(t *domain.Task, now time.Time) bool {
	if t.DeliveryFailedSince == nil {
		return false
	}
	failures := max(t.DeliveryFailures, 1)
	return now.Sub(*t.DeliveryFailedSince) >= o.cfg.DeliveryTimeout && failures >= o.cfg.MinDeliveryAttempts
}

// recordAbandoned writes the audit entry of a delivery that is given up:
// what was not delivered, to whom, and why. A failure to write it is logged;
// giving up must not depend on the audit log.
func (o *Orchestrator) recordAbandoned(ctx context.Context, task *domain.Task, what, to string, cause error) {
	payload := map[string]any{"what": what, "to": to, "error": cause.Error()}
	if task != nil && task.DeliveryFailedSince != nil {
		payload["failing_since"] = task.DeliveryFailedSince
	}
	taskID := ""
	if task != nil {
		taskID = task.ID
	}
	o.log.Error("delivery abandoned", slog.String("task_id", taskID), slog.String("what", what),
		slog.String("to", to), slog.Any("error", cause))
	err := o.recordEvent(ctx, domain.TaskEvent{
		TaskID: taskID, Type: domain.TaskEventDeliveryAbandoned, Actor: domain.ActorSystem, Payload: jsonPayload(payload),
	})
	if err != nil {
		o.log.Error("cannot record abandoned delivery", slog.String("task_id", taskID), slog.Any("error", err))
	}
}

// buildCard describes the task's current draft as an approval card.
func buildCard(task *domain.Task, assigner, assignee domain.Employee) domain.ApprovalCard {
	card := domain.ApprovalCard{
		TaskID:   task.ID,
		Revision: task.Revision,
		Title:    task.Title,
		Assigner: displayName(assigner),
		Assignee: displayName(assignee),
		Request:  task.OriginalRequest,
		Actions: []domain.CardAction{
			{Type: domain.ActionApprove, TaskID: task.ID, Revision: task.Revision, Label: domain.LabelApprove},
			{Type: domain.ActionReject, TaskID: task.ID, Revision: task.Revision, Label: domain.LabelReject},
		},
		CreatedAt: task.UpdatedAt,
	}
	if d := task.Draft; d != nil {
		card.Summary = d.Summary
		card.Sections = d.Sections
		card.Meeting = d.Meeting
		card.AlternativeSlots = d.AlternativeSlots
		card.Notes = d.Notes
	}
	if fb, ok := task.LatestFeedback(); ok && task.Revision > 1 {
		// A notice the service wrote itself is flagged, so the card does not
		// present it as feedback: the assignee approved the previous revision
		// and asked for nothing.
		card.RevisionNote = strings.TrimSpace(fb.Text)
		card.RevisionNoteFromSystem = fb.FromSystem()
	}
	return card
}

// displayName renders an employee as "name title", e.g. 林志豪 總經理.
func displayName(e domain.Employee) string {
	if e.Title == "" {
		return e.Name
	}
	return e.Name + " " + e.Title
}

// closureHold is how long one worker holds the right to send a task's
// closing messages (TaskRepository.ClaimClosure). It covers the worst case
// of what it guards: BuildReport is deterministic, and each of the two
// channel sends is bounded by its adapter's HTTP time-out. An attempt that
// does not end in MarkClosureNotified releases its own claim at once
// (ReleaseClosure); a worker that dies holding it delays the closing
// messages until the claim expires.
const closureHold = 2 * time.Minute

// notifyClosure tells both parties how a terminal task ended: the assigner
// gets the structured report, the assignee a short notice, in that order.
//
// Only one worker sends them at a time: it first claims the closure, and a
// task another worker is closing (or that was closed already) is left alone
// (nil). The task the claim returns is the snapshot used from then on, so
// what another worker delivered before (ReportDeliveredAt) is never sent
// again.
//
// Each delivery is tracked on its own. The report is sent only while
// ReportDeliveredAt is unset and is marked delivered right after it went
// out, so retrying a failing notice never re-sends it. A failed delivery is
// returned for a retry, and recorded once per bus message (see
// noteDeliveryFailure), until the run of failures is given up: it lasted
// Config.DeliveryTimeout and counts Config.MinDeliveryAttempts rounds. Then the
// outstanding messages are abandoned (an audit entry says what did not
// reach whom). A notice to an assignee no channel reaches is abandoned at
// once. In every case ClosureNotifiedAt is set at the end, so nothing more
// is sent about the task.
//
// Every exit that does not end in MarkClosureNotified (a failed delivery,
// lookup, report or mark) releases the claim this attempt took, and only
// that one (ReleaseClosure compares it), so the retry need not wait for the
// hold to expire.
func (o *Orchestrator) notifyClosure(ctx context.Context, snapshot *domain.Task) error {
	task, err := o.tasks.ClaimClosure(ctx, snapshot.ID, o.clock.Now(), closureHold)
	if errors.Is(err, ports.ErrConflict) {
		o.log.Debug("closure already sent or being sent by another worker", slog.String("task_id", snapshot.ID))
		return nil
	}
	if errors.Is(err, ports.ErrNotFound) {
		o.log.Warn("closure of an unknown task ignored", slog.String("task_id", snapshot.ID))
		return nil
	}
	if err != nil {
		return fmt.Errorf("claim closure of task %s: %w", snapshot.ID, err)
	}
	notified, keepClaim := false, false
	defer func() {
		if !notified && !keepClaim {
			o.releaseClosure(ctx, task)
		}
	}()
	assigner, assignee, err := o.parties(ctx, task)
	if err != nil {
		return err
	}
	reported := task.ReportDeliveredAt != nil
	gaveUp := false
	if !reported {
		reported, gaveUp, err = o.sendReport(ctx, task, assigner, assignee)
		if errors.Is(err, errDeliveryMoot) {
			keepClaim = true
			return nil
		}
		if err != nil {
			return err
		}
	}

	notice := domain.TextMessage(msgClosingNotice(*task, assigner, reported)).WithIdempotencyKey(noticeKey(task))
	noticed := true
	if _, err := o.sendTo(ctx, task, assignee, notice); err != nil {
		cause := fmt.Errorf("notify assignee of task %s: %w", task.ID, err)
		failing := task
		if !gaveUp && !errors.Is(err, ErrNoRoute) {
			var expired bool
			failing, expired, err = o.noteDeliveryFailure(ctx, task)
			if errors.Is(err, ports.ErrConflict) {
				o.log.Debug("closing notice failed after the task moved on; nothing to retry",
					slog.String("task_id", task.ID), slog.Any("error", cause))
				keepClaim = true
				return nil
			}
			if err != nil {
				return errors.Join(cause, err)
			}
			if !expired {
				return cause
			}
		}
		o.recordAbandoned(ctx, failing, "closing_notice", assignee.ID, cause)
		noticed = false
	}

	if err := o.tasks.MarkClosureNotified(ctx, task.ID, o.clock.Now()); err != nil {
		return fmt.Errorf("mark task %s notified: %w", task.ID, err)
	}
	notified = true
	if !reported {
		return nil
	}
	return o.recordEvent(ctx, domain.TaskEvent{
		TaskID: task.ID,
		Type:   domain.TaskEventNotified,
		Actor:  domain.ActorSystem,
		Payload: jsonPayload(map[string]any{
			"status": task.Status, "assigner": assigner.ID, "assignee": assignee.ID, "assignee_notified": noticed,
		}),
	})
}

// errDeliveryMoot reports that a failed closing delivery belongs to a state
// the task has left (RecordDeliveryFailure answered ErrConflict).
var errDeliveryMoot = errors.New("delivery failed after the task moved on")

// releaseClosure gives back the closure claim held in task (as ClaimClosure
// returned it). It runs detached from ctx, since the attempt often ends
// because ctx did. A failure is only logged: the claim then expires.
func (o *Orchestrator) releaseClosure(ctx context.Context, task *domain.Task) {
	if task.ClosureClaimedUntil == nil {
		return
	}
	rctx, cancel := detached(ctx)
	defer cancel()
	if err := o.tasks.ReleaseClosure(rctx, task.ID, *task.ClosureClaimedUntil); err != nil {
		o.log.Warn("cannot release the closure claim; it expires by itself",
			slog.String("task_id", task.ID), slog.Time("claimed_until", *task.ClosureClaimedUntil), slog.Any("error", err))
	}
}

// sendReport sends the closing report to the assigner and marks it
// delivered. It reports whether the report was delivered and whether it was
// given up (see noteDeliveryFailure). An error means "retry later", except
// errDeliveryMoot: the task moved on and there is nothing to retry.
func (o *Orchestrator) sendReport(ctx context.Context, task *domain.Task, assigner, assignee domain.Employee) (delivered, gaveUp bool, err error) {
	report, err := o.supervisor.BuildReport(ctx, ports.ReportInput{
		Task: *task, Assigner: assigner, Assignee: assignee, Now: o.clock.Now(),
	})
	if err != nil {
		return false, false, fmt.Errorf("build report of task %s: %w", task.ID, err)
	}
	msg := domain.ReportMessage(report).WithIdempotencyKey(reportKey(task))
	if _, err := o.sendTo(ctx, task, assigner, msg); err != nil {
		cause := fmt.Errorf("report task %s: %w", task.ID, err)
		failing, expired, err := o.noteDeliveryFailure(ctx, task)
		if errors.Is(err, ports.ErrConflict) {
			o.log.Debug("closing report failed after the task moved on; nothing to retry",
				slog.String("task_id", task.ID), slog.Any("error", cause))
			return false, false, errDeliveryMoot
		}
		if err != nil {
			return false, false, errors.Join(cause, err)
		}
		if !expired {
			return false, false, cause
		}
		o.recordAbandoned(ctx, failing, "closing_report", assigner.ID, cause)
		return false, true, nil
	}
	// Mark it at once: from here on a failure elsewhere must not send it
	// again. Should the mark itself fail, the retry re-sends under the same
	// idempotency key, which LINE de-duplicates.
	if err := o.tasks.MarkReportDelivered(ctx, task.ID, o.clock.Now()); err != nil {
		return false, false, fmt.Errorf("mark report of task %s delivered: %w", task.ID, err)
	}
	return true, false, nil
}
