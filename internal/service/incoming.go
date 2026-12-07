package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// replier answers one inbound event on its own channel. The first reply
// uses the event's reply token, later ones do not. A failed reply is logged,
// never returned: the event itself was handled. It is not safe for
// concurrent use; each HandleIncoming call owns one.
type replier struct {
	o         *Orchestrator
	ev        domain.IncomingEvent
	log       *slog.Logger
	tokenUsed bool
}

func (o *Orchestrator) newReplier(ev domain.IncomingEvent, log *slog.Logger) *replier {
	return &replier{o: o, ev: ev, log: log}
}

func (r *replier) text(ctx context.Context, text string) {
	msg := domain.TextMessage(text)
	if !r.tokenUsed && r.ev.ReplyToken != "" {
		msg = msg.WithReplyToken(r.ev.ReplyToken)
	}
	r.tokenUsed = true

	adapter, ok := r.o.channels.Get(r.ev.Channel)
	if !ok {
		r.log.Error("cannot reply: channel adapter not registered")
		return
	}
	if err := adapter.SendMessage(ctx, r.ev.ExternalUserID, msg); err != nil {
		r.log.Warn("reply failed", slog.Any("error", err))
		return
	}
	r.log.Debug("reply sent", slog.String("text", text))
}

// HandleIncoming reacts to one inbound event synchronously. Replies go back
// on the event's channel. It returns an error only for infrastructure
// failures worth a redelivery; everything the user did wrong is answered in
// the chat instead.
func (o *Orchestrator) HandleIncoming(ctx context.Context, ev domain.IncomingEvent) error {
	log := o.log.With(
		slog.String("channel", ev.Channel.String()),
		slog.String("event_id", ev.ID),
		slog.String("kind", string(ev.Kind)),
	)
	r := o.newReplier(ev, log)

	sender, err := o.employees.FindByIdentity(ctx, ev.Channel, ev.ExternalUserID)
	if errors.Is(err, ports.ErrNotFound) {
		log.Info("event from an unbound account")
		r.text(ctx, msgUnboundAccount(ev.Channel, ev.ExternalUserID))
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve sender of event %s: %w", ev.ID, err)
	}
	log = log.With(slog.String("employee_id", sender.ID))
	r.log = log

	switch ev.Kind {
	case domain.EventFollow:
		r.text(ctx, msgWelcome(*sender))
		return nil
	case domain.EventAction:
		if ev.Action == nil {
			log.Warn("action event without an action")
			r.text(ctx, msgUnsupportedDefault)
			return nil
		}
		return o.handleAction(ctx, r, *sender, *ev.Action)
	case domain.EventText:
		return o.handleText(ctx, r, *sender, ev)
	case domain.EventUnsupported:
		r.text(ctx, cmp.Or(ev.Notice, msgUnsupportedDefault))
		return nil
	default:
		log.Warn("unknown event kind")
		r.text(ctx, msgUnsupportedDefault)
		return nil
	}
}

// handleText applies, in order: feedback for a task awaiting it, a dispatch
// request from a supervisor, and guidance for everybody else.
func (o *Orchestrator) handleText(ctx context.Context, r *replier, sender domain.Employee, ev domain.IncomingEvent) error {
	text := strings.TrimSpace(ev.Text)
	if text == "" {
		r.text(ctx, msgUnsupportedDefault)
		return nil
	}
	handled, err := o.takeFeedback(ctx, r, sender, text)
	if err != nil || handled {
		return err
	}
	if sender.CanDispatch() {
		return o.dispatch(ctx, r, sender, ev, text)
	}
	return o.guide(ctx, r, sender)
}

// takeFeedback treats text as the revision feedback of the sender's task in
// REVISION_REQUESTED, if there is one. It reports whether it consumed text.
func (o *Orchestrator) takeFeedback(ctx context.Context, r *replier, sender domain.Employee, text string) (bool, error) {
	task, err := o.tasks.LatestAwaitingFeedback(ctx, sender.ID)
	if errors.Is(err, ports.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find task awaiting feedback from %s: %w", sender.ID, err)
	}
	updated, err := o.transition(ctx, ports.TaskTransition{
		TaskID: task.ID,
		From:   []domain.TaskStatus{domain.StatusRevisionRequested},
		To:     domain.StatusRevising,
		Patch: ports.TaskPatch{
			AppendFeedback: &domain.Feedback{Revision: task.Revision, Text: text, At: o.clock.Now()},
			ResetAttempt:   true,
		},
		Event: &domain.TaskEvent{
			Type:    domain.TaskEventFeedbackReceived,
			Actor:   sender.ID,
			Payload: jsonPayload(map[string]any{"revision": task.Revision, "source": "text"}),
		},
	})
	if errors.Is(err, ports.ErrConflict) {
		r.log.Info("task stopped awaiting feedback meanwhile; treating text normally", slog.String("task_id", task.ID))
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r.log.Info("feedback received", slog.String("task_id", task.ID))
	r.text(ctx, msgRedrafting(*updated))
	o.nudge(ctx, task.ID)
	return true, nil
}

// dispatch lets the supervisor agent turn text into tasks and acknowledges
// them in one message.
func (o *Orchestrator) dispatch(ctx context.Context, r *replier, sender domain.Employee, ev domain.IncomingEvent, text string) error {
	team, err := o.employees.ListSubordinates(ctx, sender.ID)
	if err != nil {
		return fmt.Errorf("list team of %s: %w", sender.ID, err)
	}
	recent, err := o.tasks.List(ctx, ports.TaskFilter{AssignerID: sender.ID, Limit: o.cfg.RecentTasks})
	if err != nil {
		return fmt.Errorf("list recent tasks of %s: %w", sender.ID, err)
	}
	plan, err := o.supervisor.Plan(ctx, ports.SupervisorInput{
		Sender: sender, Team: team, Text: text, RecentTasks: recent, Now: o.clock.Now(),
	})
	if err != nil {
		r.log.Error("supervisor agent failed to plan", slog.Any("error", err))
		r.text(ctx, msgPlanFailed)
		return nil
	}
	if plan == nil {
		plan = &ports.SupervisorPlan{}
	}

	var created []dispatched
	for i, d := range plan.Dispatches {
		assignee, ok := findEmployee(team, d.AssigneeID)
		if !ok {
			r.log.Warn("supervisor agent picked someone outside the team; dispatch skipped",
				slog.String("assignee_id", d.AssigneeID))
			continue
		}
		task, err := o.createTask(ctx, sender, assignee, d, ev, text, i)
		if err != nil {
			return err
		}
		created = append(created, dispatched{task: task, assignee: assignee})
	}

	if len(created) == 0 {
		r.text(ctx, cmp.Or(strings.TrimSpace(plan.Reply), msgNothingToDispatch))
		return nil
	}
	r.text(ctx, msgDispatchAck(created, plan.Reply))
	return nil
}

// dispatched is one task created from a supervisor message.
type dispatched struct {
	task     domain.Task
	assignee domain.Employee
}

// createTask stores one dispatched task (idempotently, by DedupKey) and
// queues it. On a redelivered event it returns the task created the first
// time.
func (o *Orchestrator) createTask(ctx context.Context, sender, assignee domain.Employee, d ports.DispatchPlan,
	ev domain.IncomingEvent, text string, index int) (domain.Task, error) {
	now := o.clock.Now()
	task := domain.Task{
		ID:              domain.NewID(),
		Title:           d.Title,
		Instructions:    d.Instructions,
		OriginalRequest: text,
		AssignerID:      sender.ID,
		AssigneeID:      assignee.ID,
		SourceChannel:   ev.Channel,
		Status:          domain.StatusDispatched,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if ev.ID != "" {
		task.DedupKey = fmt.Sprintf("%s:%s:%d", ev.Channel, ev.ID, index)
	}
	created, err := o.tasks.Create(ctx, &task)
	if err != nil {
		return domain.Task{}, fmt.Errorf("create task for %s: %w", assignee.ID, err)
	}
	log := o.log.With(slog.String("task_id", task.ID), slog.String("employee_id", assignee.ID))
	if created {
		err := o.recordEvent(ctx, domain.TaskEvent{
			TaskID: task.ID,
			Type:   domain.TaskEventCreated,
			To:     domain.StatusDispatched,
			Actor:  sender.ID,
			Payload: jsonPayload(map[string]any{
				"title": task.Title, "assignee_id": assignee.ID, "channel": ev.Channel,
			}),
		})
		if err != nil {
			return domain.Task{}, err
		}
		log.Info("task dispatched")
	} else {
		log.Info("task already existed for this event", slog.String("dedup_key", task.DedupKey))
	}
	o.nudge(ctx, task.ID)
	return task, nil
}

// guide answers someone who cannot dispatch and owes no feedback.
func (o *Orchestrator) guide(ctx context.Context, r *replier, sender domain.Employee) error {
	waiting, err := o.tasks.List(ctx, ports.TaskFilter{
		AssigneeID: sender.ID,
		Statuses:   []domain.TaskStatus{domain.StatusWaitingApproval},
		Limit:      5,
	})
	if err != nil {
		return fmt.Errorf("list tasks waiting for %s: %w", sender.ID, err)
	}
	r.text(ctx, msgStaffGuidance(waiting))
	return nil
}

func findEmployee(list []domain.Employee, id string) (domain.Employee, bool) {
	for _, e := range list {
		if e.ID == id {
			return e, true
		}
	}
	return domain.Employee{}, false
}
