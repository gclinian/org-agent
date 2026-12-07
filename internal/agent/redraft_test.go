package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const slotTakenNotice = "核准後執行時發現原方案無法執行：會議時段 12/16（三）14:00–15:00 與行事曆上的「週會」12/16（三）13:30–14:30 時間重疊，無法建立會議。"

// redraftRequest runs a redraft of in and returns the user message that
// asks the model for the new draft (the last message of the first request).
func redraftRequest(t *testing.T, in ports.DraftInput) string {
	t.Helper()
	llm := newFakeLLM(toolCalls(validSubmit("n1")))
	if _, err := newTestEmployee(t, llm, testTools(), 0).Draft(context.Background(), in); err != nil {
		t.Fatalf("Draft: %v", err)
	}
	first := llm.calls()[0].Messages
	last := first[len(first)-1]
	if last.Role != domain.ChatRoleUser {
		t.Fatalf("last message of the redraft request = %+v", last)
	}
	return last.Content
}

func TestRedraftAfterSystemNoticeIsNotPresentedAsTheAssigneesRejection(t *testing.T) {
	in := draftInput()
	in.Task.Revision = 1
	in.Task.Transcript = storedTranscript()
	in.Task.Feedback = []domain.Feedback{{Revision: 1, Text: "  " + slotTakenNotice + "\n", Source: domain.FeedbackFromSystem}}
	in.Now = testNow.Add(2 * time.Hour)

	msg := redraftRequest(t, in)
	name := in.Assignee.Name
	if got, ok := ports.ExtractTag(msg, ports.TagSystemNotice); !ok || got != slotTakenNotice {
		t.Fatalf("system notice tag = %q, %v in %q", got, ok, msg)
	}
	if _, ok := ports.ExtractTag(msg, ports.TagFeedback); ok {
		t.Errorf("a system notice must not be wrapped as reviewer feedback: %q", msg)
	}
	for _, want := range []string{
		"第 1 版草稿已由" + name + "核准",
		"不是" + name + "的修改意見",
		"重新呼叫工具查詢",
		"可行的替代方案",
		"submit_draft",
		"完整的新草稿",
		"notes",
		"不要寫成是" + name + "的意見或要求",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("system notice request misses %q:\n%s", want, msg)
		}
	}
	for _, unwanted := range []string{"看過第", "退回修改", "回饋如下"} {
		if strings.Contains(msg, unwanted) {
			t.Errorf("system notice request presents the notice as feedback (%q):\n%s", unwanted, msg)
		}
	}
}

func TestRedraftAfterAssigneeFeedbackKeepsItsFormat(t *testing.T) {
	in := draftInput()
	in.Task.Revision = 2
	in.Task.Transcript = storedTranscript()
	in.Task.Feedback = []domain.Feedback{{Revision: 2, Text: " 改成下週四早上 "}}
	want := in.Assignee.Name + "看過第 2 版草稿後退回修改，回饋如下：\n" +
		"<reviewer_feedback>\n改成下週四早上\n</reviewer_feedback>\n\n" +
		"請依這個回饋修改，需要時重新呼叫工具查詢（例如改了日期就重新查空檔），" +
		"最後用 submit_draft 提交一份完整的新草稿（不是只寫修改的部分）。"
	if got := redraftRequest(t, in); got != want {
		t.Fatalf("feedback request =\n%q\nwant\n%q", got, want)
	}
}

func TestCompactRedraftMarksSystemNotices(t *testing.T) {
	in := draftInput()
	in.Task.Revision = 4
	in.Task.Transcript = longTranscript(12)
	in.Task.Draft = &domain.Draft{Summary: "已查到報價。"}
	in.Task.Feedback = []domain.Feedback{
		{Revision: 1, Text: "改成下週四早上"},
		{Revision: 2, Text: slotTakenNotice, Source: domain.FeedbackFromSystem},
		{Revision: 3, Text: "加上報價重點"},
		{Revision: 4, Text: "會議時段已經開始或已過，無法建立會議。", Source: domain.FeedbackFromSystem},
	}
	msg := redraftRequest(t, in)

	if !strings.Contains(msg, "\n・第 1 版：改成下週四早上") || !strings.Contains(msg, "\n・第 3 版：加上報價重點") {
		t.Errorf("assignee feedback lost its format:\n%s", msg)
	}
	marked := "\n・第 2 版（已核准，但執行時無法照原方案進行；以下為系統通知，不是承辦人的意見）：" + slotTakenNotice
	if !strings.Contains(msg, marked) {
		t.Errorf("earlier system notice not marked as such:\n%s", msg)
	}
	if strings.Contains(msg, "\n・第 2 版："+slotTakenNotice) {
		t.Errorf("earlier system notice listed like feedback:\n%s", msg)
	}
	// The latest entry is a system notice too: it closes the message in its
	// own tag.
	if got, ok := ports.ExtractTag(msg, ports.TagSystemNotice); !ok || got != "會議時段已經開始或已過，無法建立會議。" {
		t.Errorf("latest system notice = %q, %v", got, ok)
	}
	if strings.Contains(msg, "看過第 4 版") {
		t.Errorf("latest system notice presented as a rejection:\n%s", msg)
	}
}

func TestEmployeePromptExplainsBothKindsOfRedraft(t *testing.T) {
	sys := employeeSystemPrompt(draftInput(), taipei)
	for _, want := range []string{
		"<" + ports.TagFeedback + ">", "<" + ports.TagSystemNotice + ">",
		"承辦人已核准", "不是承辦人的意見", "替代方案",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt misses %q", want)
		}
	}
}

func TestEmployeePromptAsksForANeutralSummary(t *testing.T) {
	sys := employeeSystemPrompt(draftInput(), taipei)
	for _, want := range []string{"summary", "結案回報", "中性", "「建議…」", "「待您核准」", "「擬於…」", "meeting 欄位"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt misses %q", want)
		}
	}
	// The rules stay numbered consecutively.
	for i := 1; i <= 11; i++ {
		if !strings.Contains(sys, fmt.Sprintf("\n%d. ", i)) {
			t.Errorf("rule %d missing", i)
		}
	}

	var schema struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(submitDraftSchema), &schema); err != nil {
		t.Fatal(err)
	}
	desc := schema.Properties["summary"].Description
	if strings.Contains(desc, "建議怎麼做") || !strings.Contains(desc, "中性") {
		t.Errorf("summary description still invites proposal wording: %q", desc)
	}
}
