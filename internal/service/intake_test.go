package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- durable intake ------------------------------------------------------------

func (h *harness) accept(ev domain.IncomingEvent) {
	h.t.Helper()
	if err := h.o.Accept(h.ctx, ev); err != nil {
		h.t.Fatalf("Accept: %v", err)
	}
}

// A crash after the webhook was acknowledged but before the event was
// processed: the reconciler recovers it, and the dispatch happens once.
func TestAcceptedEventSurvivesACrash(t *testing.T) {
	h := newHarness(t)
	ev := h.textEvent(boss, demoRequest)
	h.accept(ev)
	h.bus.clearQueue() // the process died with the event queued in memory

	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("within the grace period: n=%d err=%v", n, err)
	}
	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("after the grace period: n=%d err=%v", n, err)
	}
	h.drain()
	if tasks := h.bossTasks(); len(tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(tasks))
	}
	if texts := h.texts(boss); len(texts) != 1 || !strings.Contains(texts[0], "已交辦給王小明的助理處理") {
		t.Fatalf("boss texts = %q", texts)
	}
	if n := len(h.cards(xiaoming)); n != 1 {
		t.Fatalf("cards = %d", n)
	}

	// Processed now: neither the platform's redelivery nor later reconcile
	// passes repeat it.
	h.accept(ev)
	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("after processing: n=%d err=%v", n, err)
	}
	if h.bus.pending() != 0 || len(h.bossTasks()) != 1 || len(h.texts(boss)) != 1 {
		t.Fatal("a processed event was handled again")
	}
}

// A planning call cut off by the end of the handler's context (shutdown,
// time-out) is not "answered" with an apology on a dead context and
// swallowed: the handler fails, the event stays unprocessed and is handed
// out again.
func TestInterruptedPlanningIsRetried(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		cancel()
		return nil, context.Canceled
	})
	h.accept(h.textEvent(boss, demoRequest))
	msg, handler, ok := h.bus.pop()
	if !ok {
		t.Fatal("nothing queued")
	}
	if err := handler(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("handler error = %v, want context.Canceled", err)
	}
	if n := len(h.mock.Messages(boss)); n != 0 {
		t.Fatalf("boss got %d messages from an interrupted run", n)
	}

	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming))
	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
	h.drain()
	if len(h.bossTasks()) != 1 || len(h.texts(boss)) != 1 {
		t.Fatalf("tasks %d boss texts %q", len(h.bossTasks()), h.texts(boss))
	}
}

// A planning failure with a live context is answered and counts as
// processed.
func TestPlanningFailureIsAnsweredAndProcessed(t *testing.T) {
	h := newHarness(t)
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) { return nil, errTest })
	h.accept(h.textEvent(boss, demoRequest))
	h.drain()
	if got := h.lastText(boss); got != msgPlanFailed {
		t.Fatalf("reply = %q", got)
	}
	h.clock.Advance(DefaultIncomingGrace)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
}

func TestIncomingEventIsAbandonedAfterMaxDeliveries(t *testing.T) {
	h := newHarnessWith(t, Config{MaxIncomingDeliveries: 2, IncomingGrace: time.Minute})
	h.accept(h.textEvent(boss, demoRequest)) // delivery 1
	h.bus.clearQueue()

	h.clock.Advance(time.Minute)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 { // delivery 2
		t.Fatalf("second delivery: n=%d err=%v", n, err)
	}
	h.bus.clearQueue()

	h.clock.Advance(time.Minute)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 { // would be delivery 3
		t.Fatalf("abandoning pass: n=%d err=%v", n, err)
	}
	texts := h.texts(boss)
	if len(texts) != 1 {
		t.Fatalf("boss texts = %q, want one notice", texts)
	}
	mustContain(t, texts[0], "沒有處理成功", "請再傳送一次", "請小明整理大安科技")
	if len(h.bossTasks()) != 0 || h.bus.pending() != 0 {
		t.Fatal("an abandoned event was processed")
	}

	h.clock.Advance(time.Hour)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 0 {
		t.Fatalf("after abandoning: n=%d err=%v", n, err)
	}
	if n := len(h.texts(boss)); n != 1 {
		t.Fatalf("the sender was told %d times", n)
	}
}

func TestAbandonedNoticeWording(t *testing.T) {
	long := strings.Repeat("報", maxQuotedRunes+5)
	got, ok := msgEventAbandoned(domain.IncomingEvent{Kind: domain.EventText, Text: long})
	if !ok || !strings.Contains(got, strings.Repeat("報", maxQuotedRunes)+"…") || strings.Contains(got, long) {
		t.Errorf("long text not shortened: %q", got)
	}
	if got, ok := msgEventAbandoned(domain.IncomingEvent{Kind: domain.EventAction}); !ok || !strings.Contains(got, "審批卡片") {
		t.Errorf("action notice = %q", got)
	}
	if _, ok := msgEventAbandoned(domain.IncomingEvent{Kind: domain.EventFollow}); ok {
		t.Error("a follow event needs no notice")
	}
}

// countingInbox counts Purge calls.
type countingInbox struct {
	ports.EventInbox
	purges int
}

func (c *countingInbox) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	c.purges++
	return c.EventInbox.Purge(ctx, cutoff)
}

func TestPurgeInbox(t *testing.T) {
	h := newHarness(t)
	done := h.textEvent(boss, demoRequest)
	h.accept(done)
	h.drain()
	pending := h.textEvent(xiaoming, "哈囉")
	h.accept(pending)
	h.bus.clearQueue()

	h.clock.Advance(DefaultInboxRetention)
	if n, err := h.o.PurgeInbox(h.ctx); err != nil || n != 0 {
		t.Fatalf("at the retention limit: n=%d err=%v", n, err)
	}
	h.clock.Advance(time.Second)
	if n, err := h.o.PurgeInbox(h.ctx); err != nil || n != 1 {
		t.Fatalf("past the retention: n=%d err=%v", n, err)
	}
	// The unprocessed event was kept and is still recovered.
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: n=%d err=%v", n, err)
	}
}

func TestReconcilerPurgesAboutHourly(t *testing.T) {
	h := newHarness(t)
	inbox := &countingInbox{EventInbox: h.store.Inbox}
	h.o.inbox = inbox

	last := h.o.purgeIfDue(h.ctx, time.Time{})
	if inbox.purges != 1 || !last.Equal(h.clock.Now()) {
		t.Fatalf("first pass: purges %d last %v", inbox.purges, last)
	}
	h.clock.Advance(30 * time.Minute)
	if got := h.o.purgeIfDue(h.ctx, last); inbox.purges != 1 || !got.Equal(last) {
		t.Fatalf("within the hour: purges %d", inbox.purges)
	}
	h.clock.Advance(30 * time.Minute)
	if got := h.o.purgeIfDue(h.ctx, last); inbox.purges != 2 || !got.Equal(h.clock.Now()) {
		t.Fatalf("after an hour: purges %d", inbox.purges)
	}

	// RunReconciler purges on its first pass.
	ctx, cancel := context.WithCancel(h.ctx)
	cancel()
	h.o.RunReconciler(ctx, time.Hour)
	if inbox.purges != 3 {
		t.Fatalf("RunReconciler: purges %d", inbox.purges)
	}
}

// ---- dispatch ----------------------------------------------------------------------

// A redelivered message re-planned in another order maps each assignee to
// the task created the first time.
func TestReplannedRedeliveryMapsTasksByAssignee(t *testing.T) {
	h := newHarness(t)
	ev := h.textEvent(boss, "小明整理報價，小華確認帳款")
	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming)) // the first run got this far
	h.handle(ev)
	first := h.bossTasks()
	if len(first) != 1 {
		t.Fatalf("tasks = %d", len(first))
	}

	h.sup.setPlan(dispatchTo(demodata.EmpXiaohua, demodata.EmpXiaoming))
	h.handle(ev)
	per := map[string][]domain.Task{}
	for _, task := range h.bossTasks() {
		per[task.AssigneeID] = append(per[task.AssigneeID], task)
	}
	if len(per[demodata.EmpXiaoming]) != 1 || len(per[demodata.EmpXiaohua]) != 1 {
		t.Fatalf("tasks per assignee = %v", per)
	}
	if per[demodata.EmpXiaoming][0].ID != first[0].ID {
		t.Fatal("小明's task was created again")
	}
	ack := h.lastText(boss)
	mustContain(t, ack, "已交辦給王小明的助理處理："+taskRef(first[0]),
		"已交辦給陳小華的助理處理："+taskRef(per[demodata.EmpXiaohua][0]))
}

// Two dispatches to the same person in one message are two tasks, and a
// redelivery still maps them one to one.
func TestTwoDispatchesToOnePerson(t *testing.T) {
	h := newHarness(t)
	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming, demodata.EmpXiaoming))
	ev := h.textEvent(boss, "小明整理報價，另外小明約會議")
	h.handle(ev)
	h.handle(ev)
	tasks := h.bossTasks()
	if len(tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(tasks))
	}
	keys := []string{tasks[0].DedupKey, tasks[1].DedupKey}
	slices.Sort(keys)
	prefix := "mock:" + ev.ID + ":" + demodata.EmpXiaoming + ":"
	if keys[0] != prefix+"0" || keys[1] != prefix+"1" {
		t.Fatalf("dedup keys = %v", keys)
	}
}

// lineBoss puts the boss (and optionally 王小明) on a LINE stand-in and
// removes the mock channel, so everybody else is unreachable.
func lineBoss(h *harness, withXiaoming bool) *recordingAdapter {
	h.t.Helper()
	line := &recordingAdapter{channel: domain.ChannelLINE}
	if err := h.channels.Register(line); err != nil {
		h.t.Fatal(err)
	}
	ids := []domain.Identity{{EmployeeID: demodata.EmpBoss, Channel: domain.ChannelLINE, ExternalUserID: "U-boss"}}
	if withXiaoming {
		ids = append(ids, domain.Identity{EmployeeID: demodata.EmpXiaoming, Channel: domain.ChannelLINE, ExternalUserID: "U-ming"})
	}
	for _, id := range ids {
		if err := h.store.Employees.BindIdentity(h.ctx, id); err != nil {
			h.t.Fatal(err)
		}
	}
	h.channels.remove(domain.ChannelMock)
	return line
}

func lineText(id, text string) domain.IncomingEvent {
	return domain.IncomingEvent{ID: id, Channel: domain.ChannelLINE, ExternalUserID: "U-boss", Kind: domain.EventText, Text: text}
}

func TestDispatchToUnreachableAssigneeIsRefused(t *testing.T) {
	h := newHarness(t)
	line := lineBoss(h, true)
	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming, demodata.EmpXiaohua))
	h.handle(lineText("l1", "小明整理報價，小華確認帳款"))

	tasks := h.bossTasks()
	if len(tasks) != 1 || tasks[0].AssigneeID != demodata.EmpXiaoming {
		t.Fatalf("tasks = %+v", tasks)
	}
	sent := line.messages()
	if len(sent) != 1 || sent[0].to != "U-boss" {
		t.Fatalf("LINE messages = %+v", sent)
	}
	mustContain(t, sent[0].msg.Text, "已交辦給王小明的助理處理", "陳小華還沒有綁定可用的聊天帳號", "沒有交辦", "系統管理員")
	if strings.Contains(sent[0].msg.Text, "已交辦給陳小華") {
		t.Errorf("acknowledged a dispatch that was not made:\n%s", sent[0].msg.Text)
	}
	if n := len(h.bus.history(ports.TopicTaskAdvance)); n != 1 {
		t.Fatalf("advance messages = %d", n)
	}
}

func TestDispatchOnlyToUnreachableAssignees(t *testing.T) {
	h := newHarness(t)
	line := lineBoss(h, false)
	h.sup.setPlan(func(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		p, _ := dispatchTo(demodata.EmpXiaohua)(in)
		p.Reply = "另外提醒：週五要結帳。"
		return p, nil
	})
	h.handle(lineText("l1", "小華確認帳款"))
	if n := len(h.bossTasks()); n != 0 {
		t.Fatalf("tasks = %d", n)
	}
	sent := line.messages()
	if len(sent) != 1 {
		t.Fatalf("LINE messages = %+v", sent)
	}
	mustContain(t, sent[0].msg.Text, "這次沒有交辦任何工作", "陳小華還沒有綁定", "另外提醒：週五要結帳。")
	if h.bus.pending() != 0 {
		t.Fatal("work was queued")
	}
}

// ---- conversation history --------------------------------------------------------

const (
	ambiguousRequest = "叫美玲查大安科技上季報價"
	clarifyQuestion  = "「美玲」符合不只一位同仁，請問是要交給哪一位？"
)

// clarifyingSupervisor asks which 美玲 is meant and dispatches the original
// request once the answer arrives with the question in History.
func clarifyingSupervisor(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
	if in.Text != "張美玲" {
		return &ports.SupervisorPlan{Reply: clarifyQuestion}, nil
	}
	n := len(in.History)
	if n >= 2 && in.History[n-2].Role == domain.ChatRoleUser && in.History[n-1].Content == clarifyQuestion {
		original := in.History[n-2].Content
		return &ports.SupervisorPlan{Dispatches: []ports.DispatchPlan{{
			AssigneeID: demodata.EmpMeiling, Title: "整理大安科技上季報價", Instructions: original,
		}}}, nil
	}
	return &ports.SupervisorPlan{Reply: "請問要交辦什麼事？"}, nil
}

func TestClarifyingQuestionRoundTrip(t *testing.T) {
	h := newHarness(t)
	h.sup.setPlan(clarifyingSupervisor)

	h.say(boss, ambiguousRequest)
	if got := h.lastText(boss); got != clarifyQuestion {
		t.Fatalf("question = %q", got)
	}
	h.clock.Advance(time.Minute)
	h.say(boss, "張美玲")

	tasks := h.bossTasks()
	if len(tasks) != 1 || tasks[0].AssigneeID != demodata.EmpMeiling || !strings.Contains(tasks[0].Instructions, "大安科技") {
		t.Fatalf("tasks = %+v", tasks)
	}
	ack := h.lastText(boss)
	mustContain(t, ack, "已交辦給張美玲的助理處理")

	calls := h.sup.planCalls()
	if len(calls) != 2 || len(calls[0].History) != 0 {
		t.Fatalf("plan calls = %d, first history %v", len(calls), calls[0].History)
	}
	want := []domain.ChatMessage{
		{Role: domain.ChatRoleUser, Content: ambiguousRequest},
		{Role: domain.ChatRoleAssistant, Content: clarifyQuestion},
	}
	if !slices.EqualFunc(calls[1].History, want, func(a, b domain.ChatMessage) bool {
		return a.Role == b.Role && a.Content == b.Content && len(a.ToolCalls) == 0
	}) {
		t.Fatalf("history of the answer = %+v", calls[1].History)
	}

	// The next message sees the whole exchange, including the
	// acknowledgement the agent relies on not to dispatch it again.
	h.say(boss, "進度如何？")
	calls = h.sup.planCalls()
	last := calls[len(calls)-1].History
	if len(last) != 4 || last[2].Content != "張美玲" || last[3].Content != ack {
		t.Fatalf("history = %+v", last)
	}
}

func TestHistoryIsBoundedByWindowAndCount(t *testing.T) {
	h := newHarnessWith(t, Config{ConversationWindow: 10 * time.Minute, ConversationTurns: 3})
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "好的。"}, nil
	})
	h.say(boss, "很久以前")
	h.clock.Advance(11 * time.Minute)
	h.say(boss, "一")
	h.say(boss, "二")
	h.say(boss, "三")
	calls := h.sup.planCalls()
	hist := calls[len(calls)-1].History
	if len(hist) != 3 || hist[0].Content != "好的。" || hist[1].Content != "二" || hist[2].Content != "好的。" {
		t.Fatalf("history = %+v", hist)
	}
}

// failingConversations fails every call, like an unreachable database.
type failingConversations struct{}

func (failingConversations) AppendTurns(context.Context, ...domain.ConversationTurn) error {
	return errTest
}
func (failingConversations) RecentTurns(context.Context, string, time.Time, int) ([]domain.ConversationTurn, error) {
	return nil, errTest
}
func (failingConversations) Purge(context.Context, time.Time) (int64, error) {
	return 0, errTest
}

func TestHistoryFailureDoesNotBlockDispatch(t *testing.T) {
	h := newHarness(t)
	h.o.convos = failingConversations{}
	h.say(boss, demoRequest)
	if len(h.bossTasks()) != 1 {
		t.Fatal("dispatch blocked by the conversation store")
	}
	mustContain(t, h.lastText(boss), "已交辦給王小明的助理處理")
}

// ---- feedback ----------------------------------------------------------------------

// meilingRejected has the boss dispatch to 張美玲 (a manager) and her reject
// the card without a comment.
func meilingRejected(h *harness) domain.ApprovalCard {
	h.t.Helper()
	h.sup.setPlan(dispatchTo(demodata.EmpMeiling))
	h.dispatch()
	h.drain()
	card := h.lastCard(demodata.MockMeiling)
	h.click(demodata.MockMeiling, action(h.t, card, domain.ActionReject))
	return card
}

func TestManagerTextAfterFeedbackWindowIsADispatch(t *testing.T) {
	h := newHarness(t)
	card := meilingRejected(h)
	h.clock.Advance(DefaultFeedbackWindow + time.Second)
	h.sup.setPlan(dispatchTo(demodata.EmpAjie))

	h.say(demodata.MockMeiling, "叫阿傑查一下宏遠電子上季的報價")
	if n := len(h.sup.planCalls()); n != 2 {
		t.Fatalf("plan calls = %d, want the boss's and hers", n)
	}
	if s := h.task(card.TaskID).Status; s != domain.StatusRevisionRequested {
		t.Fatalf("her own task = %s, want it still waiting", s)
	}
	mine, err := h.store.Tasks.List(h.ctx, ports.TaskFilter{AssignerID: demodata.EmpMeiling})
	if err != nil || len(mine) != 1 || mine[0].AssigneeID != demodata.EmpAjie {
		t.Fatalf("her dispatches = %+v (%v)", mine, err)
	}
	reply := h.lastText(demodata.MockMeiling)
	mustContain(t, reply, "已交辦給李志傑的助理處理", "仍在等您的修改意見", domain.ShortID(card.TaskID), domain.LabelReject)

	// Rejecting the card again reopens the window: her next text is feedback.
	h.click(demodata.MockMeiling, action(t, card, domain.ActionReject))
	mustContain(t, h.lastText(demodata.MockMeiling), "請直接輸入需要修改的地方")
	h.say(demodata.MockMeiling, demoFeedback)
	got := h.task(card.TaskID)
	if got.Status != domain.StatusRevising || len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback {
		t.Fatalf("task after reopened feedback = %+v", got)
	}
	if n := len(h.sup.planCalls()); n != 2 {
		t.Fatalf("plan calls = %d", n)
	}
}

func TestStaffFeedbackHasNoWindow(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionReject))
	h.clock.Advance(24 * time.Hour)
	h.say(xiaoming, demoFeedback)
	if s := h.task(id).Status; s != domain.StatusRevising {
		t.Fatalf("status = %s", s)
	}
}

func TestTextDuringRedraftIsExplained(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	reject := action(t, h.lastCard(xiaoming), domain.ActionReject)
	reject.Comment = demoFeedback
	h.click(xiaoming, reject)

	h.say(xiaoming, "另外地點改在他們公司")
	reply := h.lastText(xiaoming)
	mustContain(t, reply, "正在重新草擬", domain.ShortID(id), "不會併入", domain.LabelReject)
	if strings.Contains(reply, "目前沒有需要您補充修改意見") {
		t.Errorf("misleading answer: %q", reply)
	}
	if got := h.task(id); len(got.Feedback) != 1 {
		t.Fatalf("feedback = %+v", got.Feedback)
	}
}

// The same feedback text processed a second time (a repeated event) is not
// handed to the supervisor agent as a new instruction.
func TestRepeatedManagerFeedbackIsNotADispatch(t *testing.T) {
	h := newHarness(t)
	card := meilingRejected(h)
	ev := h.textEvent(demodata.MockMeiling, demoFeedback)
	h.handle(ev)
	h.handle(ev)
	if n := len(h.sup.planCalls()); n != 1 {
		t.Fatalf("plan calls = %d, want only the boss's", n)
	}
	mustContain(t, h.lastText(demodata.MockMeiling), "正在重新草擬", domain.ShortID(card.TaskID))
	if n := len(h.task(card.TaskID).Feedback); n != 1 {
		t.Fatalf("feedback entries = %d", n)
	}
}

func TestEmptyTextAsksForFeedbackAgain(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionReject))
	h.handle(domain.IncomingEvent{ID: "e1", ExternalUserID: xiaoming, Kind: domain.EventText, Text: " "})
	reply := h.lastText(xiaoming)
	mustContain(t, reply, "沒有收到修改內容", domain.ShortID(id), "改成下週四早上")
	if s := h.task(id).Status; s != domain.StatusRevisionRequested {
		t.Fatalf("status = %s", s)
	}
}

func TestSentence(t *testing.T) {
	for in, want := range map[string]string{
		"":            "",
		" 時段已過 ":      "時段已過。",
		"時段已過。":       "時段已過。",
		"slot taken!": "slot taken!",
	} {
		if got := sentence(in); got != want {
			t.Errorf("sentence(%q) = %q, want %q", in, got, want)
		}
	}
	if got := msgActionRejectedFeedback("時段已過"); strings.Contains(got, " ") {
		t.Errorf("half-width space in %q", got)
	}
}
