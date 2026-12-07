package app_test

// End-to-end scenarios for the final review round: a task created from a
// clarification keeps the boss's request; two cards rejected in a row; the
// demo repeated on one database; and the offline supervisor's handling of
// mentions, courtesy and feedback typed when nothing waits for it. Like the
// other scenarios they run on the memory backend and on PostgreSQL.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
)

// lastSeq is the sequence number of the newest outbound message.
func (h *harness) lastSeq() int64 {
	all := h.mock.All()
	if len(all) == 0 {
		return 0
	}
	return all[len(all)-1].Seq
}

// approveAndReport approves card for its assignee and waits for the boss's
// closing report sent after sequence after.
func (h *harness) approveAndReport(assignee string, card *domain.ApprovalCard, after int64) *domain.TaskReport {
	h.t.Helper()
	h.waitEvents(card.TaskID, domain.TaskEventCardSent, card.Revision)
	h.click(assignee, mustAction(h.t, card, domain.ActionApprove))
	report := h.wait(boss, after, "the closing report", isKind(domain.MessageTaskReport))
	h.waitStatus(card.TaskID, domain.StatusCompleted)
	return report.Message.Report
}

// TestClarifiedDispatchKeepsTheRequest: the boss's request names nobody on
// the team, and the boss answers the agent's question with a name. The
// card's 交辦內容 and the boss's closing report show what was asked (with
// the answer), not just the name.
func TestClarifiedDispatchKeepsTheRequest(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		const request = "幫我叫阿德查一下大安科技上季的報價"
		h.say(boss, request)
		question := h.wait(boss, 0, "the who-question", isKind(domain.MessageText))
		if !strings.Contains(question.Text, "請問要交給哪一位？") {
			t.Fatalf("reply = %q, want a question asking who", question.Text)
		}
		h.say(boss, "小明")
		ack := h.wait(boss, question.Seq, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1)).Message.Card
		if !strings.Contains(card.Request, request) || !strings.Contains(card.Request, "小明") {
			t.Errorf("card 交辦內容 = %q, want the request with the answer", card.Request)
		}
		if !strings.Contains(card.PlainText(), request) {
			t.Errorf("card text lost the request:\n%s", card.PlainText())
		}
		report := h.approveAndReport(xiaoming, card, ack.Seq)
		if report.Status != domain.StatusCompleted || !strings.Contains(report.Request, request) {
			t.Errorf("report: status %s, 交辦內容 %q", report.Status, report.Request)
		}
		if tasks := h.bossTasks(); len(tasks) != 1 {
			t.Fatalf("tasks = %d, want 1", len(tasks))
		}
	})
}

// TestSecondRejectedCardIsAnnounced: the assignee rejects two cards in a row
// and types feedback once. The acknowledgement names the other card that
// still waits for feedback, so the next message going to it is no surprise.
func TestSecondRejectedCardIsAnnounced(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, "幫我叫小明查一下大安科技上季的報價")
		a := h.wait(xiaoming, 0, "the first card", isCardRevision(1)).Message.Card
		h.say(boss, "幫我叫小明約下週三下午跟宏遠電子開會")
		bRec := h.wait(xiaoming, 0, "the second card", func(r mock.Record) bool {
			return isCardRevision(1)(r) && r.Message.Card.TaskID != a.TaskID
		})
		b := bRec.Message.Card
		h.waitEvents(a.TaskID, domain.TaskEventCardSent, 1)
		h.waitEvents(b.TaskID, domain.TaskEventCardSent, 1)

		h.click(xiaoming, mustAction(t, a, domain.ActionReject))
		h.waitStatus(a.TaskID, domain.StatusRevisionRequested)
		h.clock.Advance(time.Second)
		before := h.lastSeq()
		h.click(xiaoming, mustAction(t, b, domain.ActionReject))
		prompt := h.wait(xiaoming, before, "the second feedback prompt", isKind(domain.MessageText))
		h.waitStatus(b.TaskID, domain.StatusRevisionRequested)
		if !strings.Contains(prompt.Text, domain.ShortID(a.TaskID)) {
			t.Errorf("the prompt for the second card does not mention the first: %q", prompt.Text)
		}
		h.clock.Advance(time.Second)

		h.say(xiaoming, demoFeedback)
		ack := h.wait(xiaoming, prompt.Seq, "the feedback acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, domain.ShortID(b.TaskID)) {
			t.Errorf("acknowledgement %q does not name the task it took the feedback for", ack.Text)
		}
		if !strings.Contains(ack.Text, domain.ShortID(a.TaskID)) || !strings.Contains(ack.Text, "也在等您的修改意見") {
			t.Errorf("acknowledgement %q does not say the first card still waits", ack.Text)
		}
		h.wait(xiaoming, ack.Seq, "the second card's redraft", isCardRevision(2))
		if got := h.task(a.TaskID); got.Status != domain.StatusRevisionRequested || len(got.Feedback) != 0 {
			t.Errorf("first task: status %s feedback %+v", got.Status, got.Feedback)
		}
	})
}

// TestDemoRepeatsOnOneDatabase runs the demo four times on one database.
// Every run ends COMPLETED with exactly one more meeting in the calendar.
// Thursday morning has two free hours, so from the third run on the meeting
// is elsewhere, and the revised card's notes say why.
func TestDemoRepeatsOnOneDatabase(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		ctx := context.Background()
		nextThu := time.Date(2026, 12, 17, 0, 0, 0, 0, h.loc)
		thursdayNoon := nextThu.Add(12 * time.Hour)
		meetings := func() []domain.Meeting {
			all, err := h.app.Calendar.ListMeetings(ctx, demodata.EmpXiaoming, nextThu.AddDate(0, 0, -2), nextThu.AddDate(0, 0, 14))
			if err != nil {
				t.Fatalf("list meetings: %v", err)
			}
			var out []domain.Meeting
			for _, m := range all {
				if m.Source == domain.MeetingSourceAgent {
					out = append(out, m)
				}
			}
			return out
		}

		// Subtests would call the harness's t from another goroutine; each
		// failure names its run instead.
		for run := 1; run <= 4; run++ {
			before := len(meetings())
			start := h.lastSeq()
			h.say(boss, demoRequest)
			ack := h.wait(boss, start, "the acknowledgement", isKind(domain.MessageText))
			card := h.wait(xiaoming, start, "the approval card", isCardRevision(1)).Message.Card
			h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
			h.click(xiaoming, mustAction(t, card, domain.ActionReject))
			prompt := h.wait(xiaoming, start, "the feedback prompt", func(r mock.Record) bool {
				return r.Message.Kind == domain.MessageText && strings.Contains(r.Text, "已退回")
			})
			h.waitStatus(card.TaskID, domain.StatusRevisionRequested)
			h.say(xiaoming, demoFeedback)
			revised := h.wait(xiaoming, prompt.Seq, "the revised card", isCardRevision(2)).Message.Card
			if revised.Meeting == nil {
				t.Fatalf("run %d: the revised card proposes no meeting\n%s", run, revised.PlainText())
			}
			slot := revised.Meeting.Start
			onThursdayMorning := !slot.Before(nextThu) && slot.Before(thursdayNoon)
			if run <= 2 && !onThursdayMorning {
				t.Errorf("run %d: meeting at %s, want Thursday morning", run, slot)
			}
			if run >= 3 {
				if onThursdayMorning {
					t.Errorf("run %d: meeting at %s, but Thursday morning is full", run, slot)
				}
				if !strings.Contains(revised.Notes, "已無空檔") {
					t.Errorf("run %d: notes %q do not say Thursday morning is full", run, revised.Notes)
				}
			}
			report := h.approveAndReport(xiaoming, revised, ack.Seq)
			if report.Status != domain.StatusCompleted || report.Meeting == nil || !report.Meeting.Start.Equal(slot) {
				t.Fatalf("run %d: report status %s meeting %+v, want the meeting at %s", run, report.Status, report.Meeting, slot)
			}
			h.wait(xiaoming, start, "the closing notice", func(r mock.Record) bool {
				return r.IdempotencyKey == card.TaskID+":closing-notice"
			})
			after := meetings()
			if len(after) != before+1 {
				t.Fatalf("run %d: %d agent meetings, want %d", run, len(after), before+1)
			}
			for _, m := range after {
				if m.TaskID == card.TaskID && !m.Start.Equal(slot) {
					t.Errorf("run %d: booked %s, card proposed %s", run, m.Start, slot)
				}
			}
		}
	})
}

// TestOnlyTheAddresseeGetsATask: names the boss mentions as context (who is
// on leave, who receives the result, who attends) get no task.
func TestOnlyTheAddresseeGetsATask(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		var seq int64
		for _, m := range []string{
			"小華今天請假，請小明幫她查一下宏遠電子上季的報價",
			"請小明把大安科技上季的報價寄給美玲",
		} {
			h.say(boss, m)
			seq = h.wait(boss, seq, "the reply", isKind(domain.MessageText)).Seq
		}
		first := h.wait(xiaoming, 0, "the first card", isCardRevision(1))
		h.wait(xiaoming, first.Seq, "the second card", isCardRevision(1))
		tasks := h.bossTasks()
		if len(tasks) != 2 {
			t.Errorf("tasks = %d, want 2", len(tasks))
		}
		for _, tk := range tasks {
			if tk.AssigneeID != demodata.EmpXiaoming {
				t.Errorf("task %q dispatched to %s", tk.Title, tk.AssigneeID)
			}
		}
	})
}

// TestCourtesyIsNotAnInstruction: a thank-you after a dispatch is not
// answered with a question, and a name typed next does not turn it into a
// task.
func TestCourtesyIsNotAnInstruction(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, demoRequest)
		ack := h.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		h.say(boss, "好，謝謝")
		reply := h.wait(boss, ack.Seq, "the reply to thanks", isKind(domain.MessageText))
		if strings.Contains(reply.Text, "？") || strings.Contains(reply.Text, "請問要交給哪一位") {
			t.Errorf("a thank-you is answered with a question: %q", reply.Text)
		}
		h.say(boss, "小華")
		h.wait(boss, reply.Seq, "the reply to a bare name", isKind(domain.MessageText))
		for _, tk := range h.bossTasks() {
			if tk.AssigneeID != demodata.EmpXiaoming {
				t.Errorf("junk task %q (request %q) for %s", tk.Title, tk.OriginalRequest, tk.AssigneeID)
			}
		}
	})
}

// TestFeedbackWithNothingPendingIsNotPlanned: text typed into the reject
// button's feedback box (ExplicitFeedback) while no task waits for feedback,
// for example after tapping reject on an outdated card, is not planned as a
// new instruction; nor is the empty fill-in.
func TestFeedbackWithNothingPendingIsNotPlanned(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		meiling := demodata.MockMeiling
		h.say(boss, "請美玲查一下聯合精密上季的報價")
		first := h.wait(meiling, 0, "the first card", isCardRevision(1))
		h.waitEvents(first.Message.Card.TaskID, domain.TaskEventCardSent, 1)
		reject := mustAction(t, first.Message.Card, domain.ActionReject)
		h.webhook(map[string]any{"user_id": meiling, "type": "action", "action_data": reject.Encode(), "comment": "改查第二季"})
		second := h.wait(meiling, first.Seq, "the revised card", isCardRevision(2))
		h.waitEvents(second.Message.Card.TaskID, domain.TaskEventCardSent, 2)
		h.click(meiling, reject) // the outdated card
		h.wait(meiling, second.Seq, "the stale-card answer", isKind(domain.MessageText))

		for i, text := range []string{"改成下午三點", ""} {
			before := h.lastSeq()
			h.webhook(map[string]any{"user_id": meiling, "type": "text", "text": text, "explicit_feedback": true})
			reply := h.wait(meiling, before, fmt.Sprintf("the answer to fill-in %d", i+1), isKind(domain.MessageText))
			if !strings.Contains(reply.Text, "目前沒有任務在等您的修改意見") {
				t.Errorf("fill-in %q answered %q", text, reply.Text)
			}
		}
		if tasks := h.bossTasks(); len(tasks) != 1 {
			t.Errorf("tasks = %d, want 1", len(tasks))
		}
		if got := h.task(second.Message.Card.TaskID); got.Status != domain.StatusWaitingApproval || got.Revision != 2 {
			t.Errorf("task after the fill-ins: %s revision %d", got.Status, got.Revision)
		}
	})
}
