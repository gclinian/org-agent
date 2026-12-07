package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

// runDemo plays the complete product story against a running server and
// fails loudly if any step does not happen.
func runDemo(ctx context.Context, c *client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	boss := fs.String("boss", "mock-boss", "老闆的 mock 帳號")
	staff := fs.String("staff", "mock-xiaoming", "下屬的 mock 帳號")
	text := fs.String("text", "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。", "老闆交辦的內容")
	feedback := fs.String("feedback", "改成下週四早上", "下屬退回修改時的補充說明")
	voice := fs.Bool("voice", false, "以語音訊息交辦（走語音轉文字路徑）")
	skipReject := fs.Bool("skip-reject", false, "略過「退回修改」，直接核准第一版")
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
	// Everything the staff member received since the click (ack + closing notice).
	staffMsgs, staffLast, err := c.outbox(ctx, *staff, card.Seq, 3)
	if err != nil {
		return err
	}
	for _, m := range staffMsgs {
		printIncoming(out, m)
	}
	printIncoming(out, report)

	next("重複點擊「核准」（驗證冪等性：不會重複建立會議或重複回報）")
	if err := c.click(ctx, *staff, approve, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, "\n▶ %s 再次點擊［%s］\n", *staff, approve.Label)
	again, err := c.waitFor(ctx, *staff, max(staffLast, card.Seq), *timeout, isText)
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
