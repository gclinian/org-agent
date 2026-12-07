package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// AdvanceTask looks at the task's persisted state and does whatever that
// state requires. It is level-triggered and idempotent: safe to call any
// number of times, from any replica, in any order. A returned error asks the
// bus for a redelivery with backoff; nil means there is nothing more to do
// for now (including "another worker is on it" and "no such task").
func (o *Orchestrator) AdvanceTask(ctx context.Context, taskID string) error {
	task, err := o.tasks.Get(ctx, taskID)
	if errors.Is(err, ports.ErrNotFound) {
		o.log.Warn("advance of an unknown task ignored", slog.String("task_id", taskID))
		return nil
	}
	if err != nil {
		return fmt.Errorf("load task %s: %w", taskID, err)
	}

	switch task.Status {
	case domain.StatusDispatched, domain.StatusRevising, domain.StatusInProgress:
		return o.draft(ctx, taskID)
	case domain.StatusWaitingApproval:
		if task.CardDeliveredRevision < task.Revision {
			return o.deliverCard(ctx, task)
		}
		return nil
	case domain.StatusApproved:
		return o.execute(ctx, task)
	case domain.StatusCompleted, domain.StatusFailed:
		if task.ClosureNotifiedAt == nil {
			return o.notifyClosure(ctx, task)
		}
		return nil
	case domain.StatusRevisionRequested:
		return nil
	default:
		return fmt.Errorf("task %s has unknown status %q", taskID, task.Status)
	}
}

// ---- drafting --------------------------------------------------------------

// draft claims the task and lets the assignee's agent produce a draft.
func (o *Orchestrator) draft(ctx context.Context, taskID string) error {
	log := o.log.With(slog.String("task_id", taskID))
	task, err := o.tasks.Claim(ctx, taskID, o.clock.Now(), o.cfg.Lease)
	if errors.Is(err, ports.ErrConflict) || errors.Is(err, ports.ErrNotFound) {
		log.Debug("task not claimable; someone else holds it", slog.Any("reason", err))
		return nil
	}
	if err != nil {
		return fmt.Errorf("claim task %s: %w", taskID, err)
	}
	attempt := task.Attempt
	log = log.With(slog.Int("attempt", attempt))
	if attempt > o.cfg.MaxAttempts {
		log.Warn("drafting attempts exhausted")
		return o.fail(ctx, task, attempt, msgReasonDraftAttempts)
	}

	log.Info("drafting started")
	out, err := o.runDraft(ctx, task)
	if err != nil {
		return o.draftFailed(ctx, log, task, err)
	}
	for _, tr := range out.Trace {
		err := o.recordEvent(ctx, domain.TaskEvent{
			TaskID: taskID, Type: domain.TaskEventToolCalled, Actor: domain.ActorAgent, Payload: jsonPayload(tr),
		})
		if err != nil {
			// The audit trail of read-only lookups is not worth losing the
			// draft over: report it loudly and carry on.
			log.Error("cannot record tool call", slog.String("tool", tr.Name), slog.Any("error", err))
		}
	}

	draft := out.Draft
	updated, err := o.transition(ctx, ports.TaskTransition{
		TaskID:        taskID,
		From:          []domain.TaskStatus{domain.StatusInProgress},
		To:            domain.StatusWaitingApproval,
		ExpectAttempt: intPtr(attempt),
		Patch: ports.TaskPatch{
			Draft:         &draft,
			BumpRevision:  true,
			Transcript:    out.Transcript,
			SetTranscript: true,
			ResetAttempt:  true,
		},
		Event: &domain.TaskEvent{
			Type:  domain.TaskEventDraftSubmitted,
			Actor: domain.ActorAgent,
			Payload: jsonPayload(map[string]any{
				"revision": task.Revision + 1, "planned_actions": len(draft.PlannedActions),
			}),
		},
	})
	if errors.Is(err, ports.ErrConflict) {
		log.Warn("lease lost while drafting; draft discarded")
		return nil
	}
	if err != nil {
		return err
	}
	log.Info("draft submitted", slog.Int("revision", updated.Revision))
	return o.deliverCard(ctx, updated)
}

// runDraft calls the employee agent, bounded by the lease: past it another
// worker may take the task over and this run would be wasted.
func (o *Orchestrator) runDraft(ctx context.Context, task *domain.Task) (*ports.DraftOutput, error) {
	assigner, assignee, err := o.parties(ctx, task)
	if err != nil {
		return nil, err
	}
	draftCtx, cancel := context.WithTimeout(ctx, o.cfg.Lease)
	defer cancel()
	out, err := o.employee.Draft(draftCtx, ports.DraftInput{
		Task: *task, Assigner: assigner, Assignee: assignee, Now: o.clock.Now(),
	})
	if err != nil {
		return nil, fmt.Errorf("employee agent: %w", err)
	}
	if out == nil {
		return nil, errors.New("employee agent returned no draft")
	}
	return out, nil
}

// draftFailed records a failed drafting attempt. On the last allowed attempt
// the task FAILS; otherwise it goes back to its queue and the cause is
// returned so the bus redelivers with backoff.
func (o *Orchestrator) draftFailed(ctx context.Context, log *slog.Logger, task *domain.Task, cause error) error {
	attempt := task.Attempt
	log.Warn("drafting failed", slog.Any("error", cause))
	if err := o.recordEvent(ctx, *errorEvent(task.ID, "draft", attempt, cause)); err != nil {
		log.Error("cannot record drafting error", slog.Any("error", err))
	}
	if attempt >= o.cfg.MaxAttempts {
		return o.fail(ctx, task, attempt, msgReasonDraftFailed)
	}
	queue := task.QueueStatus()
	_, err := o.transition(ctx, ports.TaskTransition{
		TaskID:        task.ID,
		From:          []domain.TaskStatus{domain.StatusInProgress},
		To:            queue,
		ExpectAttempt: intPtr(attempt),
		Event:         statusEvent(domain.ActorSystem, map[string]any{"reason": "draft_failed", "attempt": attempt}),
	})
	switch {
	case errors.Is(err, ports.ErrConflict):
		log.Info("lease already taken over; nothing to release")
	case err != nil:
		return errors.Join(fmt.Errorf("draft task %s: %w", task.ID, cause), err)
	}
	return fmt.Errorf("draft task %s (attempt %d of %d): %w", task.ID, attempt, o.cfg.MaxAttempts, cause)
}

// fail moves an IN_PROGRESS task held with attempt to FAILED and sends the
// closing notifications. A conflict means another worker moved it on.
func (o *Orchestrator) fail(ctx context.Context, task *domain.Task, attempt int, reason string) error {
	return o.failFrom(ctx, task, domain.StatusInProgress, attempt, reason)
}

func (o *Orchestrator) failFrom(ctx context.Context, task *domain.Task, from domain.TaskStatus, attempt int, reason string) error {
	failed, err := o.transition(ctx, ports.TaskTransition{
		TaskID:        task.ID,
		From:          []domain.TaskStatus{from},
		To:            domain.StatusFailed,
		ExpectAttempt: intPtr(attempt),
		Patch:         ports.TaskPatch{FailureReason: strPtr(reason)},
		Event:         statusEvent(domain.ActorSystem, map[string]any{"reason": reason, "attempt": attempt}),
	})
	if errors.Is(err, ports.ErrConflict) {
		o.log.Info("task moved on before it could be failed", slog.String("task_id", task.ID))
		return nil
	}
	if err != nil {
		return err
	}
	o.log.Warn("task failed", slog.String("task_id", task.ID), slog.String("reason", reason))
	return o.notifyClosure(ctx, failed)
}

// ---- execution -------------------------------------------------------------

// execute runs the approved draft's planned actions and completes the task.
// Every action carries an idempotency key derived from the task, revision
// and position, so re-running after a crash or a partial failure never
// repeats a side effect.
func (o *Orchestrator) execute(ctx context.Context, task *domain.Task) error {
	log := o.log.With(slog.String("task_id", task.ID), slog.Int("attempt", task.Attempt))
	results, err := o.runActions(ctx, task)
	if err != nil {
		return o.executionFailed(ctx, log, task, err)
	}
	done, err := o.transition(ctx, ports.TaskTransition{
		TaskID: task.ID,
		From:   []domain.TaskStatus{domain.StatusApproved},
		To:     domain.StatusCompleted,
		Patch: ports.TaskPatch{
			Result:       &domain.TaskResult{Actions: results},
			ResetAttempt: true,
		},
		Event: statusEvent(domain.ActorSystem, map[string]any{"actions": len(results)}),
	})
	if errors.Is(err, ports.ErrConflict) {
		log.Info("another worker completed the task")
		return nil
	}
	if err != nil {
		return err
	}
	log.Info("task completed", slog.Int("actions", len(results)))
	return o.notifyClosure(ctx, done)
}

func (o *Orchestrator) runActions(ctx context.Context, task *domain.Task) ([]domain.ActionResult, error) {
	if task.Draft == nil || len(task.Draft.PlannedActions) == 0 {
		return nil, nil
	}
	assignee, err := o.employees.Get(ctx, task.AssigneeID)
	if err != nil {
		return nil, fmt.Errorf("load assignee %s: %w", task.AssigneeID, err)
	}
	results := make([]domain.ActionResult, 0, len(task.Draft.PlannedActions))
	for i, action := range task.Draft.PlannedActions {
		key := fmt.Sprintf("%s:r%d:a%d", task.ID, task.Revision, i)
		res, err := o.tools.Execute(ctx, action.Tool, ports.ToolInput{
			Arguments:      action.Arguments,
			Actor:          *assignee,
			TaskID:         task.ID,
			IdempotencyKey: key,
		})
		if err != nil {
			return nil, fmt.Errorf("action %d (%s): %w", i, action.Tool, err)
		}
		result := domain.ActionResult{
			Tool: action.Tool, Summary: res.Summary, Output: res.Content, ExecutedAt: o.clock.Now(),
		}
		results = append(results, result)
		err = o.recordEvent(ctx, domain.TaskEvent{
			TaskID: task.ID,
			Type:   domain.TaskEventActionExecuted,
			Actor:  domain.ActorSystem,
			Payload: jsonPayload(map[string]any{
				"index": i, "tool": action.Tool, "summary": res.Summary, "idempotency_key": key,
			}),
		})
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

// executionFailed counts a failed execution attempt; when the attempts are
// used up the task FAILS, otherwise the cause is returned for redelivery.
func (o *Orchestrator) executionFailed(ctx context.Context, log *slog.Logger, task *domain.Task, cause error) error {
	log.Warn("executing approved actions failed", slog.Any("error", cause))
	counted, err := o.transition(ctx, ports.TaskTransition{
		TaskID:        task.ID,
		From:          []domain.TaskStatus{domain.StatusApproved},
		To:            domain.StatusApproved,
		ExpectAttempt: intPtr(task.Attempt),
		Patch:         ports.TaskPatch{BumpAttempt: true},
		Event:         errorEvent(task.ID, "execute", task.Attempt+1, cause),
	})
	if errors.Is(err, ports.ErrConflict) {
		log.Info("another worker moved the task on meanwhile")
		return nil
	}
	if err != nil {
		return errors.Join(fmt.Errorf("execute task %s: %w", task.ID, cause), err)
	}
	if counted.Attempt >= o.cfg.MaxAttempts {
		return o.failFrom(ctx, counted, domain.StatusApproved, counted.Attempt, msgReasonExecuteFailed)
	}
	return fmt.Errorf("execute task %s (attempt %d of %d): %w", task.ID, counted.Attempt, o.cfg.MaxAttempts, cause)
}

// errorEvent is the audit entry of a failed attempt.
func errorEvent(taskID, phase string, attempt int, cause error) *domain.TaskEvent {
	return &domain.TaskEvent{
		TaskID: taskID,
		Type:   domain.TaskEventError,
		Actor:  domain.ActorSystem,
		Payload: jsonPayload(map[string]any{
			"phase": phase, "attempt": attempt, "error": cause.Error(),
		}),
	}
}

// parties loads the task's assigner and assignee.
func (o *Orchestrator) parties(ctx context.Context, task *domain.Task) (assigner, assignee domain.Employee, err error) {
	a, err := o.employees.Get(ctx, task.AssignerID)
	if err != nil {
		return assigner, assignee, fmt.Errorf("load assigner %s: %w", task.AssignerID, err)
	}
	b, err := o.employees.Get(ctx, task.AssigneeID)
	if err != nil {
		return assigner, assignee, fmt.Errorf("load assignee %s: %w", task.AssigneeID, err)
	}
	return *a, *b, nil
}
