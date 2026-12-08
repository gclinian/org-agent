package service

import (
	"cmp"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
)

// Every user-facing string of the orchestrator lives in this file, written
// in Traditional Chinese as used in Taiwan. Terms are used consistently:
// 助理 (the AI agent), 承辦人 (the assignee who reviews the draft), 交辦主管
// (the assigner), 審批卡片 (the approval card), 交辦 (to dispatch work).

const (
	msgUnsupportedDefault = "抱歉，目前只看得懂文字與語音訊息，請改用文字或語音告訴我。"
	msgTaskNotFound       = "找不到這張審批卡片對應的任務，可能已被移除。如有疑問，請聯絡交辦主管。"
	msgPlanFailed         = "抱歉，我暫時無法處理這則訊息，請稍後再傳一次。"
	msgNothingToDispatch  = "我沒有看出需要交辦的工作。請告訴我要請哪位同仁做什麼事，例如：「請小明整理大安科技上季的報價」。"

	msgReasonDraftAttempts = "助理多次處理都沒有完成，已停止重試。"
	msgReasonDraftFailed   = "助理多次草擬失敗，已停止重試。"
	msgReasonExecuteFailed = "核准後的動作多次執行失敗，已停止重試。"
)

// taskRef renders a task for humans: 「標題」（#7F3A2B）.
func taskRef(t domain.Task) string {
	return fmt.Sprintf("「%s」（#%s）", t.Title, domain.ShortID(t.ID))
}

// joinParagraphs joins the non-empty parts with a blank line.
func joinParagraphs(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

func msgUnboundAccount(channel domain.ChannelType, externalUserID string) string {
	return fmt.Sprintf("您好！這個帳號尚未綁定員工身分，暫時無法使用助理。\n"+
		"請將以下資訊提供給系統管理員完成綁定：\n平台：%s\n帳號 ID：%s", channel, externalUserID)
}

func msgWelcome(e domain.Employee) string {
	if e.CanDispatch() {
		return fmt.Sprintf("%s您好，我是您的 AI 助理。\n"+
			"直接用文字或語音告訴我要交辦的事，例如：「請小明整理大安科技上季的報價，並約下週三下午開會」。"+
			"我會轉交給同仁的助理處理，經承辦人確認後再向您回報結果。", e.Name)
	}
	return fmt.Sprintf("%s您好，我是您的 AI 助理。\n"+
		"主管交辦的工作會先由我草擬，整理好後傳審批卡片給您；您核准後我才會執行，並向主管回報。", e.Name)
}

func msgNotAssignee(t domain.Task) string {
	return fmt.Sprintf("任務 #%s 不是交辦給您的，只有承辦人可以審批這張卡片。", domain.ShortID(t.ID))
}

func msgApprovalReceived(t domain.Task) string {
	return fmt.Sprintf("已收到您的核准，正在執行%s，完成後會通知您並向交辦主管回報。", taskRef(t))
}

func msgRedrafting(t domain.Task) string {
	return fmt.Sprintf("收到您的修改意見，助理正在重新草擬%s，稍後會送上新的審批卡片。", taskRef(t))
}

func msgAskForFeedback(t domain.Task) string {
	return fmt.Sprintf("已退回%s。請直接輸入需要修改的地方，例如：「改成下週四早上」，助理會依您的意見重新草擬。", taskRef(t))
}

// msgRedraftingWithNext acknowledges feedback taken for t while next, another
// of the sender's tasks, still waits for feedback: their next message goes
// to next.
func msgRedraftingWithNext(t, next domain.Task) string {
	return msgRedrafting(t) + fmt.Sprintf("\n另外，%s 也在等您的修改意見，您的下一則訊息會當成它的修改意見。", taskRef(next))
}

// msgAskForFeedbackBefore asks for the feedback of t, just rejected, while
// other, rejected earlier, also waits for feedback: the next message goes to
// t, and other is asked for afterwards.
func msgAskForFeedbackBefore(t, other domain.Task) string {
	return fmt.Sprintf("已退回%s。請直接輸入這張卡片需要修改的地方，例如：「改成下週四早上」，您的下一則訊息會當成它的修改意見。"+
		"\n%s 也在等您的修改意見，收到這張的意見後會再請您提供。", taskRef(t), taskRef(other))
}

// msgNoFeedbackAwaited answers feedback sent while none of the sender's
// tasks waits for it (for example typed after the reject button of an
// outdated card), listing the cards still waiting for their approval.
func msgNoFeedbackAwaited(waiting []domain.Task) string {
	var b strings.Builder
	b.WriteString("目前沒有任務在等您的修改意見，這則訊息沒有轉給助理。")
	if len(waiting) > 0 {
		fmt.Fprintf(&b, "\n\n以下任務正等待您審批；如需修改，請在最新的審批卡片上按「%s」：", domain.LabelReject)
		for _, t := range waiting {
			fmt.Fprintf(&b, "\n・%s第 %d 版", taskRef(t), t.Revision)
		}
	}
	return b.String()
}

// msgFeedbackEmpty asks again for feedback that arrived without content.
func msgFeedbackEmpty(t domain.Task) string {
	return fmt.Sprintf("沒有收到修改內容。%s正在等您的修改意見，請直接輸入需要修改的地方，例如：「改成下週四早上」。", taskRef(t))
}

// msgFeedbackStillWanted answers thanks or an acknowledgement (「好的」) sent
// while t waits for the sender's feedback: it is not taken as feedback, and
// the change is asked for again.
func msgFeedbackStillWanted(t domain.Task) string {
	return fmt.Sprintf("好的。%s還在等您的修改意見，請直接輸入需要修改的地方，例如：「改成下週四早上」。", taskRef(t))
}

// msgFeedbackStillPending reminds a supervisor, whose text was taken as a
// new instruction, that one of their own tasks still waits for feedback.
func msgFeedbackStillPending(t domain.Task) string {
	return fmt.Sprintf("提醒您：%s仍在等您的修改意見。如需補充，請在那張審批卡片上再按一次「%s」，再輸入修改意見。",
		taskRef(t), domain.LabelReject)
}

// msgRedraftInProgress answers text sent while the sender's task is being
// redrafted: the text is not added to the running redraft.
func msgRedraftInProgress(t domain.Task) string {
	return fmt.Sprintf("助理正在重新草擬%s，這則訊息不會併入這次修改。"+
		"請等新的審批卡片送達；如果還需要調整，請在新卡片上按「%s」並說明。", taskRef(t), domain.LabelReject)
}

// msgStaleAction explains why a click on a card changed nothing.
func msgStaleAction(t domain.Task, a domain.CardAction) string {
	ref := taskRef(t)
	switch t.Status {
	case domain.StatusApproved, domain.StatusCompleted:
		return fmt.Sprintf("%s已經核准過了，不需要重複操作。", ref)
	case domain.StatusWaitingApproval:
		if t.Revision != a.Revision {
			return fmt.Sprintf("這張卡片（第 %d 版）已過期，%s目前是第 %d 版，請使用最新的審批卡片操作。",
				a.Revision, ref, t.Revision)
		}
		return fmt.Sprintf("%s的狀態剛剛有變動，請再操作一次。", ref)
	case domain.StatusRevisionRequested:
		return fmt.Sprintf("%s已退回修改，請直接輸入您的修改意見，助理會依意見重新草擬並送上新的審批卡片。", ref)
	case domain.StatusDispatched, domain.StatusInProgress, domain.StatusRevising:
		return fmt.Sprintf("助理正在修改%s，新的審批卡片稍後送達。", ref)
	case domain.StatusFailed:
		return fmt.Sprintf("%s已終止，無法再操作。", ref)
	default:
		return fmt.Sprintf("%s目前的狀態是「%s」，這個操作沒有生效。", ref, t.Status.Label())
	}
}

// msgDispatchAck acknowledges every created task in one message. Its
// wording 「已交辦給…的助理處理」 is relied on by the supervisor agent's
// prompt to recognise requests that were already dispatched; keep it.
func msgDispatchAck(created []dispatched, unreachable []domain.Employee, agentReply string) string {
	var b strings.Builder
	b.WriteString("收到！\n")
	for _, d := range created {
		fmt.Fprintf(&b, "・已交辦給%s的助理處理：%s\n", d.assignee.Name, taskRef(d.task))
	}
	b.WriteString("助理整理好後會先請承辦人確認，確認後再向您回報結果。")
	return joinParagraphs(b.String(), unreachableNote(unreachable), agentReply)
}

// msgUnreachableAssignees answers a message whose every assignee is
// unreachable.
func msgUnreachableAssignees(unreachable []domain.Employee) string {
	return "這次沒有交辦任何工作。\n" + unreachableNote(unreachable)
}

// unreachableNote explains, per person, why a dispatch was not made. Being
// unbound is a lasting condition, so it says what has to change rather than
// "try again later".
func unreachableNote(unreachable []domain.Employee) string {
	if len(unreachable) == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range unreachable {
		fmt.Fprintf(&b, "・%s還沒有綁定可用的聊天帳號，助理聯絡不到，這項工作沒有交辦。\n", e.Name)
	}
	b.WriteString("請先請系統管理員完成帳號綁定，再重新交辦。")
	return b.String()
}

func msgStaffGuidance(waiting []domain.Task) string {
	var b strings.Builder
	b.WriteString("您好！目前沒有需要您補充修改意見的任務。主管交辦工作後，我會整理好並傳審批卡片給您。")
	if len(waiting) > 0 {
		b.WriteString("\n\n以下任務正等待您審批，請在審批卡片上操作：")
		for _, t := range waiting {
			fmt.Fprintf(&b, "\n・%s第 %d 版", taskRef(t), t.Revision)
		}
	}
	return b.String()
}

// msgClosingNotice is the assignee's notice that a task is closed. reported
// says whether the closing report reached the assigner; the notice never
// claims a report that was not delivered.
func msgClosingNotice(t domain.Task, assigner domain.Employee, reported bool) string {
	var b strings.Builder
	if t.Status == domain.StatusFailed {
		fmt.Fprintf(&b, "很抱歉，%s處理失敗，已終止。", taskRef(t))
		if t.FailureReason != "" {
			fmt.Fprintf(&b, "\n原因：%s", t.FailureReason)
		}
		if reported {
			fmt.Fprintf(&b, "\n已通知交辦主管%s。", assigner.Name)
		} else {
			fmt.Fprintf(&b, "\n結案回報無法送達交辦主管%s，請您直接告知。", assigner.Name)
		}
		return b.String()
	}
	fmt.Fprintf(&b, "%s已結案。", taskRef(t))
	if t.Result != nil && len(t.Result.Actions) > 0 {
		b.WriteString("\n已執行：")
		for _, a := range t.Result.Actions {
			fmt.Fprintf(&b, "\n・%s", cmp.Or(a.Summary, a.Tool))
		}
	}
	if reported {
		fmt.Fprintf(&b, "\n已同步回報給%s。", assigner.Name)
	} else {
		fmt.Fprintf(&b, "\n結案回報無法送達%s，請您直接告知。", assigner.Name)
	}
	return b.String()
}

// msgReasonCardUndeliverable is the failure reason of a task whose approval
// card could not reach the assignee in time.
func msgReasonCardUndeliverable(assignee domain.Employee) string {
	return fmt.Sprintf("審批卡片一直無法送達承辦人%s，已停止處理。請確認對方的聊天帳號可以收到訊息後，再重新交辦。", assignee.Name)
}

// msgActionRejectedFeedback is the text of the system feedback entry the
// service appends when an approved action turned out to be impossible as
// planned: 「核准後執行時發現原方案無法執行：<problem>」. The employee agent
// receives it as a system notice (it is stored with
// domain.FeedbackFromSystem) inside framing that tells the model what to
// do, and the new card quotes it under a "system notice" heading, so it
// only states what happened.
func msgActionRejectedFeedback(problem string) string {
	return "核准後執行時發現原方案無法執行：" + statedProblem(problem)
}

// msgActionRejected tells the assignee that their approval could not be
// carried out and a new card is coming.
func msgActionRejected(t domain.Task, problem string) string {
	return fmt.Sprintf("您核准的%s無法照原方案執行：%s\n助理會重新草擬，稍後送上新的審批卡片給您確認。",
		taskRef(t), statedProblem(problem))
}

// statedProblem is a tool's explanation of why an action cannot run, as a
// statement of fact ending in 「。」: a closing request addressed to whoever
// called the tool (「…，請改選其他時段。」) is dropped, because neither the
// assignee nor the card is the one to act on it. Only a request outside
// 「…」 quotes counts: a quoted meeting title such as 「部門週會，請準時出席」
// is kept whole, with the rest of the sentence.
func statedProblem(problem string) string {
	problem = strings.TrimSpace(problem)
	if i := requestClause(problem); i > 0 {
		problem = problem[:i]
	}
	return sentence(problem)
}

// requestClause returns the byte offset of the last 「，請」, 「。請」 or
// 「；請」 in s that is not inside 「…」 quotes, or -1.
func requestClause(s string) int {
	cut, depth := -1, 0
	for i, r := range s {
		switch r {
		case '「':
			depth++
		case '」':
			depth = max(depth-1, 0)
		case '，', '。', '；':
			if depth == 0 && strings.HasPrefix(s[i+utf8.RuneLen(r):], "請") {
				cut = i
			}
		}
	}
	return cut
}

// msgReasonActionRejected is the failure reason when an approved action was
// impossible after earlier actions of the same approval already ran.
func msgReasonActionRejected(done []string, action, problem string) string {
	return fmt.Sprintf("核准後已完成：%s；但「%s」無法執行：%s已停止處理，請確認後重新交辦剩下的部分。",
		strings.Join(done, "、"), action, statedProblem(problem))
}

// sentence trims s and ends it with a full-width full stop unless it already
// ends with sentence punctuation, so it can be followed directly by another
// sentence (Chinese puts no space between sentences).
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	if strings.ContainsRune("。！？.!?", r) {
		return s
	}
	return s + "。"
}

// maxQuotedRunes caps how much of a message is quoted back to its sender.
const maxQuotedRunes = 40

// msgEventAbandoned asks the sender of an event that could not be processed
// to send it again. It reports false for events nobody needs to redo.
func msgEventAbandoned(ev domain.IncomingEvent) (string, bool) {
	switch ev.Kind {
	case domain.EventText:
		text := strings.TrimSpace(ev.Text)
		if text == "" {
			break
		}
		if utf8.RuneCountInString(text) > maxQuotedRunes {
			text = string([]rune(text)[:maxQuotedRunes]) + "…"
		}
		return fmt.Sprintf("抱歉，您稍早傳來的訊息「%s」沒有處理成功，請再傳送一次。", text), true
	case domain.EventAction:
		return "抱歉，您稍早在審批卡片上的操作沒有處理成功，請在最新的審批卡片上再操作一次。", true
	case domain.EventFollow:
		return "", false
	}
	return "抱歉，您稍早傳來的訊息沒有處理成功，請再傳送一次。", true
}
