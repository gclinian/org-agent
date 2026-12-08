package app_test

// End-to-end scenarios for the boss's closing report: when the assignee sent
// a draft back, the report's change log says why the outcome differs from
// the request; a draft approved as it came has no change log.

import (
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/domain"
)

// TestReportExplainsTheAssigneesChange is the demo flow: the boss asks for
// Wednesday afternoon, the assignee sends the draft back asking for Thursday
// morning, and the report tells the boss so.
func TestReportExplainsTheAssigneesChange(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, demoRequest)
		ack := h.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1)).Message.Card
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
		h.click(xiaoming, mustAction(t, card, domain.ActionReject))
		prompt := h.wait(xiaoming, 0, "the feedback prompt", func(r mock.Record) bool {
			return r.Message.Kind == domain.MessageText && strings.Contains(r.Text, "已退回")
		})
		h.waitStatus(card.TaskID, domain.StatusRevisionRequested)
		h.say(xiaoming, demoFeedback)
		revised := h.wait(xiaoming, prompt.Seq, "the revised card", isCardRevision(2)).Message.Card

		report := h.approveAndReport(xiaoming, revised, ack.Seq)
		want := []domain.ReportChange{{Revision: 1, Note: demoFeedback}}
		if len(report.Changes) != 1 || report.Changes[0] != want[0] {
			t.Errorf("changes = %+v, want %+v", report.Changes, want)
		}
		rec := h.wait(boss, ack.Seq, "the closing report", isKind(domain.MessageTaskReport))
		for _, s := range []string{"修改紀錄：", "・第 1 版經承辦人退回：改成下週四早上"} {
			if !strings.Contains(rec.Text, s) {
				t.Errorf("report text lacks %q:\n%s", s, rec.Text)
			}
		}
	})
}

// TestReportWithoutChangesHasNoChangeLog: a draft approved at the first card
// was never sent back, so the report has no change log.
func TestReportWithoutChangesHasNoChangeLog(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, demoRequest)
		ack := h.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1)).Message.Card
		report := h.approveAndReport(xiaoming, card, ack.Seq)
		if len(report.Changes) != 0 {
			t.Errorf("changes = %+v, want none", report.Changes)
		}
		rec := h.wait(boss, ack.Seq, "the closing report", isKind(domain.MessageTaskReport))
		if strings.Contains(rec.Text, domain.ReportChangesHeading) {
			t.Errorf("report text has a change log:\n%s", rec.Text)
		}
	})
}
