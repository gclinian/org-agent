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

// Explicit feedback from someone no task waits on is handled as usual.
func TestExplicitFeedbackWithoutAWaitingTask(t *testing.T) {
	h := newHarness(t)
	h.sayAsFeedback(boss, demoRequest)
	if len(h.bossTasks()) != 1 {
		t.Fatal("the text was not dispatched")
	}
}

// ---- a note during a redraft -------------------------------------------------------

// A manager who sends a second note while her own task is being redrafted
// is told that it is not added to the redraft, next to the agent's reply.
func TestManagerSecondNoteDuringRedraft(t *testing.T) {
	h := newHarness(t)
	card := meilingRejected(h)
	h.say(demodata.MockMeiling, demoFeedback)
	if s := h.task(card.TaskID).Status; s != domain.StatusRevising {
		t.Fatalf("status = %s", s)
	}
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "請問要交給哪一位？"}, nil
	})
	h.say(demodata.MockMeiling, "另外地點改在他們公司")
	reply := h.lastText(demodata.MockMeiling)
	mustContain(t, reply, "請問要交給哪一位？", "正在重新草擬", domain.ShortID(card.TaskID), "不會併入", domain.LabelReject)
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
	h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		return &ports.SupervisorPlan{Reply: "好的。"}, nil
	})
	h.say(demodata.MockMeiling, fb.Text)
	if n := len(h.sup.planCalls()); n != 2 {
		t.Fatalf("plan calls = %d: her text was taken for a repeat of the system notice", n)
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
