package preflight

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/adapters/channel/line"
	"github.com/gclinian/org-agent/internal/adapters/llm"
	"github.com/gclinian/org-agent/internal/app"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// sampleM4A is a 7-second voice message used to prove speech-to-text: the
// sentence 「幫我叫小明查一下大安科技上季的報價」, synthesised with espeak-ng
// (Mandarin voice) and encoded with ffmpeg as AAC-LC, 16 kHz, mono, in an
// MP4 (.m4a) container — the container and codec of LINE voice messages.
// A synthetic voice may be transcribed imperfectly; what the check proves
// is that the provider accepts M4A and returns text.
//
//go:embed sample.m4a
var sampleM4A []byte

// The file name and content type the LINE adapter passes to the
// transcriber for a voice message (internal/adapters/channel/line,
// voiceFilename and its default content type).
const (
	lineVoiceFilename    = "voice.m4a"
	lineVoiceContentType = "audio/m4a"
)

// geminiHost is Google's Generative Language API.
const geminiHost = "generativelanguage.googleapis.com"

// hostOf returns the lower-case host of a base URL ("" when unparsable).
func hostOf(base string) string {
	if u, err := url.Parse(base); err == nil {
		return strings.ToLower(u.Hostname())
	}
	return ""
}

// sttMode is the resolved speech-to-text mode of model, or "" when it does
// not report one.
func sttMode(model ports.LLMProvider) string {
	if r, ok := model.(interface{ STTMode() string }); ok {
		return r.STTMode()
	}
	return ""
}

// ---- 1. configuration ------------------------------------------------------

// checkConfig summarises the configuration without any secret.
func checkConfig(cfg config.Config, model ports.LLMProvider) Result {
	var parts []string
	switch cfg.LLM.Provider {
	case config.LLMMock:
		parts = append(parts, "LLM=離線 mock")
	default:
		effort := cfg.LLM.ReasoningEffort
		if effort == "" {
			effort = "（不送）"
		}
		parts = append(parts,
			"LLM="+hostOf(cfg.LLM.BaseURL),
			"模型="+cfg.LLM.Model,
			"reasoning_effort="+effort)
		mode := sttMode(model)
		if mode == "" {
			mode = cfg.LLM.STTMode
		}
		stt := "語音=" + mode
		if mode != config.STTModeOff {
			base := cfg.LLM.STTBaseURL
			if base == "" {
				base = cfg.LLM.BaseURL
			}
			stt += "/" + strings.TrimSpace(cfg.LLM.STTModel) + "@" + hostOf(base)
		}
		parts = append(parts, stt)
	}
	var channels []string
	if cfg.LINE.Enabled() {
		channels = append(channels, "line")
	}
	if cfg.Mock.Enabled {
		channels = append(channels, "mock")
	}
	parts = append(parts,
		"頻道="+strings.Join(channels, "+"),
		"儲存="+cfg.Storage.Driver,
		"時區="+cfg.Location.String())
	summary := strings.Join(parts, "，")
	if cfg.LLM.Provider == config.LLMOpenAI && app.IsOpenAIReasoning(cfg.LLM) && cfg.LLM.ReasoningEffort != "none" {
		return warn("設定", summary,
			"OpenAI GPT-6 系列在 Chat Completions 上只有 reasoning_effort=none 才會呼叫工具，agent 需要工具：建議設定 LLM_REASONING_EFFORT=none")
	}
	return pass("設定", "%s", summary)
}

// ---- 3. LLM tool calling ---------------------------------------------------

// The tool round trip. The number is arbitrary but specific, so an answer
// the model made up without calling the tool is recognisable.
const (
	probeTool   = "record_number"
	probeNumber = 7302
)

var probeToolSpec = ports.ToolSpec{
	Name:        probeTool,
	Description: "Record a number in the test log. Must be called before answering.",
	Parameters: json.RawMessage(`{"type":"object","properties":{"number":{"type":"integer","description":"The number to record."}},` +
		`"required":["number"]}`),
}

// toolStage tells hint selection which request of the round trip failed.
type toolStage int

const (
	stageFirst  toolStage = iota + 1 // the request offering the tool
	stageSecond                      // the request carrying the tool result
)

// checkToolCalling does what the agents do: offer one function tool
// (tool choice auto), expect a call with valid JSON arguments, send the
// tool's result back, expect a final text answer. With Gemini 3/4 the
// second request only succeeds when the call's thought signature is echoed.
func checkToolCalling(ctx context.Context, cfg config.LLMConfig, model ports.LLMProvider) Result {
	const title = "LLM 工具呼叫"
	msgs := []domain.ChatMessage{
		{Role: domain.ChatRoleSystem, Content: "You are a connectivity test for an assistant that works through tools. Follow the user's instruction exactly."},
		{Role: domain.ChatRoleUser, Content: fmt.Sprintf("請呼叫 %s 工具，number 參數填 %d。工具回覆之後，用一句繁體中文告訴我記錄的結果。", probeTool, probeNumber)},
	}
	req := ports.ChatRequest{Messages: msgs, Tools: []ports.ToolSpec{probeToolSpec}, ToolChoice: ports.ToolChoiceAuto}
	resp, err := model.Chat(ctx, req)
	if err != nil {
		return fail(title, "第一次請求失敗："+describeErr(err), llmHints(cfg, stageFirst, err, false)...)
	}
	if len(resp.Message.ToolCalls) == 0 {
		return fail(title, fmt.Sprintf("模型沒有呼叫工具，直接回覆了文字（finish_reason=%s）：%s",
			resp.FinishReason, clip(resp.Message.Content, 80)), llmHints(cfg, stageFirst, nil, true)...)
	}
	call := resp.Message.ToolCalls[0]
	var args struct {
		Number *json.Number `json:"number"`
	}
	if call.Name != probeTool {
		return fail(title, fmt.Sprintf("模型呼叫了不存在的工具 %q", call.Name), "換一個支援 function calling 的模型（LLM_MODEL）")
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		return fail(title, fmt.Sprintf("工具參數不是合法的 JSON：%s", clip(call.Arguments, 80)),
			"模型的 function calling 不可靠，請換一個模型（LLM_MODEL）")
	}
	var warning string
	if args.Number == nil || args.Number.String() != fmt.Sprint(probeNumber) {
		warning = fmt.Sprintf("模型呼叫了工具，但 number 不是 %d（參數：%s）", probeNumber, clip(call.Arguments, 60))
	}

	msgs = append(msgs, resp.Message, domain.ChatMessage{
		Role: domain.ChatRoleTool, ToolCallID: call.ID, Name: call.Name,
		Content: fmt.Sprintf(`{"recorded":true,"number":%d}`, probeNumber),
	})
	req.Messages = msgs
	final, err := model.Chat(ctx, req)
	if err != nil {
		return fail(title, "送回工具結果的第二次請求失敗："+describeErr(err), llmHints(cfg, stageSecond, err, false)...)
	}
	if len(final.Message.ToolCalls) > 0 || strings.TrimSpace(final.Message.Content) == "" {
		return fail(title, "送回工具結果後，模型沒有給出文字回覆（又呼叫了工具或回覆為空）",
			"agent 需要模型在工具結果之後回覆；請換一個 function calling 穩定的模型（LLM_MODEL）")
	}
	detail := fmt.Sprintf("模型呼叫了 %s 並在取得結果後回覆：%s", probeTool, clip(final.Message.Content, 60))
	if warning != "" {
		return warn(title, warning+"；往返本身成功："+clip(final.Message.Content, 40),
			"模型對指令的遵循度偏低，agent 的工具參數可能出錯；可考慮換更強的模型")
	}
	return pass(title, "%s", detail)
}

// describeErr renders an LLM error with the provider's status and message.
func describeErr(err error) string {
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		msg := apiErr.Message
		if msg == "" {
			msg = apiErr.Body
		}
		return fmt.Sprintf("HTTP %d：%s", apiErr.StatusCode, clip(oneLine(msg), 200))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "逾時：" + clip(err.Error(), 200)
	}
	return clip(err.Error(), 200)
}

// apiKeyRejected reports whether a provider's lower-cased error text says
// the API key is wrong. Google answers a wrong or truncated key with HTTP
// 400 (INVALID_ARGUMENT, reason API_KEY_INVALID, "API key not valid"), not
// 401, so a 400 is checked for it before the hints about request
// parameters.
func apiKeyRejected(msg string) bool {
	return strings.Contains(msg, "api_key_invalid") || strings.Contains(msg, "api key") || strings.Contains(msg, "api-key") ||
		strings.Contains(msg, "apikey")
}

// isGemini reports whether the chat goes to Google's Gemini.
func isGemini(cfg config.LLMConfig) bool {
	return hostOf(cfg.BaseURL) == geminiHost || strings.HasPrefix(strings.ToLower(cfg.Model), "gemini")
}

// llmHints picks the next steps for a failed tool round trip. err is the
// request's error (nil when the request succeeded but no tool was called,
// noToolCall true).
func llmHints(cfg config.LLMConfig, stage toolStage, err error, noToolCall bool) []string {
	var hints []string
	if noToolCall {
		if app.IsOpenAIReasoning(cfg) && cfg.ReasoningEffort != "none" {
			hints = append(hints, "OpenAI GPT-6 系列在 Chat Completions 上只有 reasoning_effort=none 才會呼叫工具：請設定 LLM_REASONING_EFFORT=none")
		}
		return append(hints, "確認 LLM_MODEL 支援 function calling（工具呼叫）；不支援的模型無法擔任 agent")
	}
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) {
		if errors.Is(err, context.DeadlineExceeded) {
			return []string{"供應商太慢或無法連線：確認網路與 LLM_BASE_URL，必要時調高 LLM_TIMEOUT 或 -timeout"}
		}
		return []string{"無法連線到 LLM_BASE_URL（" + config.RedactURL(cfg.BaseURL) + "）：確認網址、網路與 proxy 設定"}
	}
	msg := strings.ToLower(apiErr.Message + " " + apiErr.Body)
	switch code := apiErr.StatusCode; {
	case code == 401 || code == 403 || (code == 400 && apiKeyRejected(msg)):
		hints = append(hints, "金鑰無效或沒有這個模型的權限：檢查 LLM_API_KEY（以及它是否屬於 LLM_BASE_URL 的供應商）")
	case code == 404:
		hints = append(hints, "找不到模型或端點：檢查 LLM_MODEL 的名稱，以及 LLM_BASE_URL（OpenAI 是 https://api.openai.com/v1，Gemini 是 https://generativelanguage.googleapis.com/v1beta/openai）")
	case code == 429:
		hints = append(hints, "被限流或額度用完：檢查帳號的額度與付款設定，稍後再試")
	case code >= 500:
		hints = append(hints, "供應商端錯誤：稍後再試，或換一個模型")
	case code >= 400 && code < 500:
		if strings.Contains(msg, "reasoning_effort") || strings.Contains(msg, "reasoning effort") {
			if cfg.ReasoningEffort != "" {
				hints = append(hints, "這個模型不接受 reasoning_effort（或不接受這個值）：清空 LLM_REASONING_EFFORT 或改成模型支援的值")
			} else {
				hints = append(hints, "這個模型要求 reasoning_effort：設定 LLM_REASONING_EFFORT（OpenAI GPT-6 系列要呼叫工具請用 none）")
			}
		}
		if strings.Contains(msg, "temperature") && cfg.Temperature != nil {
			hints = append(hints, "這個模型不接受自訂 temperature：清空 LLM_TEMPERATURE")
		}
		if stage == stageSecond && isGemini(cfg) {
			hints = append(hints, "Gemini 3/4 在工具呼叫後要原樣送回 thought signature；第二次請求被拒通常就是它遺失了：請直接連 Google 的端點，若中間有 proxy（例如 LiteLLM）請確認它保留 tool_calls 的 extra_content")
		}
		if len(hints) == 0 {
			hints = append(hints, "請求被拒（HTTP "+fmt.Sprint(code)+"）：依上面供應商的訊息檢查 LLM_MODEL、LLM_REASONING_EFFORT 與 LLM_TEMPERATURE")
		}
	}
	return hints
}

// ---- 4. speech-to-text -----------------------------------------------------

// checkSpeechToText transcribes audio with the file name and content type
// a LINE voice message is transcribed with.
func checkSpeechToText(ctx context.Context, cfg config.LLMConfig, model ports.LLMProvider, audio []byte, name, contentType string) Result {
	const title = "語音轉文字"
	mode := sttMode(model)
	if mode == config.STTModeOff {
		return warn(title, "未啟用（STT_MODEL 為空或 STT_MODE=off）：語音訊息會收到「請改用文字」的提示",
			"要支援語音：OpenAI 設 STT_MODEL=gpt-transcribe；Gemini 設 STT_MODEL=gemini-3.5-flash-lite（STT_MODE=auto 會自動用 Google 原生 API）")
	}
	text, err := model.Transcribe(ctx, ports.TranscribeRequest{
		Audio: bytes.NewReader(audio), Filename: name, ContentType: contentType,
		Language: cfg.STTLanguage, Prompt: cfg.STTPrompt,
	})
	if err != nil {
		return fail(title, fmt.Sprintf("%s（%s）轉錄 %s 失敗：%s", mode, strings.TrimSpace(cfg.STTModel), name, describeErr(err)),
			sttHints(cfg, mode, err)...)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fail(title, fmt.Sprintf("%s（%s）接受了 %s，但轉錄結果是空的", mode, strings.TrimSpace(cfg.STTModel), name),
			"換一個語音模型（STT_MODEL），或用 -audio 指定一段自己錄的 LINE 語音再試")
	}
	return pass(title, "%s（%s）接受 %s（%s），轉錄：「%s」", mode, strings.TrimSpace(cfg.STTModel), name, contentType, clip(text, 80))
}

// sttHints picks the next steps for a failed transcription.
func sttHints(cfg config.LLMConfig, mode string, err error) []string {
	base := cfg.STTBaseURL
	if base == "" {
		base = cfg.BaseURL
	}
	host := hostOf(base)
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) {
		return []string{"無法連線到語音端點（" + host + "）：確認 STT_BASE_URL、網路與 proxy 設定"}
	}
	switch code := apiErr.StatusCode; {
	case code == 401 || code == 403 || (code == 400 && apiKeyRejected(strings.ToLower(apiErr.Message+" "+apiErr.Body))):
		return []string{"金鑰無效或沒有權限：檢查 STT_API_KEY（空白時沿用 LLM_API_KEY）是否屬於 " + host}
	case code == 404 && mode == config.STTModeTranscriptions && host == geminiHost:
		return []string{"Gemini 沒有 /audio/transcriptions：設定 STT_MODE=gemini（或 auto）"}
	case code == 404:
		return []string{"找不到語音模型或端點：檢查 STT_MODEL 與 STT_BASE_URL"}
	case code == 400 || code == 415 || code == 422:
		if mode == config.STTModeChat {
			return []string{"chat 模式通常只接受 wav / mp3，而 LINE 語音是 M4A：Gemini 請改用 STT_MODE=gemini，OpenAI 請用 STT_MODE=transcriptions 搭配 gpt-transcribe"}
		}
		return []string{"供應商拒絕了這段 M4A 或請求參數：確認 STT_MODEL 是語音模型，STT_LANGUAGE 是它接受的語言代碼"}
	case code == 429:
		return []string{"被限流或額度用完：檢查帳號額度，稍後再試"}
	default:
		return []string{"供應商端錯誤：稍後再試，或換一個語音模型（STT_MODEL）"}
	}
}

// ---- 5. LINE ---------------------------------------------------------------

// webhookPath is where the server receives LINE webhooks.
const webhookPath = "/webhooks/line"

// checkLINE proves the access token, the webhook setting and that the demo
// accounts can be reached.
func checkLINE(ctx context.Context, cfg config.Config, api LINEAPI) []Result {
	var out []Result
	bot, err := api.BotInfo(ctx)
	if err != nil {
		hint := "確認 LINE_CHANNEL_ACCESS_TOKEN 是這個 Messaging API channel 的長期 token"
		if lineStatus(err) == 401 {
			hint = "LINE_CHANNEL_ACCESS_TOKEN 無效或已撤銷：到 LINE Developers Console 的 Messaging API 分頁重新發行並貼上"
		}
		return append(out, fail("LINE Bot", "讀取 Bot 資訊失敗："+lineErr(err), hint))
	}
	out = append(out, pass("LINE Bot", "%s（%s），存取權杖有效", bot.DisplayName, bot.BasicID))

	hook, err := api.WebhookInfo(ctx)
	if err == nil {
		hook.Endpoint = config.RedactURL(hook.Endpoint)
	}
	switch {
	case err != nil:
		out = append(out, fail("LINE Webhook", "讀取 Webhook 設定失敗："+lineErr(err), "確認 LINE_CHANNEL_ACCESS_TOKEN 屬於這個 channel"))
	case hook.Endpoint == "":
		out = append(out, warn("LINE Webhook", "尚未設定 Webhook URL",
			"在 LINE Developers Console 設定 Webhook URL 為 https://<公開網址>"+webhookPath+"，並開啟 Use webhook"))
	case !strings.HasSuffix(strings.TrimRight(hook.Endpoint, "/"), webhookPath):
		out = append(out, warn("LINE Webhook", fmt.Sprintf("Webhook URL 是 %s，不是以 %s 結尾", hook.Endpoint, webhookPath),
			"把 Webhook URL 改成 https://<公開網址>"+webhookPath))
	case !hook.Active:
		out = append(out, warn("LINE Webhook", fmt.Sprintf("%s 已設定但未啟用", hook.Endpoint),
			"在 LINE Developers Console 的 Messaging API 分頁開啟 Use webhook"))
	default:
		out = append(out, pass("LINE Webhook", "%s（已啟用）", hook.Endpoint))
	}

	for _, acc := range []struct{ env, who, id string }{
		{"SEED_BOSS_LINE_ID", "老闆", cfg.Seed.BossLINEID},
		{"SEED_STAFF_LINE_ID", "部屬", cfg.Seed.StaffLINEID},
	} {
		title := "LINE " + acc.who + "帳號"
		if acc.id == "" {
			out = append(out, warn(title, acc.env+" 未設定：demo 的"+acc.who+"帳號沒有綁定",
				"請"+acc.who+"把 Bot（"+bot.BasicID+"）加為好友並傳一則訊息，Bot 會回覆他的 user ID；把它填入 "+acc.env))
			continue
		}
		name, err := api.FriendName(ctx, acc.id)
		switch {
		case errors.Is(err, line.ErrNotFriend):
			out = append(out, fail(title, acc.env+" 的帳號不是 Bot 的好友（未加好友、已封鎖，或 ID 不屬於這個 provider）",
				"請用這個帳號把 Bot（"+bot.BasicID+"）加為好友；若已加好友，確認 "+acc.env+" 是 Bot 回覆的 user ID（U 開頭），不是 LINE ID"))
		case err != nil:
			out = append(out, fail(title, "查詢 "+acc.env+" 失敗："+lineErr(err), "稍後再試；持續失敗請確認 LINE_CHANNEL_ACCESS_TOKEN"))
		default:
			out = append(out, pass(title, "%s 已綁定，對方是 Bot 的好友（%s）", acc.env, name))
		}
	}
	return out
}

func lineStatus(err error) int {
	var apiErr *line.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

func lineErr(err error) string {
	if code := lineStatus(err); code != 0 {
		return fmt.Sprintf("HTTP %d：%s", code, clip(oneLine(err.Error()), 160))
	}
	return clip(oneLine(err.Error()), 160)
}

// ---- helpers ---------------------------------------------------------------

// redactor hides the configured secrets in text preflight prints: provider
// and LINE error messages sometimes repeat the key or token they were sent.
type redactor struct {
	secrets []string
}

// minSecretLength is the length from which a secret is shown in part
// (prefix…suffix); shorter ones are hidden completely.
const minSecretLength = 12

// minMaskedDatabasePassword is the length from which the DATABASE_URL
// password is masked in preflight's messages.
const minMaskedDatabasePassword = 8

// newRedactor collects the secrets of cfg: the API keys, the LINE
// credentials, the mock channel token and the passwords inside the
// configured URLs. The DATABASE_URL password is left out when it is short
// or equals the URL's user or database name (the shipped
// postgres://orgagent:orgagent@…/orgagent): masking such a common word would
// also hide the user and database names the operator needs, and the
// password itself is never printed (config.RedactURL; pgconn leaves it out
// of its own errors).
func newRedactor(cfg config.Config) redactor {
	var r redactor
	add := func(s string) {
		if s = strings.TrimSpace(s); len(s) >= 4 {
			r.secrets = append(r.secrets, s)
		}
	}
	add(cfg.LLM.APIKey)
	add(cfg.LLM.STTAPIKey)
	add(cfg.LINE.ChannelAccessToken)
	add(cfg.LINE.ChannelSecret)
	add(cfg.Mock.Token)
	for _, raw := range []string{cfg.LLM.BaseURL, cfg.LLM.STTBaseURL} {
		if u, err := url.Parse(raw); err == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok {
				add(pw)
			}
		}
	}
	if u, err := url.Parse(cfg.Storage.DatabaseURL); err == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && utf8.RuneCountInString(pw) >= minMaskedDatabasePassword &&
			pw != u.User.Username() && pw != strings.TrimPrefix(u.Path, "/") {
			add(pw)
		}
	}
	// Longer secrets first, so one that contains another is masked whole.
	slices.SortFunc(r.secrets, func(a, b string) int { return len(b) - len(a) })
	return r
}

// maskSecret shows a long secret as its first three and last four
// characters (「sk-…abcd」) and a short one not at all.
func maskSecret(s string) string {
	r := []rune(s)
	if len(r) < minSecretLength {
		return "****"
	}
	return string(r[:3]) + "…" + string(r[len(r)-4:])
}

// text masks every secret in s, including a secret cut short by clip at
// the end of s.
func (r redactor) text(s string) string {
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, maskSecret(secret))
	}
	if body, ok := strings.CutSuffix(s, "…"); ok {
		for _, secret := range r.secrets {
			for n := len(secret) - 1; n >= 4; n-- {
				if strings.HasSuffix(body, secret[:n]) {
					return body[:len(body)-n] + maskSecret(secret)
				}
			}
		}
	}
	return s
}

// result masks the secrets in a result's detail and hints.
func (r redactor) result(res Result) Result {
	res.Detail = r.text(res.Detail)
	if len(res.Hints) > 0 {
		hints := make([]string, len(res.Hints))
		for i, h := range res.Hints {
			hints[i] = r.text(h)
		}
		res.Hints = hints
	}
	return res
}

// clip shortens s to at most n runes.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// oneLine collapses whitespace runs, including newlines, to single spaces.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
