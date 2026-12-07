package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// noMeetingHint explains a demo run that scheduled nothing and how to get
// a clean calendar back. Meetings the assistant created are kept on purpose,
// so every run uses up one free slot of the demo assignee.
const noMeetingHint = "最可能的原因：示範下屬的行事曆在要求的時段已經沒有空檔（前幾次 demo 建立的會議會留在行事曆上，每跑一次就用掉一個時段）。\n" +
	"  ・docker compose：執行 make reset && make up 重設 demo 資料後再跑一次；\n" +
	"  ・make run-offline：重新啟動伺服器（記憶體資料會清空）後再跑一次。"

// runDemo plays the complete product story against a running server and
// fails loudly if any step does not happen, including when the approved task
// booked no meeting.
func runDemo(ctx context.Context, c *client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	boss := fs.String("boss", "mock-boss", "老闆的 mock 帳號")
	staff := fs.String("staff", "mock-xiaoming", "下屬的 mock 帳號")
	text := fs.String("text", "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。", "老闆交辦的內容")
	feedback := fs.String("feedback", "改成下週四早上", "下屬退回修改時的補充說明")
	voice := fs.Bool("voice", false, "以語音訊息交辦（文字直接當成轉寫結果，不經過語音轉文字）")
	skipReject := fs.Bool("skip-reject", false, "略過「退回修改」，直接核准第一版")
	expectMeeting := fs.Bool("expect-meeting", true, "要求結案時確實排定會議（自訂的交辦內容不需要開會時設為 false）")
	timeout := fs.Duration("timeout", 120*time.Second, "每個步驟的等待上限（真實 LLM 可能需要數十秒）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	after, err := c.lastSeq(ctx)
	if err != nil {
		return err
	}
	isCard := func(m outboxMessage) bool { return m.Kind == kindApprovalCard }
	isText := func(m outboxMessage) bool { return m.Kind == kindText }
	step := 0
	next := func(title string) { step++; banner(out, step, title) }

	next("老闆交辦任務")
	if err := c.sendText(ctx, *boss, *text, *voice); err != nil {
		return err
	}
	printOutgoing(out, *boss, *text, *voice)
	ack, err := c.waitFor(ctx, *boss, after, *timeout, isText)
	if err != nil {
		return fmt.Errorf("老闆沒有收到交辦確認：%w", err)
	}
	printIncoming(out, ack)
	if !strings.Contains(ack.Text, "已交辦給") {
		return fmt.Errorf("總管助理沒有派工（回覆內容不含「已交辦給」）。請確認交辦內容有提到下屬姓名")
	}

	next("下屬的助理查資料並送出審批卡片")
	card, err := c.waitFor(ctx, *staff, after, *timeout, isCard)
	if err != nil {
		return fmt.Errorf("下屬沒有收到審批卡片：%w", err)
	}
	printIncoming(out, card)

	if !*skipReject {
		next("下屬點擊「退回修改」並補充說明")
		reject, ok := card.action("reject")
		if !ok {
			return fmt.Errorf("審批卡片缺少「退回修改」按鈕")
		}
		if err := c.click(ctx, *staff, reject, ""); err != nil {
			return err
		}
		fmt.Fprintf(out, "\n▶ %s 點擊［%s］\n", *staff, reject.Label)
		prompt, err := c.waitFor(ctx, *staff, card.Seq, *timeout, isText)
		if err != nil {
			return fmt.Errorf("退回後沒有收到輸入提示：%w", err)
		}
		printIncoming(out, prompt)

		if err := c.sendText(ctx, *staff, *feedback, false); err != nil {
			return err
		}
		printOutgoing(out, *staff, *feedback, false)

		next("助理依回饋重新草擬，再次送出審批卡片")
		revised, err := c.waitFor(ctx, *staff, prompt.Seq, *timeout, func(m outboxMessage) bool {
			if m.Kind == kindText {
				printIncoming(out, m)
			}
			return isCard(m) && m.revision() > card.revision()
		})
		if err != nil {
			return fmt.Errorf("沒有收到重擬後的審批卡片：%w", err)
		}
		printIncoming(out, revised)
		card = revised
		if *expectMeeting {
			slot := card.proposedMeeting()
			if slot == nil {
				return fmt.Errorf("重擬後的審批卡片沒有提出會議時段，demo 停在核准之前。\n%s", noMeetingHint)
			}
			narrateRevisedSlot(out, *feedback, slot)
		}
	} else if *expectMeeting && card.proposedMeeting() == nil {
		return fmt.Errorf("審批卡片沒有提出會議時段，demo 停在核准之前。\n%s", noMeetingHint)
	}

	next("下屬點擊「核准並回報老闆」")
	approve, ok := card.action("approve")
	if !ok {
		return fmt.Errorf("審批卡片缺少「核准」按鈕")
	}
	if err := c.click(ctx, *staff, approve, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n▶ %s 點擊［%s］\n", *staff, approve.Label)

	report, err := c.waitFor(ctx, *boss, ack.Seq, *timeout, func(m outboxMessage) bool { return m.Kind == kindTaskReport })
	if err != nil {
		return fmt.Errorf("老闆沒有收到結案回報：%w", err)
	}
	// Everything the staff member received since the click, up to the
	// closing notice, which is sent after the boss's report.
	var staffMsgs []outboxMessage
	closing, err := c.waitFor(ctx, *staff, card.Seq, *timeout, func(m outboxMessage) bool {
		if isClosingNotice(m) {
			return true
		}
		staffMsgs = append(staffMsgs, m)
		return false
	})
	if err != nil {
		return fmt.Errorf("下屬沒有收到結案通知：%w", err)
	}
	for _, m := range staffMsgs {
		printIncoming(out, m)
	}
	printIncoming(out, closing)
	printIncoming(out, report)
	if *expectMeeting {
		if err := checkMeetingBooked(report); err != nil {
			return err
		}
	}

	next("重複點擊「核准」（驗證冪等性：不會重複建立會議或重複回報）")
	if err := c.click(ctx, *staff, approve, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n▶ %s 再次點擊［%s］\n", *staff, approve.Label)
	// The answer to the click is a plain text without an idempotency key;
	// keyed messages are deliveries of the task itself.
	again, err := c.waitFor(ctx, *staff, closing.Seq, *timeout, func(m outboxMessage) bool {
		return isText(m) && m.IdempotencyKey == ""
	})
	if err != nil {
		return fmt.Errorf("重複點擊後沒有收到提示：%w", err)
	}
	printIncoming(out, again)
	// The boss must NOT receive a second report.
	dup, _, err := c.outbox(ctx, *boss, report.Seq, 2)
	if err != nil {
		return err
	}
	for _, m := range dup {
		if m.Kind == kindTaskReport {
			return fmt.Errorf("冪等性失敗：老闆收到了第二份結案回報")
		}
	}

	fmt.Fprintf(out, "\n✅ Demo 完成：任務 %s 已結案，老闆收到 1 份回報，重複點擊未造成重複執行。\n", shortID(approve.TaskID))
	return nil
}

// isClosingNotice reports whether m is the assignee's closing notice.
func isClosingNotice(m outboxMessage) bool {
	return strings.HasSuffix(m.IdempotencyKey, ":closing-notice")
}

// checkMeetingBooked fails unless the closing report says a meeting was
// written to the calendar.
func checkMeetingBooked(report outboxMessage) error {
	if report.Report != nil {
		if report.Report.Meeting != nil {
			return nil
		}
		return fmt.Errorf("結案回報裡沒有排定的會議（任務狀態 %s），這次 demo 沒有建立任何會議。\n%s", report.Report.Status, noMeetingHint)
	}
	if strings.Contains(report.Text, "已排定會議") {
		return nil
	}
	return errors.New("結案回報裡沒有「已排定會議」，這次 demo 沒有建立任何會議。\n" + noMeetingHint)
}

// narrateRevisedSlot tells the viewer which slot the revised card proposes.
// When the reviewer asked for Thursday morning and the assistant had to
// offer another slot (that morning is already booked), it says so instead of
// letting the run look as if the request had been met.
func narrateRevisedSlot(out io.Writer, feedback string, slot *meetingSlot) {
	start, end := slot.Start, slot.End
	if loc := demoLocation(); loc != nil {
		start, end = start.In(loc), end.In(loc)
	}
	when := fmt.Sprintf("%s（%s）%s–%s", start.Format("1/2"), weekdayZH[start.Weekday()], start.Format("15:04"), end.Format("15:04"))
	asksThursdayMorning := strings.Contains(feedback, "週四早上") || strings.Contains(feedback, "星期四早上")
	if asksThursdayMorning && (start.Weekday() != time.Thursday || start.Hour() >= 12) {
		fmt.Fprintf(out, "\nℹ 下週四早上已經沒有空檔，助理改提最近的可用時段：%s。demo 繼續以這個時段核准。\n", when)
		return
	}
	fmt.Fprintf(out, "\nℹ 重擬後提出的會議時段：%s\n", when)
}

var weekdayZH = [...]string{"日", "一", "二", "三", "四", "五", "六"}

// demoLocation is the time zone slots are shown in: APP_TIMEZONE as the
// server reads it, Asia/Taipei by default. It returns nil when the zone
// cannot be loaded; the slot's own offset is used then.
func demoLocation() *time.Location {
	name := os.Getenv("APP_TIMEZONE")
	if name == "" {
		name = "Asia/Taipei"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil
	}
	return loc
}
