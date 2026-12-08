package service

import (
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- feedback or a new instruction ---------------------------------------------------

// Within the feedback window, a manager's text that names one of her
// subordinates is a new instruction; her own task keeps waiting for her
// feedback and the acknowledgement reminds her of it.
func TestManagerDispatchInsideTheFeedbackWindow(t *testing.T) {
	h := newHarness(t)
	card := meilingRejected(h)
	h.clock.Advance(time.Minute)
	h.sup.setPlan(dispatchTo(demodata.EmpAjie))

	h.say(demodata.MockMeiling, "叫阿傑查一下宏遠電子上季的報價")
	mine, err := h.store.Tasks.List(h.ctx, ports.TaskFilter{AssignerID: demodata.EmpMeiling})
	if err != nil || len(mine) != 1 || mine[0].AssigneeID != demodata.EmpAjie {
		t.Fatalf("her dispatches = %+v (%v)", mine, err)
	}
	got := h.task(card.TaskID)
	if got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
		t.Fatalf("her own task = %s with feedback %+v", got.Status, got.Feedback)
	}
	mustContain(t, h.lastText(demodata.MockMeiling), "已交辦給李志傑的助理處理", "仍在等您的修改意見", domain.ShortID(card.TaskID))

	// Text that names nobody of her team is still her feedback.
	h.say(demodata.MockMeiling, demoFeedback)
	if got := h.task(card.TaskID); got.Status != domain.StatusRevising || got.Feedback[0].Text != demoFeedback {
		t.Fatalf("task after feedback = %s %+v", got.Status, got.Feedback)
	}
	if n := len(h.sup.planCalls()); n != 2 {
		t.Fatalf("plan calls = %d", n)
	}
}

func (h *harness) sayAsFeedback(user, text string) {
	h.t.Helper()
	ev := h.textEvent(user, text)
	ev.ExplicitFeedback = true
	h.handle(ev)
}

// Text typed through the channel's feedback affordance is feedback, even
// after the window and even when it names a subordinate.
func TestExplicitFeedbackIsAlwaysFeedback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after time.Duration
		text  string
	}{
		{"after the window", DefaultFeedbackWindow + time.Hour, demoFeedback},
		{"naming a subordinate", time.Minute, "請阿傑也一起出席會議"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			card := meilingRejected(h)
			h.clock.Advance(tc.after)
			h.sayAsFeedback(demodata.MockMeiling, tc.text)
			got := h.task(card.TaskID)
			if got.Status != domain.StatusRevising || len(got.Feedback) != 1 || got.Feedback[0].Text != tc.text {
				t.Fatalf("task = %s %+v", got.Status, got.Feedback)
			}
			if n := len(h.sup.planCalls()); n != 1 {
				t.Fatalf("plan calls = %d, want only the boss's", n)
			}
			mustContain(t, h.lastText(demodata.MockMeiling), "收到您的修改意見")
		})
	}
}

// Explicit feedback (and the empty fill-in) from someone no task waits on
// is never planned as an instruction: they are told that nothing waits for
// their feedback, with the task being redrafted or the cards waiting for
// their approval.
func TestExplicitFeedbackWithoutAWaitingTask(t *testing.T) {
	h := newHarness(t)
	h.sayAsFeedback(boss, demoRequest)
	if n := len(h.sup.planCalls()); n != 0 || len(h.bossTasks()) != 0 {
		t.Fatalf("explicit feedback was planned: plan calls %d, tasks %d", n, len(h.bossTasks()))
	}
	if got := h.lastText(boss); got != msgNoFeedbackAwaited(nil) {
		t.Fatalf("answer = %q", got)
	}

	// 張美玲 has a card waiting (version 2 is current) and types feedback
	// in the box the reject button of an outdated card opened.
	card := meilingRejected(h)
	h.say(demodata.MockMeiling, demoFeedback)
	h.drain()
	if got := h.task(card.TaskID); got.Status != domain.StatusWaitingApproval || got.Revision != 2 {
		t.Fatalf("setup: %s r%d", got.Status, got.Revision)
	}
	plans := len(h.sup.planCalls())
	h.sayAsFeedback(demodata.MockMeiling, "改成下午三點")
	if n := len(h.sup.planCalls()); n != plans {
		t.Fatalf("explicit feedback was planned (%d plan calls)", n-plans)
	}
	mustContain(t, h.lastText(demodata.MockMeiling), "目前沒有任務在等您的修改意見", domain.ShortID(card.TaskID), "第 2 版")
	h.handle(domain.IncomingEvent{ID: "blank", Channel: domain.ChannelMock, ExternalUserID: demodata.MockMeiling,
		Kind: domain.EventText, ExplicitFeedback: true})
	mustContain(t, h.lastText(demodata.MockMeiling), "目前沒有任務在等您的修改意見", domain.ShortID(card.TaskID))

	// While her task is being redrafted, she is told so.
	h.click(demodata.MockMeiling, action(t, h.lastCard(demodata.MockMeiling), domain.ActionReject))
	h.say(demodata.MockMeiling, "地點改成線上")
	h.sayAsFeedback(demodata.MockMeiling, "再改成下午四點")
	mustContain(t, h.lastText(demodata.MockMeiling), "正在重新草擬", domain.ShortID(card.TaskID), "不會併入")
	if n := len(h.sup.planCalls()); n != plans {
		t.Fatalf("explicit feedback was planned (%d plan calls)", n-plans)
	}
	if fb := h.task(card.TaskID).Feedback; len(fb) != 2 {
		t.Fatalf("feedback = %+v", fb)
	}
}

// ---- a note during a redraft -------------------------------------------------------

// A manager who sends a second note while her own task is being redrafted,
// naming nobody of her team, is told that it is not added to the redraft;
// the supervisor agent is not asked (it would ask who should do it, and the
// answer would turn the note into a task).
func TestManagerSecondNoteDuringRedraft(t *testing.T) {
	h := newHarness(t)
	card := meilingRejected(h)
	h.say(demodata.MockMeiling, demoFeedback)
	if s := h.task(card.TaskID).Status; s != domain.StatusRevising {
		t.Fatalf("status = %s", s)
	}
	plans := len(h.sup.planCalls())
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "請問要交給哪一位？"}, nil
	})
	h.say(demodata.MockMeiling, "另外地點改在他們公司")
	reply := h.lastText(demodata.MockMeiling)
	if reply != msgRedraftInProgress(*h.task(card.TaskID)) {
		t.Fatalf("reply = %q, want the redraft notice alone", reply)
	}
	if n := len(h.sup.planCalls()); n != plans {
		t.Fatalf("the note was planned (%d plan calls)", n-plans)
	}
	if n := len(h.task(card.TaskID).Feedback); n != 1 {
		t.Fatalf("feedback entries = %d", n)
	}

	// A real new instruction is only acknowledged.
	h.sup.setPlan(dispatchTo(demodata.EmpAjie))
	h.say(demodata.MockMeiling, "叫阿傑查一下宏遠電子上季的報價")
	reply = h.lastText(demodata.MockMeiling)
	mustContain(t, reply, "已交辦給李志傑的助理處理")
	if strings.Contains(reply, "不會併入") {
		t.Errorf("a dispatch was answered as a redraft note: %q", reply)
	}
}

// ---- system feedback ------------------------------------------------------------------

// meilingSystemRedraft has 張美玲 approve the boss's task whose meeting
// cannot be created any more, so the service itself sends it back for a
// redraft; the task is left REVISING.
func meilingSystemRedraft(h *harness) string {
	h.t.Helper()
	h.sup.setPlan(dispatchTo(demodata.EmpMeiling))
	id := h.dispatch()
	h.drain()
	h.tools.reject = func(in ports.ToolInput) error {
		if strings.HasSuffix(in.IdempotencyKey, ":r1:a0") {
			return ports.NewToolArgumentError(toolMeeting, "%s", slotTaken)
		}
		return nil
	}
	h.click(demodata.MockMeiling, action(h.t, h.lastCard(demodata.MockMeiling), domain.ActionApprove))
	msg, handler, ok := h.bus.pop()
	if !ok {
		h.t.Fatal("nothing queued after the approval")
	}
	if err := handler(h.ctx, msg); err != nil {
		h.t.Fatal(err)
	}
	h.bus.clearQueue()
	if got := h.task(id); got.Status != domain.StatusRevising {
		h.t.Fatalf("status = %s", got.Status)
	}
	return id
}

// The text of a system notice is not something the assignee typed: the
// same text from her is not mistaken for a repeat of her own feedback.
func TestSystemFeedbackIsNotTheAssigneesText(t *testing.T) {
	h := newHarness(t)
	id := meilingSystemRedraft(h)
	fb, _ := h.task(id).LatestFeedback()
	if !fb.FromSystem() || strings.Contains(fb.Text, "非承辦人意見") {
		t.Fatalf("feedback = %+v", fb)
	}
	meiling, err := h.store.Employees.Get(h.ctx, demodata.EmpMeiling)
	if err != nil {
		t.Fatal(err)
	}
	if repeat, err := h.o.repeatedFeedback(h.ctx, *meiling, fb.Text); err != nil || repeat != nil {
		t.Fatalf("her text was taken for a repeat of the system notice: %v (%v)", repeat, err)
	}
}

func TestCardPresentsSystemFeedbackAsANotice(t *testing.T) {
	h := newHarness(t)
	id := meilingSystemRedraft(h)
	h.tools.reject = nil
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	card := h.lastCard(demodata.MockMeiling)
	if card.Revision != 2 || !card.RevisionNoteFromSystem ||
		!strings.HasPrefix(card.RevisionNote, "核准後執行時發現原方案無法執行") ||
		!strings.Contains(card.RevisionNote, slotTaken) {
		t.Fatalf("revision note = %q (from system %v)", card.RevisionNote, card.RevisionNoteFromSystem)
	}
	if text := card.PlainText(); !strings.Contains(text, "系統通知：核准後執行時發現原方案無法執行") || strings.Contains(text, "依回饋修改") {
		t.Fatalf("card text presents the system notice as feedback:\n%s", text)
	}

	// Feedback the assignee typed is quoted as it is.
	assignee := buildCard(&domain.Task{Revision: 2, Feedback: []domain.Feedback{{Revision: 1, Text: demoFeedback}}},
		domain.Employee{}, domain.Employee{})
	if assignee.RevisionNote != demoFeedback {
		t.Fatalf("assignee note = %q", assignee.RevisionNote)
	}
}

// ---- the request behind a clarifying question ----------------------------------------

// A task created from the answer to the agent's question keeps what was
// actually asked: the card, the closing report and the agent's brief show
// the request plus the answer, not the bare answer.
func TestClarifiedTaskKeepsTheRequest(t *testing.T) {
	h := newHarness(t)
	const request = "幫我叫阿德查一下大安科技上季的報價"
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "抱歉，我無法判斷這件事要交給誰處理。\n請問要交給哪一位？"}, nil
	})
	h.say(boss, request)
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "小明還是小華呢？"}, nil
	})
	h.say(boss, "我們組上的")
	h.sup.setPlan(dispatchTo(demodata.EmpXiaoming))
	h.say(boss, "小明")
	tasks := h.bossTasks()
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d", len(tasks))
	}
	want := request + "（補充：我們組上的；小明）"
	if tasks[0].OriginalRequest != want {
		t.Fatalf("OriginalRequest = %q, want %q", tasks[0].OriginalRequest, want)
	}
	h.drain()
	if got := h.lastCard(xiaoming).Request; got != want {
		t.Fatalf("card request = %q", got)
	}
	if in := h.agent.calls(); len(in) == 0 || in[0].Task.OriginalRequest != want {
		t.Fatalf("the agent was not given the request")
	}
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	h.drain()
	if r := h.reports(boss); len(r) != 1 || r[0].Request != want {
		t.Fatalf("reports = %+v", r)
	}

	// Without a pending question the text is the request.
	h.clock.Advance(time.Second)
	h.say(boss, demoRequest)
	if got := h.bossTasks()[0]; got.OriginalRequest != demoRequest {
		t.Fatalf("OriginalRequest = %q", got.OriginalRequest)
	}
}

func TestResolvedRequest(t *testing.T) {
	user := func(s string) domain.ChatMessage { return domain.ChatMessage{Role: domain.ChatRoleUser, Content: s} }
	agent := func(s string) domain.ChatMessage {
		return domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: s}
	}
	for _, tc := range []struct {
		name    string
		history []domain.ChatMessage
		want    string
	}{
		{"no history", nil, "小明"},
		{"answer", []domain.ChatMessage{user("查報價"), agent("請問要交給哪一位？")}, "查報價（補充：小明）"},
		{"ascii question mark", []domain.ChatMessage{user("查報價"), agent("Who?\n")}, "查報價（補充：小明）"},
		{"after an acknowledgement", []domain.ChatMessage{user("查報價"), agent("請問要交給哪一位？"), user("小華"),
			agent("收到！\n・已交辦給陳小華的助理處理")}, "小明"},
		{"an earlier exchange", []domain.ChatMessage{user("請小華查報價"), agent("收到！"), user("約開會"),
			agent("要約哪一天？")}, "約開會（補充：小明）"},
		{"question without a request", []domain.ChatMessage{agent("請問要交給哪一位？")}, "小明"},
	} {
		if got := resolvedRequest(tc.history, "小明"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// ---- two tasks waiting for feedback ------------------------------------------------------

// An assignee who rejected two cards in a row is told which card their next
// message goes to, and after the first feedback that the other card still
// waits: the next message is not silently taken as its feedback.
func TestSecondPendingFeedbackIsAnnounced(t *testing.T) {
	h := newHarness(t)
	a := h.toApproval()
	cardA := h.lastCard(xiaoming)
	h.say(boss, "請小明約宏遠電子下週三下午開會")
	h.drain()
	cardB := h.lastCard(xiaoming)
	b := cardB.TaskID
	if b == a {
		t.Fatal("setup: one task")
	}
	h.click(xiaoming, action(t, cardA, domain.ActionReject))
	if got := h.lastText(xiaoming); got != msgAskForFeedback(*h.task(a)) {
		t.Fatalf("first reject = %q", got)
	}
	h.clock.Advance(time.Second)
	h.click(xiaoming, action(t, cardB, domain.ActionReject))
	mustContain(t, h.lastText(xiaoming), "已退回", domain.ShortID(b), "下一則訊息會當成它的修改意見", domain.ShortID(a), "也在等您的修改意見")
	h.clock.Advance(time.Second)

	h.say(xiaoming, demoFeedback)
	ack := h.lastText(xiaoming)
	mustContain(t, ack, "收到您的修改意見", domain.ShortID(b), "另外，", domain.ShortID(a), "您的下一則訊息會當成它的修改意見")
	if got := h.task(b); got.Status != domain.StatusRevising || got.Feedback[0].Text != demoFeedback {
		t.Fatalf("task B = %s %+v", got.Status, got.Feedback)
	}
	if len(h.task(a).Feedback) != 0 {
		t.Fatal("task A took the feedback meant for B")
	}

	// The next message goes to A, as announced; the ack has nothing to add.
	h.say(xiaoming, "改成下午三點")
	ack = h.lastText(xiaoming)
	if ack != msgRedrafting(*h.task(a)) {
		t.Fatalf("second ack = %q", ack)
	}
	if fb := h.task(a).Feedback; len(fb) != 1 || fb[0].Text != "改成下午三點" {
		t.Fatalf("task A feedback = %+v", fb)
	}
}

// ---- thanks and acknowledgements are no feedback -------------------------------------

// An assignee who answers the reject prompt with 「好的」 is asked for the
// change again: nothing is redrafted, and the change they type next is the
// feedback of the rejected revision.
func TestCourtesyAfterRejectIsNotFeedback(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionReject))
	advances := len(h.bus.history(ports.TopicTaskAdvance))

	h.say(xiaoming, "好的")
	got := h.task(id)
	if got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
		t.Fatalf("task after 好的 = %s %+v", got.Status, got.Feedback)
	}
	if n := len(h.bus.history(ports.TopicTaskAdvance)); n != advances {
		t.Fatalf("advances published = %d, want none", n-advances)
	}
	want := "好的。" + taskRef(*got) + "還在等您的修改意見，請直接輸入需要修改的地方，例如：「改成下週四早上」。"
	if reply := h.lastText(xiaoming); reply != want {
		t.Fatalf("reply = %q, want %q", reply, want)
	}

	h.say(xiaoming, demoFeedback)
	got = h.task(id)
	if got.Status != domain.StatusRevising || len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback ||
		got.Feedback[0].Revision != 1 {
		t.Fatalf("task after the feedback = %s %+v", got.Status, got.Feedback)
	}
	mustContain(t, h.lastText(xiaoming), "收到您的修改意見")
}

func TestCourtesyOrFeedbackAfterReject(t *testing.T) {
	for _, tc := range []struct {
		text     string
		explicit bool
		feedback bool
	}{
		{text: "收到"},
		{text: "OK"},
		{text: "好，謝謝"},
		{text: "了解👍"},
		{text: "好的", explicit: true},
		{text: "改成週四", feedback: true},
		{text: "好，改成週四早上", feedback: true},
	} {
		t.Run(tc.text, func(t *testing.T) {
			h := newHarness(t)
			id := h.toApproval()
			h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionReject))
			if tc.explicit {
				h.sayAsFeedback(xiaoming, tc.text)
			} else {
				h.say(xiaoming, tc.text)
			}
			got := h.task(id)
			if tc.feedback {
				if got.Status != domain.StatusRevising || len(got.Feedback) != 1 || got.Feedback[0].Text != tc.text {
					t.Fatalf("not taken as feedback: %s %+v", got.Status, got.Feedback)
				}
				return
			}
			if got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
				t.Fatalf("taken as feedback: %s %+v", got.Status, got.Feedback)
			}
			if reply := h.lastText(xiaoming); reply != msgFeedbackStillWanted(*got) {
				t.Fatalf("reply = %q", reply)
			}
		})
	}
}

// Within her feedback window a manager's 「謝謝」 is not her feedback
// either, and it is not planned as an instruction.
func TestManagerCourtesyInsideTheWindowIsNotFeedback(t *testing.T) {
	h := newHarness(t)
	card := meilingRejected(h)
	h.clock.Advance(time.Minute)
	h.say(demodata.MockMeiling, "謝謝")
	got := h.task(card.TaskID)
	if got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
		t.Fatalf("task = %s %+v", got.Status, got.Feedback)
	}
	if n := len(h.sup.planCalls()); n != 1 {
		t.Fatalf("plan calls = %d, want only the boss's", n)
	}
	if reply := h.lastText(demodata.MockMeiling); reply != msgFeedbackStillWanted(*got) {
		t.Fatalf("reply = %q", reply)
	}
}

// ---- a reject with a comment after a plain reject -------------------------------------

// A plain reject first, then a reject click on the same card that carries
// the comment: the comment is the feedback of that revision.
func TestRejectWithCommentAfterPlainReject(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	card := h.lastCard(xiaoming)
	h.click(xiaoming, action(t, card, domain.ActionReject))
	if s := h.task(id).Status; s != domain.StatusRevisionRequested {
		t.Fatalf("setup: %s", s)
	}

	courtesy := action(t, card, domain.ActionReject)
	courtesy.Comment = "好的"
	h.click(xiaoming, courtesy)
	if got := h.task(id); got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
		t.Fatalf("a courtesy comment was taken: %s %+v", got.Status, got.Feedback)
	}
	mustContain(t, h.lastText(xiaoming), "已退回", "請直接輸入需要修改的地方")

	withComment := action(t, card, domain.ActionReject)
	withComment.Comment = demoFeedback
	h.click(xiaoming, withComment)
	got := h.task(id)
	if got.Status != domain.StatusRevising || len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback ||
		got.Feedback[0].Revision != 1 {
		t.Fatalf("task = %s %+v", got.Status, got.Feedback)
	}
	if reply := h.lastText(xiaoming); reply != msgRedrafting(*got) {
		t.Fatalf("reply = %q", reply)
	}
	h.drain()
	if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.Revision != 2 {
		t.Fatalf("after the redraft: %s r%d", got.Status, got.Revision)
	}
}

// A courtesy comment on a card still waiting for approval counts as a
// plain reject: the change is asked for, nothing is redrafted.
func TestCourtesyCommentIsAPlainReject(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	a := action(t, h.lastCard(xiaoming), domain.ActionReject)
	a.Comment = "收到，謝謝"
	h.click(xiaoming, a)
	got := h.task(id)
	if got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
		t.Fatalf("task = %s %+v", got.Status, got.Feedback)
	}
	if reply := h.lastText(xiaoming); reply != msgAskForFeedback(*got) {
		t.Fatalf("reply = %q", reply)
	}
}

// ---- the promise about the other waiting task ------------------------------------------

// A manager who rejects a second card after the first one's feedback window
// has passed is not told that her next message goes to the first: it would
// be taken as a new instruction. She is told how to give that feedback.
func TestManagerIsNotPromisedAnExpiredWindow(t *testing.T) {
	h := newHarness(t)
	h.sup.setPlan(dispatchTo(demodata.EmpMeiling))
	h.dispatch()
	h.drain()
	cardA := h.lastCard(demodata.MockMeiling)
	h.dispatch()
	h.drain()
	cardB := h.lastCard(demodata.MockMeiling)
	if cardA.TaskID == cardB.TaskID {
		t.Fatal("setup: one task")
	}
	h.click(demodata.MockMeiling, action(t, cardA, domain.ActionReject))
	h.clock.Advance(DefaultFeedbackWindow + 10*time.Minute)
	h.click(demodata.MockMeiling, action(t, cardB, domain.ActionReject))
	taskA := *h.task(cardA.TaskID)
	ask := h.lastText(demodata.MockMeiling)
	if want := msgAskForFeedback(*h.task(cardB.TaskID)) + "\n\n" + msgFeedbackStillPending(taskA); ask != want {
		t.Fatalf("reject B = %q, want %q", ask, want)
	}

	h.clock.Advance(time.Second)
	h.say(demodata.MockMeiling, demoFeedback)
	ack := h.lastText(demodata.MockMeiling)
	if want := msgRedrafting(*h.task(cardB.TaskID)) + "\n\n" + msgFeedbackStillPending(taskA); ack != want {
		t.Fatalf("ack = %q, want %q", ack, want)
	}
	if strings.Contains(ask+ack, "下一則訊息會當成它的修改意見") {
		t.Fatal("promised the next message to the expired task")
	}

	// Inside the window the promise still holds.
	h.click(demodata.MockMeiling, action(t, cardA, domain.ActionReject)) // restarts A's window
	h.drain()
	cardB2 := h.lastCard(demodata.MockMeiling)
	h.click(demodata.MockMeiling, action(t, cardB2, domain.ActionReject))
	mustContain(t, h.lastText(demodata.MockMeiling), "您的下一則訊息會當成它的修改意見", "收到這張的意見後會再請您提供")
}
