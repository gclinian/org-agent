package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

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

// deliverCard sends the approval card of the task's current revision to the
// assignee. A failure is returned; the card stays marked undelivered, so the
// redelivery (or the reconciler) sends it again.
func (o *Orchestrator) deliverCard(ctx context.Context, task *domain.Task) error {
	assigner, assignee, err := o.parties(ctx, task)
	if err != nil {
		return err
	}
	card := buildCard(task, assigner, assignee)
	channel, err := o.sendTo(ctx, task, assignee, domain.CardMessage(card))
	if err != nil {
		return fmt.Errorf("deliver card r%d of task %s: %w", task.Revision, task.ID, err)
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
	}
	if fb, ok := task.LatestFeedback(); ok && task.Revision > 1 {
		card.RevisionNote = fb.Text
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

// notifyClosure tells both parties how a terminal task ended: the assigner
// gets the structured report, the assignee a short notice. Only when both
// arrived is the task marked notified; otherwise the error is returned and
// the whole notification is retried. The assigner is served first so that
// a failure leaves nothing half-sent to the person who matters most.
func (o *Orchestrator) notifyClosure(ctx context.Context, task *domain.Task) error {
	assigner, assignee, err := o.parties(ctx, task)
	if err != nil {
		return err
	}
	report, err := o.supervisor.BuildReport(ctx, ports.ReportInput{
		Task: *task, Assigner: assigner, Assignee: assignee, Now: o.clock.Now(),
	})
	if err != nil {
		return fmt.Errorf("build report of task %s: %w", task.ID, err)
	}
	if _, err := o.sendTo(ctx, task, assigner, domain.ReportMessage(report)); err != nil {
		return fmt.Errorf("report task %s: %w", task.ID, err)
	}
	if _, err := o.sendTo(ctx, task, assignee, domain.TextMessage(msgClosingNotice(*task, assigner))); err != nil {
		return fmt.Errorf("notify assignee of task %s: %w", task.ID, err)
	}
	if err := o.tasks.MarkClosureNotified(ctx, task.ID, o.clock.Now()); err != nil {
		return fmt.Errorf("mark task %s notified: %w", task.ID, err)
	}
	return o.recordEvent(ctx, domain.TaskEvent{
		TaskID:  task.ID,
		Type:    domain.TaskEventNotified,
		Actor:   domain.ActorSystem,
		Payload: jsonPayload(map[string]any{"status": task.Status, "assigner": assigner.ID, "assignee": assignee.ID}),
	})
}
