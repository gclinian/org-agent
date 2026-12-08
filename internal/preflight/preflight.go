// Package preflight implements `org-agent preflight`: one command that
// proves, before a live demo, that the operator's .env works against the
// real outside world — the database, the LLM provider's tool calling, its
// speech-to-text with a LINE-style M4A voice message, and the LINE
// Messaging API.
//
// It loads .env and the configuration exactly like the server, prints one
// zh-TW line per check (✅ pass, ⚠️ warning, ❌ failure with a hint) and
// exits 0 only when nothing failed. It never starts the HTTP server, the
// event bus or the reconciler, and it modifies no data: the database is
// read in a READ ONLY transaction (pending migrations are reported, not
// applied), and the LINE calls are read-only.
package preflight

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/line"
	"github.com/gclinian/org-agent/internal/adapters/llm"
	"github.com/gclinian/org-agent/internal/app"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/ports"
)

// DefaultTimeout bounds the whole run.
const DefaultTimeout = 2 * time.Minute

const usage = `用法：org-agent preflight [選項]

依照伺服器相同的方式讀取 .env 與環境變數，實際連線檢查：
  1. 設定摘要（不顯示任何金鑰）
  2. 資料庫連線與待套用的 migration（唯讀，不寫入任何資料）
  3. LLM 工具呼叫往返（與 agent 使用的方式相同）
  4. 語音轉文字（內建一段 LINE 格式的 M4A 錄音，或 -audio 指定的檔案）
  5. LINE Messaging API（Bot 資訊、Webhook 設定、demo 帳號是否已加好友）
全部沒有失敗時結束碼為 0。

選項：
`

// Status is the outcome of one check.
type Status int

// Outcomes, in increasing severity.
const (
	Pass Status = iota
	Warn
	Fail
)

// Symbol is the status as printed.
func (s Status) Symbol() string {
	switch s {
	case Pass:
		return "✅"
	case Warn:
		return "⚠️"
	default:
		return "❌"
	}
}

// Result is one printed line plus, for warnings and failures, hints.
type Result struct {
	Status Status
	// Title names the check, Detail says what was found.
	Title  string
	Detail string
	// Hints are concrete next steps, printed indented below the line.
	Hints []string
}

func pass(title, format string, args ...any) Result {
	return Result{Status: Pass, Title: title, Detail: fmt.Sprintf(format, args...)}
}

func warn(title, detail string, hints ...string) Result {
	return Result{Status: Warn, Title: title, Detail: detail, Hints: hints}
}

func fail(title, detail string, hints ...string) Result {
	return Result{Status: Fail, Title: title, Detail: detail, Hints: hints}
}

// LINEAPI is the read-only part of the LINE adapter the check uses.
type LINEAPI interface {
	BotInfo(ctx context.Context) (line.BotInfo, error)
	WebhookInfo(ctx context.Context) (line.WebhookInfo, error)
	FriendName(ctx context.Context, userID string) (string, error)
}

// Checker runs the checks. Zero-valued dependencies are built from Config
// the way the server builds them; tests set fakes.
type Checker struct {
	Config config.Config

	SkipLLM, SkipSTT, SkipLINE bool
	// Audio replaces the embedded sample; AudioName and AudioType are then
	// its file name and content type.
	Audio     []byte
	AudioName string
	AudioType string

	// LLM is the model (nil: the real client for Config.LLM).
	LLM ports.LLMProvider
	// LINE is the LINE API (nil: a real adapter when LINE is configured).
	LINE LINEAPI
	// Storage inspects the database (nil: inspectStorage).
	Storage func(ctx context.Context, cfg config.Config) []Result
	// Logger receives the adapters' logs (nil: discarded).
	Logger *slog.Logger
}

// Report counts the outcomes of a run.
type Report struct {
	Passed, Warnings, Failures int
}

// Run performs every check in order, printing each result to out as soon
// as it is known.
func (c *Checker) Run(ctx context.Context, out io.Writer) Report {
	log := c.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var rep Report
	redact := newRedactor(c.Config)
	emit := func(rs ...Result) {
		for _, r := range rs {
			printResult(out, redact.result(r))
			switch r.Status {
			case Pass:
				rep.Passed++
			case Warn:
				rep.Warnings++
			default:
				rep.Failures++
			}
		}
	}

	cfg := c.Config
	model := c.LLM
	var modelErr error
	if model == nil && cfg.LLM.Provider == config.LLMOpenAI {
		var client *llm.Client
		client, modelErr = llm.New(app.LLMClientConfig(cfg.LLM, log))
		if modelErr == nil {
			model = client
		}
	}

	emit(checkConfig(cfg, model))

	storage := c.Storage
	if storage == nil {
		storage = inspectStorage
	}
	emit(storage(ctx, cfg)...)

	switch {
	case cfg.LLM.Provider == config.LLMMock:
		emit(warn("LLM 工具呼叫", "略過：LLM_PROVIDER=mock 是離線的規則式模擬，不會連線到任何模型",
			"正式 demo 前請設定 LLM_PROVIDER=openai、LLM_BASE_URL、LLM_API_KEY 與 LLM_MODEL 後再跑一次"))
	case c.SkipLLM:
		emit(warn("LLM 工具呼叫", "略過（-skip-llm）"))
	case modelErr != nil:
		emit(fail("LLM 工具呼叫", "無法建立 LLM client："+modelErr.Error(), "檢查 LLM_BASE_URL、LLM_MODEL 與 STT_MODE"))
	default:
		emit(checkToolCalling(ctx, cfg.LLM, model))
	}

	switch {
	case cfg.LLM.Provider == config.LLMMock:
		emit(warn("語音轉文字", "略過：離線 mock LLM 不會轉錄語音，語音訊息會收到「請改用文字」的提示"))
	case c.SkipSTT:
		emit(warn("語音轉文字", "略過（-skip-stt）"))
	case modelErr != nil:
		emit(fail("語音轉文字", "無法建立 LLM client："+modelErr.Error()))
	default:
		audio, name, typ := sampleM4A, lineVoiceFilename, lineVoiceContentType
		if c.Audio != nil {
			audio, name, typ = c.Audio, c.AudioName, c.AudioType
		}
		emit(checkSpeechToText(ctx, cfg.LLM, model, audio, name, typ))
	}

	switch {
	case !cfg.LINE.Enabled():
		emit(warn("LINE", "未設定（LINE_CHANNEL_SECRET / LINE_CHANNEL_ACCESS_TOKEN 為空），只能用 mock channel 測試",
			"要用 LINE demo 時，請從 LINE Developers Console 的 Messaging API channel 填入這兩個值"))
	case c.SkipLINE:
		emit(warn("LINE", "略過（-skip-line）"))
	default:
		api := c.LINE
		if api == nil {
			adapter, err := line.New(line.Config{
				ChannelSecret: cfg.LINE.ChannelSecret, ChannelAccessToken: cfg.LINE.ChannelAccessToken, Logger: log,
			})
			if err != nil {
				emit(fail("LINE", "無法建立 LINE adapter："+err.Error()))
				break
			}
			api = adapter
		}
		emit(checkLINE(ctx, cfg, api)...)
	}
	return rep
}

func printResult(out io.Writer, r Result) {
	fmt.Fprintf(out, "%s %s：%s\n", r.Status.Symbol(), r.Title, r.Detail)
	for _, h := range r.Hints {
		fmt.Fprintf(out, "   → %s\n", h)
	}
}

// Main runs the subcommand with args (after "preflight") and returns the
// process exit code: 0 when nothing failed, 1 when a check failed or the
// configuration is invalid, 2 for bad flags.
func Main(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	skipLLM := fs.Bool("skip-llm", false, "略過 LLM 工具呼叫檢查")
	skipSTT := fs.Bool("skip-stt", false, "略過語音轉文字檢查")
	skipLINE := fs.Bool("skip-line", false, "略過 LINE 檢查")
	audioPath := fs.String("audio", "", "用自己的錄音檔取代內建的 M4A 範例（例如 my-voice.m4a）")
	timeout := fs.Duration("timeout", DefaultTimeout, "整體逾時")
	verbose := fs.Bool("v", false, "把 adapter 的記錄輸出到 stderr")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "preflight 不接受參數：%q\n", fs.Args())
		return 2
	}

	var (
		audio                []byte
		audioName, audioMIME string
	)
	if *audioPath != "" {
		data, err := os.ReadFile(*audioPath)
		if err != nil {
			fmt.Fprintln(stderr, "無法讀取 -audio 檔案：", err)
			return 2
		}
		audio, audioName, audioMIME = data, filepath.Base(*audioPath), audioType(*audioPath)
	}

	if _, err := config.LoadDotEnv(".env"); err != nil {
		printResult(stdout, fail("設定", ".env 的格式有誤：伺服器（make run）不會啟動，docker compose 則可能把這一行讀成別的值：\n"+err.Error(),
			"修正訊息指出的那一行（每行一個 KEY=VALUE；值裡有 $、\\ 或雙引號時請用單引號包起來）"))
		return 1
	}
	cfg, err := config.Load()
	if err != nil {
		printResult(stdout, fail("設定", "設定有誤，伺服器也無法啟動：\n"+err.Error(), "依上面的訊息修正 .env 或環境變數（參考 .env.example）"))
		return 1
	}

	c := &Checker{Config: cfg, SkipLLM: *skipLLM, SkipSTT: *skipSTT, SkipLINE: *skipLINE}
	if *verbose {
		c.Logger = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	c.Audio, c.AudioName, c.AudioType = audio, audioName, audioMIME

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	fmt.Fprintln(stdout, "org-agent preflight：依 .env 檢查外部服務（不啟動伺服器、不修改資料）")
	rep := c.Run(ctx, stdout)
	fmt.Fprintf(stdout, "\n結果：%d 項通過、%d 項警告、%d 項失敗\n", rep.Passed, rep.Warnings, rep.Failures)
	if rep.Failures > 0 {
		return 1
	}
	return 0
}

// audioType is the content type for an audio file name: what LINE would
// send for .m4a, else the system's guess.
func audioType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".m4a":
		return lineVoiceContentType
	}
	if t := mime.TypeByExtension(ext); t != "" {
		if mt, _, err := mime.ParseMediaType(t); err == nil {
			return mt
		}
	}
	return "application/octet-stream"
}
