package service

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/gclinian/org-agent/internal/domain"
)

// Every user-facing string of the orchestrator lives in this file, written
// in Traditional Chinese as used in Taiwan.

const (
	msgUnsupportedDefault = "抱歉，目前只看得懂文字與語音訊息，請改用文字或語音告訴我。"
	msgTaskNotFound       = "找不到這張卡片對應的任務，可能已被移除。如有疑問請聯絡交辦主管。"
	msgPlanFailed         = "抱歉，我暫時無法處理這則訊息，請稍後再試一次。"
	msgNothingToDispatch  = "我沒有看出需要交辦的工作。請告訴我要請哪位同仁做什麼事，例如：「請小明整理大安科技上季的報價」。"

	msgReasonDraftAttempts = "助理多次處理逾時，已停止重試。"
	msgReasonDraftFailed   = "助理多次草擬失敗，已停止重試。"
	msgReasonExecuteFailed = "核准後的動作多次執行失敗，已停止重試。"
)

// taskRef renders a task for humans: 「標題」（#7F3A2B）.
func taskRef(t domain.Task) string {
	return fmt.Sprintf("「%s」（#%s）", t.Title, domain.ShortID(t.ID))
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

// msgDispatchAck acknowledges every created task in one message.
func msgDispatchAck(created []dispatched, agentReply string) string {
	var b strings.Builder
	b.WriteString("收到！\n")
	for _, d := range created {
		fmt.Fprintf(&b, "・已交辦給%s的助理處理：%s\n", d.assignee.Name, taskRef(d.task))
	}
	b.WriteString("助理整理好後會先請承辦人確認，確認後再向您回報結果。")
	if reply := strings.TrimSpace(agentReply); reply != "" {
		b.WriteString("\n\n" + reply)
	}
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

// msgClosingNotice is the assignee's notice that a task is closed.
func msgClosingNotice(t domain.Task, assigner domain.Employee) string {
	var b strings.Builder
	if t.Status == domain.StatusFailed {
		fmt.Fprintf(&b, "很抱歉，%s處理失敗，已終止。", taskRef(t))
		if t.FailureReason != "" {
			fmt.Fprintf(&b, "\n原因：%s", t.FailureReason)
		}
		fmt.Fprintf(&b, "\n已通知交辦主管%s。", assigner.Name)
		return b.String()
	}
	fmt.Fprintf(&b, "%s已結案。", taskRef(t))
	if t.Result != nil && len(t.Result.Actions) > 0 {
		b.WriteString("\n已執行：")
		for _, a := range t.Result.Actions {
			fmt.Fprintf(&b, "\n・%s", cmp.Or(a.Summary, a.Tool))
		}
	}
	fmt.Fprintf(&b, "\n已同步回報給%s。", assigner.Name)
	return b.String()
}
