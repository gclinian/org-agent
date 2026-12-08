package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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

// text sends text and reports whether it was delivered.
func (r *replier) text(ctx context.Context, text string) bool {
	msg := domain.TextMessage(text)
	if !r.tokenUsed && r.ev.ReplyToken != "" {
		msg = msg.WithReplyToken(r.ev.ReplyToken)
	}
	r.tokenUsed = true

	adapter, ok := r.o.channels.Get(r.ev.Channel)
	if !ok {
		r.log.Error("cannot reply: channel adapter not registered")
		return false
	}
	if err := adapter.SendMessage(ctx, r.ev.ExternalUserID, msg); err != nil {
		r.log.Warn("reply failed", slog.Any("error", err))
		return false
	}
	r.log.Debug("reply sent", slog.String("text", text))
	return true
}

// HandleIncoming reacts to one inbound event synchronously. Replies go back
// on the event's channel. It returns an error only for infrastructure
// failures worth a redelivery, and when ctx ended before the event was dealt
// with (shutdown, the per-event time-out): then nothing is answered, so the
// event can be processed again. Everything the user did wrong is answered in
// the chat instead.
//
// HandleIncoming itself does not de-duplicate: called twice for one event,
// it answers twice (a second acknowledgement, or "already approved" for a
// repeated click) and stores the exchange in the supervisor's conversation
// history twice, although tasks are created with a per-event key and card
// actions are compare-and-swap, so nothing is dispatched or executed twice.
// Queued events go through onIncoming, which hands an event to one worker at
// a time and never again once it is processed.
func (o *Orchestrator) HandleIncoming(ctx context.Context, ev domain.IncomingEvent) error {
	ev = ev.Sanitized()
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
		return o.answerEmptyText(ctx, r, sender)
	}
	handled, pending, err := o.takeFeedback(ctx, r, sender, ev, text)
	if err != nil || handled {
		return err
	}
	if sender.CanDispatch() {
		redrafting, err := o.repeatedFeedback(ctx, sender, text)
		if err != nil {
			return err
		}
		if redrafting != nil {
			// The same text was just taken as feedback: this is that message
			// again (a repeat of the event), not a new instruction.
			r.text(ctx, msgRedraftInProgress(*redrafting))
			return nil
		}
		handled, err := o.noteDuringRedraft(ctx, r, sender, text, pending)
		if err != nil || handled {
			return err
		}
		return o.dispatch(ctx, r, sender, ev, text, pending)
	}
	return o.guide(ctx, r, sender)
}

// noteDuringRedraft answers a dispatcher who has a task of their own being
// redrafted and whose text names none of their subordinates: the text most
// likely belongs to that redraft (a follow-up note), so it is neither
// planned nor dispatched, and they are told it is not added to the running
// redraft. Asking the supervisor agent would only produce a "who should do
// it?" question, whose answer would turn the note into somebody's task. It
// reports whether it answered.
func (o *Orchestrator) noteDuringRedraft(ctx context.Context, r *replier, sender domain.Employee, text string,
	pending *domain.Task) (bool, error) {
	redrafting, err := o.redraftingTasks(ctx, sender.ID)
	if err != nil || len(redrafting) == 0 {
		return false, err
	}
	named, err := o.namesSubordinate(ctx, sender, text)
	if err != nil || named {
		return false, err
	}
	r.log.Info("text during a redraft names nobody on the team; not planned", slog.String("task_id", redrafting[0].ID))
	reply := msgRedraftInProgress(redrafting[0])
	if pending != nil {
		reply += "\n\n" + msgFeedbackStillPending(*pending)
	}
	r.text(ctx, reply)
	return true, nil
}

// answerEmptyText answers a text message without content: a LINE fill-in
// such as 「修改意見：」 sent as it is. Whoever owes feedback is asked for it
// again; everybody else is told that nothing waits for their feedback.
func (o *Orchestrator) answerEmptyText(ctx context.Context, r *replier, sender domain.Employee) error {
	task, err := o.tasks.LatestAwaitingFeedback(ctx, sender.ID)
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return o.answerNoFeedbackAwaited(ctx, r, sender)
	case err != nil:
		return fmt.Errorf("find task awaiting feedback from %s: %w", sender.ID, err)
	}
	r.text(ctx, msgFeedbackEmpty(*task))
	return nil
}

// takeFeedback treats text as the revision feedback of the sender's task in
// REVISION_REQUESTED, if there is one, and reports whether it consumed text.
// The rules, in this order:
//
//  1. Text the channel marks as typed through its feedback affordance
//     (ev.ExplicitFeedback) is feedback, however late it comes.
//  2. For a sender who cannot dispatch work, text is always feedback.
//  3. For a dispatcher within Config.FeedbackWindow of the rejection, text
//     that names one of their subordinates is a new instruction; any other
//     text is feedback.
//  4. For a dispatcher after the window, text is a new instruction.
//
// When text is taken as a new instruction the task keeps waiting and is
// returned as pending, so the answer can remind the sender of it.
//
// Text that would be feedback but is only thanks or an acknowledgement
// (domain.IsCourtesy: 「好的」 typed after the reject prompt) is not taken:
// the task keeps waiting and the sender is asked for the change again.
//
// Text marked as explicit feedback while none of the sender's tasks waits
// for feedback (typed in the box an outdated card's reject button opened)
// is never taken as an instruction: the sender is told that nothing waits
// for their feedback (answerNoFeedbackAwaited).
//
// When another of the sender's tasks still waits for feedback after this
// one took the text, the acknowledgement says so: their next message will
// be taken as that task's feedback.
func (o *Orchestrator) takeFeedback(ctx context.Context, r *replier, sender domain.Employee, ev domain.IncomingEvent,
	text string) (handled bool, pending *domain.Task, err error) {
	task, err := o.tasks.LatestAwaitingFeedback(ctx, sender.ID)
	if errors.Is(err, ports.ErrNotFound) {
		if ev.ExplicitFeedback {
			return true, nil, o.answerNoFeedbackAwaited(ctx, r, sender)
		}
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("find task awaiting feedback from %s: %w", sender.ID, err)
	}
	if !ev.ExplicitFeedback && sender.CanDispatch() {
		if o.clock.Now().Sub(task.UpdatedAt) > o.cfg.FeedbackWindow {
			r.log.Info("feedback window passed; treating text as a new instruction",
				slog.String("task_id", task.ID), slog.Time("rejected_at", task.UpdatedAt))
			return false, task, nil
		}
		named, err := o.namesSubordinate(ctx, sender, text)
		if err != nil {
			return false, nil, err
		}
		if named {
			r.log.Info("text names a subordinate; treating it as a new instruction", slog.String("task_id", task.ID))
			return false, task, nil
		}
	}
	if domain.IsCourtesy(text) {
		// The answer asks the sender to type the change. For a sender who can
		// also dispatch that only holds within the feedback window, so the
		// window is restarted, as a second reject click does.
		if sender.CanDispatch() {
			_, err := o.transition(ctx, ports.TaskTransition{
				TaskID:         task.ID,
				From:           []domain.TaskStatus{domain.StatusRevisionRequested},
				To:             domain.StatusRevisionRequested,
				ExpectRevision: intPtr(task.Revision),
			})
			if errors.Is(err, ports.ErrConflict) {
				r.log.Info("task stopped awaiting feedback meanwhile; treating text normally", slog.String("task_id", task.ID))
				return false, nil, nil
			}
			if err != nil {
				return false, nil, err
			}
		}
		r.log.Info("courtesy while feedback is awaited; asking for the change again", slog.String("task_id", task.ID))
		r.text(ctx, msgFeedbackStillWanted(*task))
		return true, nil, nil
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
			Type:  domain.TaskEventFeedbackReceived,
			Actor: sender.ID,
			Payload: jsonPayload(map[string]any{
				"revision": task.Revision, "source": "text", "explicit": ev.ExplicitFeedback,
			}),
		},
	})
	if errors.Is(err, ports.ErrConflict) {
		r.log.Info("task stopped awaiting feedback meanwhile; treating text normally", slog.String("task_id", task.ID))
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	r.log.Info("feedback received", slog.String("task_id", task.ID))
	r.text(ctx, o.redraftingReply(ctx, r.log, sender, *updated))
	o.nudge(ctx, task.ID)
	return true, nil, nil
}

// redraftingReply acknowledges feedback taken for task. When another of
// the sender's tasks still waits for feedback, it adds that their next
// message goes to that task, or, when it would not (nextTextIsFeedback),
// how to give that feedback. A failing lookup only costs the addition.
func (o *Orchestrator) redraftingReply(ctx context.Context, log *slog.Logger, sender domain.Employee, task domain.Task) string {
	next, err := o.tasks.LatestAwaitingFeedback(ctx, sender.ID)
	switch {
	case errors.Is(err, ports.ErrNotFound):
	case err != nil:
		log.Warn("cannot look up other tasks awaiting feedback", slog.Any("error", err))
	case next.ID != task.ID && !o.nextTextIsFeedback(sender, *next):
		return msgRedrafting(task) + "\n\n" + msgFeedbackStillPending(*next)
	case next.ID != task.ID:
		return msgRedraftingWithNext(task, *next)
	}
	return msgRedrafting(task)
}

// nextTextIsFeedback reports whether takeFeedback would take the sender's
// next text (not marked as explicit feedback) as the feedback of waiting, a
// task in REVISION_REQUESTED: always for a sender who cannot dispatch, and
// for a dispatcher only within Config.FeedbackWindow of its rejection.
func (o *Orchestrator) nextTextIsFeedback(sender domain.Employee, waiting domain.Task) bool {
	return !sender.CanDispatch() || o.clock.Now().Sub(waiting.UpdatedAt) <= o.cfg.FeedbackWindow
}

// answerNoFeedbackAwaited answers feedback (explicit, or the empty fill-in)
// from a sender none of whose tasks waits for feedback: the text goes
// nowhere. It names the sender's task being redrafted, or else the cards
// still waiting for their approval.
func (o *Orchestrator) answerNoFeedbackAwaited(ctx context.Context, r *replier, sender domain.Employee) error {
	redrafting, err := o.redraftingTasks(ctx, sender.ID)
	if err != nil {
		return err
	}
	if len(redrafting) > 0 {
		r.text(ctx, msgRedraftInProgress(redrafting[0]))
		return nil
	}
	waiting, err := o.waitingApproval(ctx, sender.ID)
	if err != nil {
		return err
	}
	r.text(ctx, msgNoFeedbackAwaited(waiting))
	return nil
}

// waitingApproval returns the assignee's tasks whose cards wait for their
// approval, newest first (at most five).
func (o *Orchestrator) waitingApproval(ctx context.Context, assigneeID string) ([]domain.Task, error) {
	waiting, err := o.tasks.List(ctx, ports.TaskFilter{
		AssigneeID: assigneeID,
		Statuses:   []domain.TaskStatus{domain.StatusWaitingApproval},
		Limit:      5,
	})
	if err != nil {
		return nil, fmt.Errorf("list tasks waiting for %s: %w", assigneeID, err)
	}
	return waiting, nil
}

// namesSubordinate reports whether text mentions one of the sender's
// subordinates by name or alias: a dispatcher writing about a member of
// their team is giving an instruction, not revision feedback.
func (o *Orchestrator) namesSubordinate(ctx context.Context, sender domain.Employee, text string) (bool, error) {
	team, err := o.employees.ListSubordinates(ctx, sender.ID)
	if err != nil {
		return false, fmt.Errorf("list team of %s: %w", sender.ID, err)
	}
	return slices.ContainsFunc(team, func(e domain.Employee) bool { return e.MatchesName(text) }), nil
}

// redraftStatuses are the statuses of a task whose agent is (or will soon
// be) redrafting; with Revision > 0 they mean a redraft, not a first draft.
var redraftStatuses = []domain.TaskStatus{domain.StatusRevising, domain.StatusInProgress}

// redraftingTasks returns the assignee's tasks that are being redrafted,
// newest first.
func (o *Orchestrator) redraftingTasks(ctx context.Context, assigneeID string) ([]domain.Task, error) {
	tasks, err := o.tasks.List(ctx, ports.TaskFilter{AssigneeID: assigneeID, Statuses: redraftStatuses, Limit: 5})
	if err != nil {
		return nil, fmt.Errorf("list tasks being redrafted for %s: %w", assigneeID, err)
	}
	out := tasks[:0]
	for _, t := range tasks {
		if t.Revision > 0 {
			out = append(out, t)
		}
	}
	return out, nil
}

// repeatedFeedback returns the sender's task that is being redrafted on
// exactly text, which they gave as feedback within Config.FeedbackWindow, if
// any. A redraft the service started itself (system feedback) never
// matches: the sender did not type it.
func (o *Orchestrator) repeatedFeedback(ctx context.Context, sender domain.Employee, text string) (*domain.Task, error) {
	tasks, err := o.redraftingTasks(ctx, sender.ID)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		fb, ok := t.LatestFeedback()
		if ok && !fb.FromSystem() && fb.Text == text && o.clock.Now().Sub(fb.At) <= o.cfg.FeedbackWindow {
			return &t, nil
		}
	}
	return nil, nil
}

// dispatch lets the supervisor agent turn text into tasks and acknowledges
// them in one message. A task's OriginalRequest is what the supervisor
// actually asked for (resolvedRequest): when text answers the agent's
// clarifying question, that is the request the question was about plus the
// answer. pending is the sender's own task still waiting for
// their feedback, if any; the answer reminds them of it. When nothing was
// dispatched and one of the sender's own tasks is being redrafted, the text
// may well have been meant for that redraft (a follow-up note), so the
// answer also says that it is not added to it.
func (o *Orchestrator) dispatch(ctx context.Context, r *replier, sender domain.Employee, ev domain.IncomingEvent, text string,
	pending *domain.Task) error {
	team, err := o.employees.ListSubordinates(ctx, sender.ID)
	if err != nil {
		return fmt.Errorf("list team of %s: %w", sender.ID, err)
	}
	recent, err := o.tasks.List(ctx, ports.TaskFilter{AssignerID: sender.ID, Limit: o.cfg.RecentTasks})
	if err != nil {
		return fmt.Errorf("list recent tasks of %s: %w", sender.ID, err)
	}
	history := o.loadHistory(ctx, r.log, sender.ID)
	plan, err := o.supervisor.Plan(ctx, ports.SupervisorInput{
		Sender: sender, Team: team, Text: text, History: history,
		RecentTasks: recent, Now: o.clock.Now(),
	})
	if err != nil {
		if ctx.Err() != nil {
			// Interrupted, not failed: answer nothing and let the event be
			// processed again.
			return fmt.Errorf("plan event %s: %w", ev.ID, err)
		}
		r.log.Error("supervisor agent failed to plan", slog.Any("error", err))
		r.text(ctx, msgPlanFailed)
		return nil
	}
	if plan == nil {
		plan = &ports.SupervisorPlan{}
	}

	request := resolvedRequest(history, text)
	var (
		created     []dispatched
		unreachable []domain.Employee
		perAssignee = map[string]int{}
	)
	for _, d := range plan.Dispatches {
		assignee, ok := findEmployee(team, d.AssigneeID)
		if !ok {
			r.log.Warn("supervisor agent picked someone outside the team; dispatch skipped",
				slog.String("assignee_id", d.AssigneeID))
			continue
		}
		reachable, err := o.reachable(ctx, ev.Channel, assignee)
		if err != nil {
			return err
		}
		if !reachable {
			r.log.Warn("assignee has no reachable chat account; dispatch skipped",
				slog.String("assignee_id", assignee.ID))
			if !slices.ContainsFunc(unreachable, func(e domain.Employee) bool { return e.ID == assignee.ID }) {
				unreachable = append(unreachable, assignee)
			}
			continue
		}
		k := perAssignee[assignee.ID]
		perAssignee[assignee.ID]++
		task, err := o.createTask(ctx, sender, assignee, d, ev, request, k)
		if err != nil {
			return err
		}
		created = append(created, dispatched{task: task, assignee: assignee})
	}

	reply := dispatchReply(created, unreachable, plan.Reply)
	if pending != nil {
		reply += "\n\n" + msgFeedbackStillPending(*pending)
	}
	if len(created) == 0 {
		// The plan is already made; a failing lookup only costs the note.
		redrafting, err := o.redraftingTasks(ctx, sender.ID)
		if err != nil {
			r.log.Warn("cannot look up tasks being redrafted", slog.Any("error", err))
		}
		if len(redrafting) > 0 {
			reply += "\n\n" + msgRedraftInProgress(redrafting[0])
		}
	}
	delivered := r.text(ctx, reply)
	o.storeTurns(ctx, r.log, sender.ID, text, reply, delivered)
	return nil
}

// dispatchReply is the answer to a supervisor's message: the
// acknowledgement of the created tasks, why some could not be dispatched,
// and the agent's own reply.
func dispatchReply(created []dispatched, unreachable []domain.Employee, agentReply string) string {
	agentReply = strings.TrimSpace(agentReply)
	switch {
	case len(created) > 0:
		return msgDispatchAck(created, unreachable, agentReply)
	case len(unreachable) > 0:
		return joinParagraphs(msgUnreachableAssignees(unreachable), agentReply)
	default:
		return cmp.Or(agentReply, msgNothingToDispatch)
	}
}

// reachable reports whether some registered channel reaches emp. Only
// ErrNoRoute means "no"; any other error is returned.
func (o *Orchestrator) reachable(ctx context.Context, preferred domain.ChannelType, emp domain.Employee) (bool, error) {
	_, _, err := o.route(ctx, preferred, emp)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrNoRoute):
		return false, nil
	default:
		return false, err
	}
}

// loadHistory returns the sender's recent exchange with the supervisor
// agent, oldest first. History only improves the answer, so a failure to
// load it is logged and planning goes on without it.
func (o *Orchestrator) loadHistory(ctx context.Context, log *slog.Logger, senderID string) []domain.ChatMessage {
	since := o.clock.Now().Add(-o.cfg.ConversationWindow)
	turns, err := o.convos.RecentTurns(ctx, senderID, since, o.cfg.ConversationTurns)
	if err != nil {
		log.Warn("cannot load conversation history; planning without it", slog.Any("error", err))
		return nil
	}
	history := make([]domain.ChatMessage, 0, len(turns))
	for _, t := range turns {
		history = append(history, domain.ChatMessage{Role: t.Role, Content: t.Content})
	}
	return history
}

// storeTurns appends the supervisor's message and, when it reached them,
// the answer to the conversation history. A failure is logged: the dispatch
// itself already stands.
func (o *Orchestrator) storeTurns(ctx context.Context, log *slog.Logger, senderID, text, reply string, delivered bool) {
	now := o.clock.Now()
	turns := []domain.ConversationTurn{{EmployeeID: senderID, Role: domain.ChatRoleUser, Content: text, At: now}}
	if delivered {
		turns = append(turns, domain.ConversationTurn{EmployeeID: senderID, Role: domain.ChatRoleAssistant, Content: reply, At: now})
	}
	if err := o.convos.AppendTurns(ctx, turns...); err != nil {
		log.Warn("cannot store conversation turns", slog.Any("error", err))
	}
}

// dispatched is one task created from a supervisor message.
type dispatched struct {
	task     domain.Task
	assignee domain.Employee
}

// dedupKey identifies the k-th task (from 0) a supervisor message gives one
// assignee. Keying by assignee rather than by position in the plan maps a
// re-planned redelivery, whose dispatches may come in another order, onto
// the tasks created the first time.
func dedupKey(ev domain.IncomingEvent, assigneeID string, k int) string {
	return fmt.Sprintf("%s:%s:%s:%d", ev.Channel, ev.ID, assigneeID, k)
}

// resolvedRequest is the supervisor's request that text completes. When
// the stored conversation ends in the agent asking a question (a line
// ending in ？ or ?), text is the answer: the request is the user turn the
// questions started from, followed by every answer, e.g.
// 「幫我叫阿德查一下大安科技上季的報價（補充：小明）」 (several answers are
// joined with 「；」). Otherwise text is the request itself.
func resolvedRequest(history []domain.ChatMessage, text string) string {
	answers := []string{text}
	i := len(history) - 1
	for i >= 1 && history[i].Role == domain.ChatRoleAssistant && asksQuestion(history[i].Content) &&
		history[i-1].Role == domain.ChatRoleUser {
		turn := strings.TrimSpace(history[i-1].Content)
		if i >= 2 && history[i-2].Role == domain.ChatRoleAssistant && asksQuestion(history[i-2].Content) {
			answers = append([]string{turn}, answers...) // an earlier answer
			i -= 2
			continue
		}
		return fmt.Sprintf("%s（補充：%s）", turn, strings.Join(answers, "；"))
	}
	return text
}

// asksQuestion reports whether an answer of the agent asks something: one
// of its lines ends in a question mark.
func asksQuestion(reply string) bool {
	for line := range strings.Lines(reply) {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, "？") || strings.HasSuffix(line, "?") {
			return true
		}
	}
	return false
}

// createTask stores one dispatched task (idempotently, by DedupKey) and
// queues it. request becomes its OriginalRequest. On a redelivered event it
// returns the task created the first time, as stored.
func (o *Orchestrator) createTask(ctx context.Context, sender, assignee domain.Employee, d ports.DispatchPlan,
	ev domain.IncomingEvent, request string, k int) (domain.Task, error) {
	now := o.clock.Now()
	task := domain.Task{
		ID:              domain.NewID(),
		Title:           d.Title,
		Instructions:    d.Instructions,
		OriginalRequest: request,
		AssignerID:      sender.ID,
		AssigneeID:      assignee.ID,
		SourceChannel:   ev.Channel,
		Status:          domain.StatusDispatched,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if ev.ID != "" {
		task.DedupKey = dedupKey(ev, assignee.ID, k)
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

// guide answers someone who cannot dispatch and owes no feedback. While
// one of their tasks is being redrafted the text is not taken anywhere, and
// they are told so instead of being told nothing needs their feedback.
func (o *Orchestrator) guide(ctx context.Context, r *replier, sender domain.Employee) error {
	redrafting, err := o.redraftingTasks(ctx, sender.ID)
	if err != nil {
		return err
	}
	if len(redrafting) > 0 {
		r.text(ctx, msgRedraftInProgress(redrafting[0]))
		return nil
	}
	waiting, err := o.waitingApproval(ctx, sender.ID)
	if err != nil {
		return err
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
