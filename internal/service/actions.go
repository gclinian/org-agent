package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// handleAction processes a click on an approval card. Every decision is a
// compare-and-swap on (status, revision), so a duplicate, concurrent or
// outdated click can never execute anything twice; it is only answered.
func (o *Orchestrator) handleAction(ctx context.Context, r *replier, sender domain.Employee, a domain.CardAction) error {
	r.log = r.log.With(slog.String("task_id", a.TaskID))
	task, err := o.tasks.Get(ctx, a.TaskID)
	if errors.Is(err, ports.ErrNotFound) {
		r.log.Info("action on an unknown task")
		r.text(ctx, msgTaskNotFound)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load task %s for action: %w", a.TaskID, err)
	}
	if task.AssigneeID != sender.ID {
		r.log.Warn("action by someone who is not the assignee")
		r.text(ctx, msgNotAssignee(*task))
		return nil
	}
	comment := strings.TrimSpace(a.Comment)
	err = o.recordEvent(ctx, domain.TaskEvent{
		TaskID: task.ID,
		Type:   domain.TaskEventActionReceived,
		Actor:  sender.ID,
		Payload: jsonPayload(map[string]any{
			"action": a.Type, "revision": a.Revision, "with_comment": comment != "",
		}),
	})
	if err != nil {
		return err
	}

	switch {
	case a.Type == domain.ActionApprove:
		return o.approve(ctx, r, sender, a)
	case a.Type == domain.ActionReject && comment != "":
		return o.rejectWithFeedback(ctx, r, sender, a, comment)
	case a.Type == domain.ActionReject:
		return o.requestRevision(ctx, r, sender, a)
	default:
		r.log.Warn("unknown card action", slog.String("action", string(a.Type)))
		r.text(ctx, msgUnsupportedDefault)
		return nil
	}
}

func (o *Orchestrator) approve(ctx context.Context, r *replier, sender domain.Employee, a domain.CardAction) error {
	task, err := o.transition(ctx, ports.TaskTransition{
		TaskID:         a.TaskID,
		From:           []domain.TaskStatus{domain.StatusWaitingApproval},
		To:             domain.StatusApproved,
		ExpectRevision: intPtr(a.Revision),
		Patch:          ports.TaskPatch{ResetAttempt: true},
		Event:          statusEvent(sender.ID, map[string]any{"action": a.Type, "revision": a.Revision}),
	})
	if errors.Is(err, ports.ErrConflict) {
		return o.answerStaleAction(ctx, r, a)
	}
	if err != nil {
		return err
	}
	r.log.Info("draft approved", slog.Int("revision", a.Revision))
	r.text(ctx, msgApprovalReceived(*task))
	o.nudge(ctx, task.ID)
	return nil
}

func (o *Orchestrator) rejectWithFeedback(ctx context.Context, r *replier, sender domain.Employee, a domain.CardAction, comment string) error {
	task, err := o.transition(ctx, ports.TaskTransition{
		TaskID:         a.TaskID,
		From:           []domain.TaskStatus{domain.StatusWaitingApproval},
		To:             domain.StatusRevising,
		ExpectRevision: intPtr(a.Revision),
		Patch: ports.TaskPatch{
			AppendFeedback: &domain.Feedback{Revision: a.Revision, Text: comment, At: o.clock.Now()},
			ResetAttempt:   true,
		},
		Event: &domain.TaskEvent{
			Type:    domain.TaskEventFeedbackReceived,
			Actor:   sender.ID,
			Payload: jsonPayload(map[string]any{"revision": a.Revision, "source": "card"}),
		},
	})
	if errors.Is(err, ports.ErrConflict) {
		return o.answerStaleAction(ctx, r, a)
	}
	if err != nil {
		return err
	}
	r.log.Info("draft rejected with feedback", slog.Int("revision", a.Revision))
	r.text(ctx, msgRedrafting(*task))
	o.nudge(ctx, task.ID)
	return nil
}

func (o *Orchestrator) requestRevision(ctx context.Context, r *replier, sender domain.Employee, a domain.CardAction) error {
	task, err := o.transition(ctx, ports.TaskTransition{
		TaskID:         a.TaskID,
		From:           []domain.TaskStatus{domain.StatusWaitingApproval},
		To:             domain.StatusRevisionRequested,
		ExpectRevision: intPtr(a.Revision),
		Event:          statusEvent(sender.ID, map[string]any{"action": a.Type, "revision": a.Revision}),
	})
	if errors.Is(err, ports.ErrConflict) {
		return o.reopenFeedback(ctx, r, a)
	}
	if err != nil {
		return err
	}
	r.log.Info("draft rejected; waiting for feedback", slog.Int("revision", a.Revision))
	r.text(ctx, msgAskForFeedback(*task))
	return nil
}

// reopenFeedback handles a second reject click on a card whose task already
// waits for feedback: it restarts the feedback window (Config.FeedbackWindow
// applies to senders who can also dispatch) and asks for the feedback
// again. This is how a supervisor whose window has passed can still give
// feedback. Any other conflict is answered as a stale action.
func (o *Orchestrator) reopenFeedback(ctx context.Context, r *replier, a domain.CardAction) error {
	task, err := o.transition(ctx, ports.TaskTransition{
		TaskID:         a.TaskID,
		From:           []domain.TaskStatus{domain.StatusRevisionRequested},
		To:             domain.StatusRevisionRequested,
		ExpectRevision: intPtr(a.Revision),
	})
	if errors.Is(err, ports.ErrConflict) {
		return o.answerStaleAction(ctx, r, a)
	}
	if err != nil {
		return err
	}
	r.log.Info("repeated reject; waiting for feedback again", slog.Int("revision", a.Revision))
	r.text(ctx, msgAskForFeedback(*task))
	return nil
}

// answerStaleAction explains why a click changed nothing, based on what the
// task is doing now. Nothing is executed here.
func (o *Orchestrator) answerStaleAction(ctx context.Context, r *replier, a domain.CardAction) error {
	task, err := o.tasks.Get(ctx, a.TaskID)
	if err != nil {
		return fmt.Errorf("reload task %s after a conflicting action: %w", a.TaskID, err)
	}
	r.log.Info("duplicate or outdated card action",
		slog.Int("clicked_revision", a.Revision),
		slog.Int("revision", task.Revision),
		slog.String("status", string(task.Status)))
	r.text(ctx, msgStaleAction(*task, a))
	return nil
}
