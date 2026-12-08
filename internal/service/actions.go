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

// rejectWithFeedback handles a reject click that carries the feedback as a
// comment. It is taken while the clicked revision waits for approval, and
// also when the same revision already waits for feedback (a plain reject
// came first). A comment that is only thanks or an acknowledgement
// (domain.IsCourtesy) is no feedback: the click counts as a plain reject,
// which asks for the change.
func (o *Orchestrator) rejectWithFeedback(ctx context.Context, r *replier, sender domain.Employee, a domain.CardAction, comment string) error {
	if domain.IsCourtesy(comment) {
		return o.requestRevision(ctx, r, sender, a)
	}
	task, err := o.transition(ctx, ports.TaskTransition{
		TaskID:         a.TaskID,
		From:           []domain.TaskStatus{domain.StatusWaitingApproval, domain.StatusRevisionRequested},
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
	r.text(ctx, o.redraftingReply(ctx, r.log, sender, *task))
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
		return o.reopenFeedback(ctx, r, sender, a)
	}
	if err != nil {
		return err
	}
	r.log.Info("draft rejected; waiting for feedback", slog.Int("revision", a.Revision))
	r.text(ctx, o.askForFeedback(ctx, r.log, sender, *task))
	return nil
}

// askForFeedback asks sender, the assignee, for the feedback of task, just
// rejected. When another of their tasks also waits for feedback, it says
// that the next message goes to this card and that the other one is asked
// for afterwards, or, when their text would no longer be taken as the other
// task's feedback (nextTextIsFeedback), how to give it. A failing lookup
// only costs that addition.
func (o *Orchestrator) askForFeedback(ctx context.Context, log *slog.Logger, sender domain.Employee, task domain.Task) string {
	waiting, err := o.tasks.List(ctx, ports.TaskFilter{
		AssigneeID: task.AssigneeID,
		Statuses:   []domain.TaskStatus{domain.StatusRevisionRequested},
		Limit:      5,
	})
	if err != nil {
		log.Warn("cannot look up other tasks awaiting feedback", slog.Any("error", err))
		return msgAskForFeedback(task)
	}
	for _, other := range waiting {
		if other.ID == task.ID {
			continue
		}
		if !o.nextTextIsFeedback(sender, other) {
			return msgAskForFeedback(task) + "\n\n" + msgFeedbackStillPending(other)
		}
		return msgAskForFeedbackBefore(task, other)
	}
	return msgAskForFeedback(task)
}

// reopenFeedback handles a second reject click on a card whose task already
// waits for feedback: it restarts the feedback window (Config.FeedbackWindow
// applies to senders who can also dispatch) and asks for the feedback
// again. This is how a supervisor whose window has passed can still give
// feedback. Any other conflict is answered as a stale action.
func (o *Orchestrator) reopenFeedback(ctx context.Context, r *replier, sender domain.Employee, a domain.CardAction) error {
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
	r.text(ctx, o.askForFeedback(ctx, r.log, sender, *task))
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
