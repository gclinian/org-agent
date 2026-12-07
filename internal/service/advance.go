package service

import (
	"cmp"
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
	updated, err := o.storeDraft(ctx, log, task, out)
	if err != nil || updated == nil {
		return err
	}
	log.Info("draft submitted", slog.Int("revision", updated.Revision))
	return o.deliverCard(ctx, updated)
}

// storeDraft records the draft's tool calls and moves the task to
// WAITING_APPROVAL with the draft as its next revision. It returns nil
// (and no error) when the lease was lost meanwhile.
//
// It runs detached from ctx: the draft is finished and already paid for, so
// neither a handler deadline nor a shutdown that arrives now should throw it
// away. The attempt fence (ExpectAttempt) still rejects it if another worker
// took the task over.
func (o *Orchestrator) storeDraft(ctx context.Context, log *slog.Logger, task *domain.Task, out *ports.DraftOutput) (*domain.Task, error) {
	sctx, cancel := detached(ctx)
	defer cancel()
	for _, tr := range out.Trace {
		err := o.recordEvent(sctx, domain.TaskEvent{
			TaskID: task.ID, Type: domain.TaskEventToolCalled, Actor: domain.ActorAgent, Payload: jsonPayload(tr),
		})
		if err != nil {
			// The audit trail of read-only lookups is not worth losing the
			// draft over: report it loudly and carry on.
			log.Error("cannot record tool call", slog.String("tool", tr.Name), slog.Any("error", err))
		}
	}

	draft := out.Draft
	updated, err := o.transition(sctx, ports.TaskTransition{
		TaskID:        task.ID,
		From:          []domain.TaskStatus{domain.StatusInProgress},
		To:            domain.StatusWaitingApproval,
		ExpectAttempt: intPtr(task.Attempt),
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
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// runDraft calls the employee agent, bounded by draftTimeout(Lease): past
// the lease another worker may take the task over and this run would be
// wasted, and the margin left keeps time inside the lease to store the
// draft and deliver its card.
func (o *Orchestrator) runDraft(ctx context.Context, task *domain.Task) (*ports.DraftOutput, error) {
	assigner, assignee, err := o.parties(ctx, task)
	if err != nil {
		return nil, err
	}
	draftCtx, cancel := context.WithTimeout(ctx, draftTimeout(o.cfg.Lease))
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
//
// The bookkeeping runs detached from ctx, because the most common reason a
// draft stops is that ctx ended (shutdown, handler time-out): the lease must
// still be released at once, not left to expire. The interrupted attempt
// stays counted all the same: the attempt number is the fencing token of
// the lease, and handing the same number out twice would let a stale worker
// pass the ExpectAttempt check.
func (o *Orchestrator) draftFailed(ctx context.Context, log *slog.Logger, task *domain.Task, cause error) error {
	ctx, cancel := detached(ctx)
	defer cancel()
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
	return o.closeFailed(ctx, ports.TaskTransition{
		TaskID:        task.ID,
		From:          []domain.TaskStatus{from},
		To:            domain.StatusFailed,
		ExpectAttempt: intPtr(attempt),
		Patch:         ports.TaskPatch{FailureReason: strPtr(reason)},
		Event:         statusEvent(domain.ActorSystem, map[string]any{"reason": reason, "attempt": attempt}),
	})
}

// closeFailed applies tr, a transition to FAILED, and sends the closing
// notifications. A conflict means another worker moved the task on.
func (o *Orchestrator) closeFailed(ctx context.Context, tr ports.TaskTransition) error {
	failed, err := o.transition(ctx, tr)
	if errors.Is(err, ports.ErrConflict) {
		o.log.Info("task moved on before it could be failed", slog.String("task_id", tr.TaskID))
		return nil
	}
	if err != nil {
		return err
	}
	o.log.Warn("task failed", slog.String("task_id", failed.ID), slog.String("reason", failed.FailureReason))
	return o.notifyClosure(ctx, failed)
}

// ---- execution -------------------------------------------------------------

// execute runs the approved draft's planned actions and completes the task.
// Every action carries an idempotency key derived from the task, revision
// and position, so re-running after a crash or a partial failure never
// repeats a side effect.
//
// An action that rejects its arguments (*ports.ToolArgumentError: the slot
// is taken or already past, say) will never succeed as written, so no
// retries are spent on it: when it is the first action, nothing of the
// approval has happened yet and the agent redrafts; otherwise the task
// FAILS, saying what was done and what was not.
func (o *Orchestrator) execute(ctx context.Context, task *domain.Task) error {
	log := o.log.With(slog.String("task_id", task.ID), slog.Int("attempt", task.Attempt))
	results, err := o.runActions(ctx, task)
	if err != nil {
		var (
			argErr *ports.ToolArgumentError
			actErr *actionError
		)
		if errors.As(err, &argErr) && errors.As(err, &actErr) {
			if actErr.index == 0 {
				return o.redraftRejectedAction(ctx, log, task, argErr)
			}
			return o.failRejectedAction(ctx, log, task, results, actErr, argErr)
		}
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

// actionError is the failure of one planned action, with its position.
type actionError struct {
	index int
	tool  string
	err   error
}

func (e *actionError) Error() string {
	return fmt.Sprintf("action %d (%s): %v", e.index, e.tool, e.err)
}

func (e *actionError) Unwrap() error { return e.err }

// runActions executes the planned actions in order. On failure it returns
// the results of the actions that ran before it and an *actionError.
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
			return results, &actionError{index: i, tool: action.Tool, err: err}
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

// redraftRejectedAction sends an approved task back to its agent because
// its first action cannot run as planned: APPROVED -> REVISING with the
// tool's explanation as system feedback (domain.FeedbackFromSystem, never
// presented as the assignee's opinion), so the normal loop produces a new
// card. The assignee is told in the chat.
func (o *Orchestrator) redraftRejectedAction(ctx context.Context, log *slog.Logger, task *domain.Task, argErr *ports.ToolArgumentError) error {
	log.Warn("approved action rejected its arguments; redrafting", slog.String("tool", argErr.Tool),
		slog.String("problem", argErr.Message))
	updated, err := o.transition(ctx, ports.TaskTransition{
		TaskID:         task.ID,
		From:           []domain.TaskStatus{domain.StatusApproved},
		To:             domain.StatusRevising,
		ExpectRevision: intPtr(task.Revision),
		ExpectAttempt:  intPtr(task.Attempt),
		Patch: ports.TaskPatch{
			AppendFeedback: &domain.Feedback{
				Revision: task.Revision, Text: msgActionRejectedFeedback(argErr.Message), At: o.clock.Now(),
				Source: domain.FeedbackFromSystem,
			},
			ResetAttempt: true,
		},
		Event: statusEvent(domain.ActorSystem, map[string]any{
			"reason": "action_rejected", "revision": task.Revision, "tool": argErr.Tool, "problem": argErr.Message,
		}),
	})
	if errors.Is(err, ports.ErrConflict) {
		log.Info("another worker moved the task on meanwhile")
		return nil
	}
	if err != nil {
		return err
	}
	assignee, err := o.employees.Get(ctx, task.AssigneeID)
	if err == nil {
		_, err = o.sendTo(ctx, updated, *assignee, domain.TextMessage(msgActionRejected(*updated, argErr.Message)))
	}
	if err != nil {
		// The new card explains the change too; this notice is a courtesy.
		log.Warn("cannot tell the assignee about the redraft", slog.Any("error", err))
	}
	o.nudge(ctx, task.ID)
	return nil
}

// failRejectedAction FAILS an approved task whose later action cannot run
// as planned after earlier ones already did: redrafting would repeat them.
// The executed results are kept so the report lists them.
func (o *Orchestrator) failRejectedAction(ctx context.Context, log *slog.Logger, task *domain.Task, results []domain.ActionResult,
	actErr *actionError, argErr *ports.ToolArgumentError) error {
	log.Warn("approved action rejected its arguments after earlier actions ran",
		slog.Int("index", actErr.index), slog.String("tool", actErr.tool), slog.String("problem", argErr.Message))
	done := make([]string, 0, len(results))
	for _, r := range results {
		done = append(done, cmp.Or(r.Summary, r.Tool))
	}
	name := actErr.tool
	if d := task.Draft; d != nil && actErr.index < len(d.PlannedActions) {
		name = cmp.Or(d.PlannedActions[actErr.index].Description, name)
	}
	reason := msgReasonActionRejected(done, name, argErr.Message)
	return o.closeFailed(ctx, ports.TaskTransition{
		TaskID:         task.ID,
		From:           []domain.TaskStatus{domain.StatusApproved},
		To:             domain.StatusFailed,
		ExpectRevision: intPtr(task.Revision),
		ExpectAttempt:  intPtr(task.Attempt),
		Patch: ports.TaskPatch{
			FailureReason: strPtr(reason),
			Result:        &domain.TaskResult{Actions: results},
		},
		Event: statusEvent(domain.ActorSystem, map[string]any{
			"reason": "action_rejected", "index": actErr.index, "tool": actErr.tool, "problem": argErr.Message,
		}),
	})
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
