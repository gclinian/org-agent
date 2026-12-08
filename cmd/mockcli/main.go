// Command mockcli drives a running org-agent server through its mock channel,
// so the whole product can be exercised before LINE is configured:
//
//	mockcli demo                       # scripted end-to-end walkthrough
//	mockcli chat -as mock-boss         # interactive session as one user
//	mockcli send -as mock-boss "..."   # one message
//	mockcli outbox -as mock-xiaoming   # what the bot sent
//
// It talks plain HTTP: POST /webhooks/mock for inbound events and
// GET /mock/outbox to read what the bot sent back.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gclinian/org-agent/internal/config"
)

const usage = `mockcli — 免 LINE 的本機測試工具（透過 mock channel 驅動 org-agent）

用法：
  mockcli [全域選項] <指令> [指令選項]

全域選項：
  -url string     服務位址（預設取自環境變數 ORG_AGENT_URL；否則依 HTTP_ADDR 的埠號
                  連到 http://localhost:<埠號>，HTTP_ADDR 指定 [::1] 這類 127.0.0.1 以外的
                  本機位址時連到該位址；都沒有時為 http://localhost:8080）
  -token string   MOCK_CHANNEL_TOKEN（預設取自環境變數 MOCK_CHANNEL_TOKEN）

目前目錄下的 .env 會和伺服器一樣自動讀取（已設定的環境變數優先），
所以 cp .env.example .env 之後不需要另外指定 -url 或 -token。

伺服器必須啟用 mock channel：make run-offline 一定會啟用；一般啟動時，
.env 設定了 LINE 或 APP_ENV=production 就預設關閉（要和 LINE 同時使用需
MOCK_CHANNEL_ENABLED=true 加上 MOCK_CHANNEL_TOKEN）。

指令：
  demo      自動跑完整劇本：老闆派工 → 助理查資料 → 審批卡片 → 退回修改 → 重擬 → 核准 → 回報
  chat      以某個使用者的身分互動（-as mock-boss | mock-xiaoming | ...）
  send      傳送一則訊息：mockcli send -as mock-boss "幫我叫小明..."
  approve   點擊最新審批卡片的「核准」：mockcli approve -as mock-xiaoming
  reject    點擊最新審批卡片的「退回修改」：mockcli reject -as mock-xiaoming [-comment "..."]
  outbox    列出 Bot 傳給某使用者的訊息：mockcli outbox -as mock-xiaoming

內建測試帳號：mock-boss（林志豪 總經理）、mock-xiaoming（王小明）、mock-xiaohua（陳小華）、
              mock-meiling（張美玲 財務經理）、mock-ajie（李志傑）
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "錯誤：", err)
		os.Exit(1)
	}
}

// loadDotEnv applies a .env file the way the server does (config.LoadDotEnv:
// variables already set in the environment win, a missing file is fine), so
// the MOCK_CHANNEL_TOKEN and HTTP_ADDR the server was started with are found
// without repeating them on the command line. A malformed file only warns.
func loadDotEnv(path string, stderr io.Writer) {
	if _, err := config.LoadDotEnv(path); err != nil {
		fmt.Fprintln(stderr, "警告：無法讀取 .env：", err)
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// defaultURL is ORG_AGENT_URL, else the local server on HTTP_ADDR's port,
// else http://localhost:8080. An HTTP_ADDR the server would refuse
// (config.ValidListenAddr) is not used: `make run-offline` falls back to
// port 8080 for it as well. The host is localhost, which always reaches
// 127.0.0.1; another loopback address ([::1], 127.0.0.2) is dialled as
// written, because localhost need not resolve to it.
func defaultURL() string {
	if v := envOr("ORG_AGENT_URL", ""); v != "" {
		return v
	}
	if addr := envOr("HTTP_ADDR", ""); config.ValidListenAddr(addr) {
		if listen, port, err := net.SplitHostPort(addr); err == nil {
			host := "localhost"
			if ip, err := netip.ParseAddr(listen); err == nil {
				if ip = ip.WithZone("").Unmap(); ip.IsLoopback() && ip != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
					host = ip.String()
				}
			}
			return "http://" + net.JoinHostPort(host, port)
		}
	}
	return "http://localhost:8080"
}

// appPortHint is added to a refused connection to the default URL base: under
// docker compose the host port is APP_PORT, which mockcli does not use on its
// own (HTTP_ADDR is the port inside the container). It is empty when
// APP_PORT is unset, not a port, or the port base already uses.
func appPortHint(base, appPort string) string {
	port, err := strconv.Atoi(strings.TrimSpace(appPort))
	if err != nil || port < 1 || port > 65535 {
		return ""
	}
	if u, err := url.Parse(base); err == nil {
		basePort := u.Port()
		if basePort == "" && u.Scheme == "http" {
			basePort = "80"
		}
		if basePort == strconv.Itoa(port) {
			return ""
		}
	}
	target := fmt.Sprintf("http://localhost:%d", port)
	return fmt.Sprintf("如果服務是用 docker compose 啟動的，對外的埠是 APP_PORT=%d：請加上 -url %s（或 make demo BASE_URL=%s）。", port, target, target)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	loadDotEnv(".env", os.Stderr)
	global := flag.NewFlagSet("mockcli", flag.ContinueOnError)
	global.SetOutput(stdout)
	global.Usage = func() { fmt.Fprint(stdout, usage) }
	baseURL := global.String("url", defaultURL(), "")
	token := global.String("token", envOr("MOCK_CHANNEL_TOKEN", ""), "")
	if err := global.Parse(args); err != nil {
		return err
	}
	if global.NArg() == 0 {
		fmt.Fprint(stdout, usage)
		return nil
	}
	c := newClient(*baseURL, *token)
	urlGiven := envOr("ORG_AGENT_URL", "") != ""
	global.Visit(func(f *flag.Flag) { urlGiven = urlGiven || f.Name == "url" })
	if !urlGiven {
		c.refusedHint = appPortHint(c.base, envOr("APP_PORT", ""))
	}
	cmd, rest := global.Arg(0), global.Args()[1:]

	switch cmd {
	case "demo":
		return runDemo(ctx, c, rest, stdout)
	case "chat":
		return runChat(ctx, c, rest, stdin, stdout)
	case "send":
		return runSend(ctx, c, rest, stdout)
	case "approve", "reject":
		return runClick(ctx, c, cmd, rest, stdout)
	case "outbox":
		return runOutbox(ctx, c, rest, stdout)
	case "help":
		fmt.Fprint(stdout, usage)
		return nil
	default:
		return fmt.Errorf("未知的指令 %q（執行 mockcli help 查看用法）", cmd)
	}
}

// ---- send / approve / reject / outbox ---------------------------------------

// voiceFlagHelp describes -voice: the mock channel takes the text of a
// voice event without audio as its transcription, so speech-to-text is not
// exercised.
const voiceFlagHelp = "模擬語音訊息：文字直接當成轉寫結果，不經過語音轉文字（STT）；要測試 STT 請用 make preflight，或在 /webhooks/mock 送 audio_base64"

func runSend(ctx context.Context, c *client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	as := fs.String("as", "mock-boss", "傳送者的 mock 帳號")
	voice := fs.Bool("voice", false, voiceFlagHelp)
	wait := fs.Duration("wait", 0, "傳送後等待 Bot 回覆的時間，例如 30s（0 = 不等待）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" {
		return errors.New("請提供訊息內容，例如：mockcli send -as mock-boss \"幫我叫小明查報價\"")
	}
	after, err := c.lastSeq(ctx)
	if err != nil {
		return err
	}
	if err := c.sendText(ctx, *as, text, *voice); err != nil {
		return err
	}
	printOutgoing(out, *as, text, *voice)
	if *wait <= 0 {
		return nil
	}
	return follow(ctx, c, *as, after, *wait, out)
}

func runClick(ctx context.Context, c *client, kind string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(kind, flag.ContinueOnError)
	as := fs.String("as", "mock-xiaoming", "點擊者的 mock 帳號")
	comment := fs.String("comment", "", "（僅 reject）連同點擊一併送出的修改意見")
	wait := fs.Duration("wait", 30*time.Second, "點擊後等待 Bot 回覆的時間（0 = 不等待）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	msgs, last, err := c.outbox(ctx, *as, 0, 0)
	if err != nil {
		return err
	}
	card := latestCard(msgs)
	if card == nil {
		return fmt.Errorf("%s 目前沒有收到任何審批卡片", *as)
	}
	act, ok := card.action(kind)
	if !ok {
		return fmt.Errorf("最新的卡片沒有「%s」按鈕", kind)
	}
	if err := c.click(ctx, *as, act, *comment); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s 點擊了［%s］（任務 %s・第 %d 版）\n", *as, act.Label, shortID(act.TaskID), act.Revision)
	if *wait <= 0 {
		return nil
	}
	return follow(ctx, c, *as, last, *wait, out)
}

func runOutbox(ctx context.Context, c *client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("outbox", flag.ContinueOnError)
	as := fs.String("as", "", "只看某個 mock 帳號收到的訊息（留空 = 全部）")
	after := fs.Int64("after", 0, "只列出序號大於此值的訊息")
	if err := fs.Parse(args); err != nil {
		return err
	}
	msgs, _, err := c.outbox(ctx, *as, *after, 0)
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		fmt.Fprintln(out, "（沒有訊息）")
		return nil
	}
	for _, m := range msgs {
		printIncoming(out, m)
	}
	return nil
}

// follow prints everything the bot sends to user for up to d, returning once
// the stream has been quiet for a moment after at least one message.
func follow(ctx context.Context, c *client, user string, after int64, d time.Duration, out io.Writer) error {
	deadline := time.Now().Add(d)
	got := false
	for time.Now().Before(deadline) {
		wait := 2
		if !got {
			wait = int(min(time.Until(deadline), 25*time.Second).Seconds())
		}
		msgs, _, err := c.outbox(ctx, user, after, max(wait, 1))
		if err != nil {
			return err
		}
		if len(msgs) == 0 && got {
			return nil
		}
		for _, m := range msgs {
			printIncoming(out, m)
			after = m.Seq
			got = true
		}
	}
	if !got {
		fmt.Fprintln(out, "（等待逾時，Bot 沒有回覆；可用 mockcli outbox 稍後再查）")
	}
	return nil
}

// ---- chat -------------------------------------------------------------------

const chatHelp = `直接輸入文字即可傳送訊息。指令：
  /approve            點擊最新審批卡片的「核准並回報老闆」
  /reject [意見]      點擊「退回修改」；可直接附上修改意見
  /voice <內容>       模擬語音訊息（內容直接當成轉寫結果，不經過語音轉文字）
  /help               顯示本說明
  /quit               離開
`

func runChat(ctx context.Context, c *client, args []string, stdin io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	as := fs.String("as", "mock-boss", "要扮演的 mock 帳號")
	if err := fs.Parse(args); err != nil {
		return err
	}
	after, err := c.lastSeq(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "已連線到 %s，目前身分：%s\n%s\n", c.base, *as, chatHelp)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Printer: long-polls the outbox and remembers the newest card.
	cards := make(chan outboxMessage, 16)
	go func() {
		for ctx.Err() == nil {
			msgs, _, err := c.outbox(ctx, *as, after, 25)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				fmt.Fprintln(out, "（讀取訊息失敗，3 秒後重試：", err, "）")
				select {
				case <-ctx.Done():
					return
				case <-time.After(3 * time.Second):
				}
				continue
			}
			for _, m := range msgs {
				printIncoming(out, m)
				after = m.Seq
				if m.Kind == kindApprovalCard {
					select {
					case cards <- m:
					default:
					}
				}
			}
		}
	}()

	var lastCard *outboxMessage
	drainCards := func() {
		for {
			select {
			case m := <-cards:
				lastCard = &m
			default:
				return
			}
		}
	}

	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		var line string
		var ok bool
		select {
		case <-ctx.Done():
			return nil
		case line, ok = <-lines:
			if !ok {
				return nil
			}
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		drainCards()
		cmd, arg, _ := strings.Cut(line, " ")
		arg = strings.TrimSpace(arg)
		var err error
		switch {
		case cmd == "/quit" || cmd == "/exit":
			return nil
		case cmd == "/help":
			fmt.Fprint(out, chatHelp)
		case cmd == "/approve" || cmd == "/reject":
			if lastCard == nil {
				// The card may have been sent before this session started.
				if msgs, _, e := c.outbox(ctx, *as, 0, 0); e == nil {
					lastCard = latestCard(msgs)
				}
			}
			if lastCard == nil {
				fmt.Fprintln(out, "（目前沒有審批卡片）")
				continue
			}
			act, found := lastCard.action(strings.TrimPrefix(cmd, "/"))
			if !found {
				fmt.Fprintln(out, "（這張卡片沒有該按鈕）")
				continue
			}
			err = c.click(ctx, *as, act, arg)
		case cmd == "/voice":
			if arg == "" {
				fmt.Fprintln(out, "用法：/voice <語音內容>")
				continue
			}
			err = c.sendText(ctx, *as, arg, true)
		case strings.HasPrefix(cmd, "/"):
			fmt.Fprintln(out, "未知的指令，輸入 /help 查看說明")
		default:
			err = c.sendText(ctx, *as, line, false)
		}
		if err != nil {
			fmt.Fprintln(out, "（傳送失敗：", err, "）")
		}
	}
}
