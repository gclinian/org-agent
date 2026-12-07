package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/line"
	"github.com/gclinian/org-agent/internal/adapters/llm"
	"github.com/gclinian/org-agent/internal/app"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- fake LLM provider ------------------------------------------------------

// chatReply answers one chat request: status and body.
type chatReply func(n int, body map[string]any) (int, string)

// fakeLLM is an OpenAI-compatible server. Chat requests are answered by
// chat (n counts them from 1); other paths by other.
type fakeLLM struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	chats []map[string]any
	chat  chatReply
	other http.HandlerFunc
}

func newFakeLLM(t *testing.T, chat chatReply, other http.HandlerFunc) *fakeLLM {
	t.Helper()
	f := &fakeLLM{t: t, chat: chat, other: other}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") && f.chat != nil {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode chat request: %v", err)
			}
			f.mu.Lock()
			f.chats = append(f.chats, body)
			n := len(f.chats)
			f.mu.Unlock()
			code, out := f.chat(n, body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, out)
			return
		}
		if f.other != nil {
			f.other(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLLM) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.chats...)
}

// client builds the client the server would build for cfg, pointed at f.
func (f *fakeLLM) client(t *testing.T, cfg config.LLMConfig) *llm.Client {
	t.Helper()
	if cfg.BaseURL == "" {
		cfg.BaseURL = f.srv.URL + "/v1"
	}
	cfg.Provider = config.LLMOpenAI
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	c, err := llm.New(app.LLMClientConfig(cfg, nil))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const (
	toolCallReply = `{"model":"m","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,` +
		`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"record_number","arguments":"{\"number\":7302}"},` +
		`"extra_content":{"google":{"thought_signature":"sig-abc"}}}]}}]}`
	textReply = `{"model":"m","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"已記錄 7302。"}}]}`
)

func errorReply(msg string) string {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error"}})
	return string(b)
}

func hintsText(r Result) string { return r.Detail + "\n" + strings.Join(r.Hints, "\n") }

// TestToolCallingRoundTrip: the check offers one tool with tool choice
// auto, sends the tool result back with the provider's extra content (the
// Gemini thought signature) echoed, and passes on a final text answer.
func TestToolCallingRoundTrip(t *testing.T) {
	f := newFakeLLM(t, func(n int, _ map[string]any) (int, string) {
		if n == 1 {
			return 200, toolCallReply
		}
		return 200, textReply
	}, nil)
	cfg := config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"}
	r := checkToolCalling(context.Background(), cfg, f.client(t, cfg))
	if r.Status != Pass || !strings.Contains(r.Detail, "已記錄 7302") {
		t.Fatalf("result = %+v", r)
	}
	reqs := f.requests()
	if len(reqs) != 2 {
		t.Fatalf("chat requests = %d, want 2", len(reqs))
	}
	first := reqs[0]
	if first["tool_choice"] != "auto" || first["reasoning_effort"] != "none" {
		t.Errorf("first request tool_choice %v reasoning_effort %v", first["tool_choice"], first["reasoning_effort"])
	}
	tools, _ := first["tools"].([]any)
	if len(tools) != 1 || !strings.Contains(mustJSON(t, tools[0]), `"name":"record_number"`) {
		t.Errorf("tools = %v", first["tools"])
	}
	second := mustJSON(t, reqs[1]["messages"])
	for _, want := range []string{`"tool_call_id":"call_1"`, `"role":"tool"`, `"thought_signature":"sig-abc"`, `recorded`} {
		if !strings.Contains(second, want) {
			t.Errorf("second request lacks %s:\n%s", want, second)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestToolCallingFailuresGetTargetedHints covers the hint selection for
// the ways the round trip fails in practice.
func TestToolCallingFailuresGetTargetedHints(t *testing.T) {
	cases := []struct {
		name     string
		cfg      config.LLMConfig
		reply    chatReply
		status   Status
		want     []string
		mustNot  []string
		requests int
	}{
		{
			name:  "GPT-6 without reasoning effort none answers in text",
			cfg:   config.LLMConfig{Model: "gpt-6-luna"},
			reply: func(int, map[string]any) (int, string) { return 200, textReply },
			want:  []string{"LLM_REASONING_EFFORT=none", "沒有呼叫工具"}, status: Fail, requests: 1,
		},
		{
			name:    "another model without tool calling",
			cfg:     config.LLMConfig{Model: "some-local-model", ReasoningEffort: ""},
			reply:   func(int, map[string]any) (int, string) { return 200, textReply },
			want:    []string{"function calling"},
			mustNot: []string{"LLM_REASONING_EFFORT=none"}, status: Fail, requests: 1,
		},
		{
			name: "a model that rejects reasoning_effort",
			cfg:  config.LLMConfig{Model: "gpt-4o-mini", ReasoningEffort: "none"},
			reply: func(int, map[string]any) (int, string) {
				return 400, errorReply("Unrecognized request argument supplied: reasoning_effort")
			},
			want: []string{"HTTP 400", "reasoning_effort", "清空 LLM_REASONING_EFFORT"}, status: Fail, requests: 1,
		},
		{
			name:  "bad key",
			cfg:   config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"},
			reply: func(int, map[string]any) (int, string) { return 401, errorReply("Incorrect API key provided") },
			want:  []string{"HTTP 401", "Incorrect API key", "LLM_API_KEY"}, status: Fail, requests: 1,
		},
		{
			name:  "forbidden",
			cfg:   config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"},
			reply: func(int, map[string]any) (int, string) { return 403, errorReply("no access") },
			want:  []string{"HTTP 403", "LLM_API_KEY"}, status: Fail, requests: 1,
		},
		{
			name: "unknown model",
			cfg:  config.LLMConfig{Model: "gpt-6-lunar", ReasoningEffort: "none"},
			reply: func(int, map[string]any) (int, string) {
				return 404, errorReply("The model `gpt-6-lunar` does not exist")
			},
			want: []string{"HTTP 404", "LLM_MODEL", "LLM_BASE_URL"}, status: Fail, requests: 1,
		},
		{
			name: "Gemini rejects the second request (thought signature)",
			cfg:  config.LLMConfig{Model: "gemini-3.6-flash"},
			reply: func(n int, _ map[string]any) (int, string) {
				if n == 1 {
					return 200, toolCallReply
				}
				return 400, errorReply("Function call is missing a thought_signature")
			},
			want: []string{"第二次請求", "HTTP 400", "thought signature"}, status: Fail, requests: 2,
		},
		{
			name: "a 4xx on the second request elsewhere is not blamed on signatures",
			cfg:  config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"},
			reply: func(n int, _ map[string]any) (int, string) {
				if n == 1 {
					return 200, toolCallReply
				}
				return 400, errorReply("bad tool message")
			},
			want:    []string{"第二次請求", "HTTP 400"},
			mustNot: []string{"thought signature"}, status: Fail, requests: 2,
		},
		{
			name: "the model calls the tool again instead of answering",
			cfg:  config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"},
			reply: func(int, map[string]any) (int, string) {
				return 200, toolCallReply
			},
			want: []string{"沒有給出文字回覆"}, status: Fail, requests: 2,
		},
		{
			name: "invalid JSON arguments",
			cfg:  config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"},
			reply: func(int, map[string]any) (int, string) {
				return 200, strings.Replace(toolCallReply, `{\"number\":7302}`, `{number: 7302`, 1)
			},
			want: []string{"不是合法的 JSON"}, status: Fail, requests: 1,
		},
		{
			name: "a different number is a warning",
			cfg:  config.LLMConfig{Model: "gpt-6-luna", ReasoningEffort: "none"},
			reply: func(n int, _ map[string]any) (int, string) {
				if n == 1 {
					return 200, strings.Replace(toolCallReply, "7302", "42", 1)
				}
				return 200, textReply
			},
			want: []string{"不是 7302"}, status: Warn, requests: 2,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeLLM(t, c.reply, nil)
			c.cfg.MaxRetries = 0
			r := checkToolCalling(context.Background(), c.cfg, f.client(t, c.cfg))
			text := hintsText(r)
			if r.Status != c.status {
				t.Fatalf("status = %v, want %v: %s", r.Status, c.status, text)
			}
			for _, w := range c.want {
				if !strings.Contains(text, w) {
					t.Errorf("result lacks %q:\n%s", w, text)
				}
			}
			for _, w := range c.mustNot {
				if strings.Contains(text, w) {
					t.Errorf("result wrongly mentions %q:\n%s", w, text)
				}
			}
			if got := len(f.requests()); got != c.requests {
				t.Errorf("chat requests = %d, want %d", got, c.requests)
			}
		})
	}
}

// TestUnreachableLLMHint: no HTTP answer at all points at the base URL.
func TestUnreachableLLMHint(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL + "/v1"
	srv.Close()
	cfg := config.LLMConfig{Provider: config.LLMOpenAI, BaseURL: base, Model: "m", Timeout: time.Second}
	c, err := llm.New(app.LLMClientConfig(cfg, nil))
	if err != nil {
		t.Fatal(err)
	}
	r := checkToolCalling(context.Background(), cfg, c)
	if r.Status != Fail || !strings.Contains(hintsText(r), "LLM_BASE_URL") {
		t.Fatalf("result = %+v", r)
	}
}

// ---- speech-to-text ---------------------------------------------------------

// TestSpeechToTextSendsTheLINEVoiceMessage: the embedded sample goes out as
// LINE's voice.m4a / audio/m4a with the configured language and prompt.
func TestSpeechToTextSendsTheLINEVoiceMessage(t *testing.T) {
	var got struct {
		filename, contentType, language, prompt string
		audio                                   []byte
	}
	f := newFakeLLM(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Errorf("content type: %v", err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(p)
			switch p.FormName() {
			case "file":
				got.filename, got.contentType, got.audio = p.FileName(), p.Header.Get("Content-Type"), data
			case "language", "languages[]":
				got.language = string(data)
			case "prompt":
				got.prompt = string(data)
			}
		}
		_, _ = io.WriteString(w, `{"text":" 幫我叫小明查一下大安科技上季的報價 ","usage":{"seconds":7}}`)
	})
	cfg := config.LLMConfig{Model: "m", STTModel: "gpt-transcribe", STTMode: config.STTModeAuto, STTLanguage: "zh", STTPrompt: "繁體中文"}
	r := checkSpeechToText(context.Background(), cfg, f.client(t, cfg), sampleM4A, lineVoiceFilename, lineVoiceContentType)
	if r.Status != Pass || !strings.Contains(r.Detail, "「幫我叫小明查一下大安科技上季的報價」") {
		t.Fatalf("result = %+v", r)
	}
	if got.filename != "voice.m4a" || got.contentType != "audio/m4a" || !bytes.Equal(got.audio, sampleM4A) {
		t.Errorf("uploaded %q (%q, %d bytes), want the embedded sample as voice.m4a / audio/m4a", got.filename, got.contentType, len(got.audio))
	}
	if got.language != "zh" || got.prompt != "繁體中文" {
		t.Errorf("language %q prompt %q", got.language, got.prompt)
	}
}

// TestSampleIsAnM4AVoiceMessage: the embedded sample is an MP4 container
// (ftyp box, M4A brand), like LINE voice messages.
func TestSampleIsAnM4AVoiceMessage(t *testing.T) {
	if len(sampleM4A) < 12 || string(sampleM4A[4:8]) != "ftyp" || string(sampleM4A[8:11]) != "M4A" {
		t.Fatalf("sample.m4a does not start with an M4A ftyp box: % x", sampleM4A[:min(len(sampleM4A), 16)])
	}
}

// TestSpeechToTextGeminiNative: in gemini mode the sample goes inline to
// generateContent as audio/m4a.
func TestSpeechToTextGeminiNative(t *testing.T) {
	var body string
	f := newFakeLLM(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-3.5-flash-lite:generateContent" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"幫我叫小明查報價"}]},"finishReason":"STOP"}]}`)
	})
	cfg := config.LLMConfig{
		BaseURL: f.srv.URL + "/v1beta/openai", Model: "gemini-3.6-flash",
		STTModel: "gemini-3.5-flash-lite", STTMode: config.STTModeGemini, STTLanguage: "zh",
	}
	r := checkSpeechToText(context.Background(), cfg, f.client(t, cfg), sampleM4A, lineVoiceFilename, lineVoiceContentType)
	if r.Status != Pass || !strings.Contains(r.Detail, "幫我叫小明查報價") {
		t.Fatalf("result = %+v", r)
	}
	if !strings.Contains(body, `"mime_type":"audio/m4a"`) {
		t.Errorf("request body does not send audio/m4a: %.200s", body)
	}
}

// TestSpeechToTextFailuresAndWarnings: an empty transcript fails, a
// rejected M4A in chat mode points at gemini/transcriptions mode, and
// speech-to-text switched off is only a warning.
func TestSpeechToTextFailuresAndWarnings(t *testing.T) {
	ctx := context.Background()
	empty := newFakeLLM(t, nil, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"text":"  "}`) })
	cfg := config.LLMConfig{Model: "m", STTModel: "gpt-transcribe", STTMode: config.STTModeTranscriptions}
	if r := checkSpeechToText(ctx, cfg, empty.client(t, cfg), sampleM4A, lineVoiceFilename, lineVoiceContentType); r.Status != Fail || !strings.Contains(r.Detail, "空的") {
		t.Errorf("empty transcript: %+v", r)
	}

	rejected := newFakeLLM(t, func(int, map[string]any) (int, string) {
		return 400, errorReply(`Invalid audio format "m4a". Valid formats are: [wav, mp3]`)
	}, nil)
	cfg = config.LLMConfig{Model: "m", STTModel: "gemini-3.5-flash-lite", STTMode: config.STTModeChat, MaxRetries: 0}
	r := checkSpeechToText(ctx, cfg, rejected.client(t, cfg), sampleM4A, lineVoiceFilename, lineVoiceContentType)
	if r.Status != Fail || !strings.Contains(hintsText(r), "Invalid audio format") || !strings.Contains(hintsText(r), "STT_MODE=gemini") {
		t.Errorf("rejected m4a in chat mode: %+v", r)
	}

	unauthorized := newFakeLLM(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, errorReply("bad key"))
	})
	cfg = config.LLMConfig{Model: "m", STTModel: "gpt-transcribe", STTMode: config.STTModeTranscriptions}
	if r := checkSpeechToText(ctx, cfg, unauthorized.client(t, cfg), sampleM4A, lineVoiceFilename, lineVoiceContentType); r.Status != Fail || !strings.Contains(hintsText(r), "STT_API_KEY") {
		t.Errorf("401: %+v", r)
	}

	for _, cfg := range []config.LLMConfig{
		{Model: "m", STTModel: "", STTMode: config.STTModeAuto},
		{Model: "m", STTModel: "gpt-transcribe", STTMode: config.STTModeOff},
	} {
		never := newFakeLLM(t, nil, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL.Path) })
		r := checkSpeechToText(ctx, cfg, never.client(t, cfg), sampleM4A, lineVoiceFilename, lineVoiceContentType)
		if r.Status != Warn || !strings.Contains(r.Detail, "請改用文字") {
			t.Errorf("speech-to-text off (%+v): %+v", cfg, r)
		}
	}
}

func TestAudioTypeOfOwnRecording(t *testing.T) {
	for name, want := range map[string]string{"me.m4a": "audio/m4a", "ME.M4A": "audio/m4a", "x.wav": "", "x.unknown-ext": "application/octet-stream"} {
		got := audioType(name)
		if want == "" {
			if !strings.HasPrefix(got, "audio/") {
				t.Errorf("audioType(%q) = %q, want an audio type", name, got)
			}
			continue
		}
		if got != want {
			t.Errorf("audioType(%q) = %q, want %q", name, got, want)
		}
	}
}

// ---- LINE -------------------------------------------------------------------

const (
	bossID  = "U0123456789abcdef0123456789abcdef"
	staffID = "Ufedcba9876543210fedcba9876543210"
)

// fakeLINE serves the read-only Messaging API endpoints the check uses.
func fakeLINE(t *testing.T, routes map[string]func() (int, string)) line.Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("LINE got %s %s: the check must only read", r.Method, r.URL.Path)
		}
		if h, ok := routes[r.URL.Path]; ok {
			code, body := h()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
			return
		}
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"message":"Not found"}`)
	}))
	t.Cleanup(srv.Close)
	return line.Config{ChannelSecret: "s", ChannelAccessToken: "t", APIEndpoint: srv.URL}
}

func ok(body string) func() (int, string) { return func() (int, string) { return 200, body } }

func lineAdapter(t *testing.T, cfg line.Config) *line.Adapter {
	t.Helper()
	a, err := line.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func seedConfig(boss, staff string) config.Config {
	return config.Config{
		LINE: config.LINEConfig{ChannelSecret: "s", ChannelAccessToken: "t"},
		Seed: config.SeedConfig{BossLINEID: boss, StaffLINEID: staff},
	}
}

func TestLINEAllGood(t *testing.T) {
	api := lineAdapter(t, fakeLINE(t, map[string]func() (int, string){
		"/v2/bot/info":                     ok(`{"userId":"Ubot","basicId":"@123abcd","displayName":"小助理"}`),
		"/v2/bot/channel/webhook/endpoint": ok(`{"endpoint":"https://demo.example.com/webhooks/line","active":true}`),
		"/v2/bot/profile/" + bossID:        ok(`{"userId":"` + bossID + `","displayName":"林志豪"}`),
		"/v2/bot/profile/" + staffID:       ok(`{"userId":"` + staffID + `","displayName":"王小明"}`),
	}))
	rs := checkLINE(context.Background(), seedConfig(bossID, staffID), api)
	if len(rs) != 4 {
		t.Fatalf("results = %+v", rs)
	}
	for _, r := range rs {
		if r.Status != Pass {
			t.Errorf("%s: %+v", r.Title, r)
		}
	}
	if !strings.Contains(rs[0].Detail, "@123abcd") || !strings.Contains(rs[2].Detail, "林志豪") || !strings.Contains(rs[3].Detail, "王小明") {
		t.Errorf("details: %+v", rs)
	}
}

func TestLINEProblems(t *testing.T) {
	bot := ok(`{"userId":"Ubot","basicId":"@123abcd","displayName":"小助理"}`)
	hook := func(endpoint string, active bool) func() (int, string) {
		b, _ := json.Marshal(map[string]any{"endpoint": endpoint, "active": active})
		return ok(string(b))
	}
	cases := []struct {
		name   string
		routes map[string]func() (int, string)
		cfg    config.Config
		// want maps a result title to its status and a fragment of its text.
		want map[string]struct {
			status Status
			text   string
		}
	}{
		{
			name:   "revoked token",
			routes: map[string]func() (int, string){"/v2/bot/info": func() (int, string) { return 401, `{"message":"Authentication failed"}` }},
			cfg:    seedConfig(bossID, staffID),
			want: map[string]struct {
				status Status
				text   string
			}{"LINE Bot": {Fail, "LINE_CHANNEL_ACCESS_TOKEN 無效"}},
		},
		{
			name: "webhook not set, boss not a friend, staff unbound",
			routes: map[string]func() (int, string){
				"/v2/bot/info":                     bot,
				"/v2/bot/channel/webhook/endpoint": hook("", false),
			},
			cfg: seedConfig(bossID, ""),
			want: map[string]struct {
				status Status
				text   string
			}{
				"LINE Webhook": {Warn, "尚未設定"},
				"LINE 老闆帳號":    {Fail, "加為好友"},
				"LINE 部屬帳號":    {Warn, "SEED_STAFF_LINE_ID 未設定"},
			},
		},
		{
			name: "webhook on another path",
			routes: map[string]func() (int, string){
				"/v2/bot/info":                     bot,
				"/v2/bot/channel/webhook/endpoint": hook("https://demo.example.com/callback", true),
			},
			cfg: seedConfig("", ""),
			want: map[string]struct {
				status Status
				text   string
			}{"LINE Webhook": {Warn, "/webhooks/line"}, "LINE 老闆帳號": {Warn, "沒有綁定"}},
		},
		{
			name: "webhook inactive",
			routes: map[string]func() (int, string){
				"/v2/bot/info":                     bot,
				"/v2/bot/channel/webhook/endpoint": hook("https://demo.example.com/webhooks/line/", false),
			},
			cfg: seedConfig("", ""),
			want: map[string]struct {
				status Status
				text   string
			}{"LINE Webhook": {Warn, "Use webhook"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := checkLINE(context.Background(), c.cfg, lineAdapter(t, fakeLINE(t, c.routes)))
			seen := map[string]bool{}
			for _, r := range rs {
				w, ok := c.want[r.Title]
				if !ok {
					continue
				}
				seen[r.Title] = true
				if r.Status != w.status || !strings.Contains(hintsText(r), w.text) {
					t.Errorf("%s = %v %q, want %v with %q", r.Title, r.Status, hintsText(r), w.status, w.text)
				}
			}
			for title := range c.want {
				if !seen[title] {
					t.Errorf("no %s result in %+v", title, rs)
				}
			}
		})
	}
}

// ---- the whole run ----------------------------------------------------------

// fakeStorage reports one fixed result.
func fakeStorage(r Result) func(context.Context, config.Config) []Result {
	return func(context.Context, config.Config) []Result { return []Result{r} }
}

// TestRunPrintsOneLinePerCheckAndCounts: the checks run in order, a failure
// is counted, and no secret is printed.
func TestRunPrintsOneLinePerCheckAndCounts(t *testing.T) {
	f := newFakeLLM(t, func(n int, _ map[string]any) (int, string) {
		if n == 1 {
			return 200, toolCallReply
		}
		return 200, textReply
	}, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"text":"幫我叫小明"}`) })
	lineCfg := fakeLINE(t, map[string]func() (int, string){
		"/v2/bot/info":                     ok(`{"userId":"Ubot","basicId":"@123abcd","displayName":"小助理"}`),
		"/v2/bot/channel/webhook/endpoint": ok(`{"endpoint":"https://demo.example.com/webhooks/line","active":true}`),
		"/v2/bot/profile/" + bossID:        ok(`{"displayName":"林志豪"}`),
	})
	taipei, _ := time.LoadLocation("Asia/Taipei")
	cfg := config.Config{
		Location: taipei,
		Storage:  config.StorageConfig{Driver: config.StoragePostgres, DatabaseURL: "postgres://u:db-secret@h/db"},
		LLM: config.LLMConfig{
			Provider: config.LLMOpenAI, BaseURL: f.srv.URL + "/v1", APIKey: "sk-very-secret", Model: "gpt-6-luna",
			ReasoningEffort: "none", Timeout: 5 * time.Second, STTModel: "gpt-transcribe", STTMode: config.STTModeAuto,
		},
		LINE: config.LINEConfig{ChannelSecret: "line-secret", ChannelAccessToken: "line-token"},
		Seed: config.SeedConfig{BossLINEID: bossID, StaffLINEID: staffID},
	}
	c := &Checker{Config: cfg, LINE: lineAdapter(t, lineCfg), Storage: fakeStorage(pass("資料庫", "ok"))}
	var out bytes.Buffer
	rep := c.Run(context.Background(), &out)
	text := out.String()
	if rep.Failures != 1 || rep.Passed != 7 || rep.Warnings != 0 {
		t.Fatalf("report %+v:\n%s", rep, text)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		if !strings.HasPrefix(l, "   ") {
			lines = append(lines, l)
		}
	}
	wantOrder := []string{"✅ 設定", "✅ 資料庫", "✅ LLM 工具呼叫", "✅ 語音轉文字", "✅ LINE Bot", "✅ LINE Webhook", "✅ LINE 老闆帳號", "❌ LINE 部屬帳號"}
	if len(lines) != len(wantOrder) {
		t.Fatalf("lines:\n%s", text)
	}
	for i, w := range wantOrder {
		if !strings.HasPrefix(lines[i], w) {
			t.Errorf("line %d = %q, want %q…", i, lines[i], w)
		}
	}
	for _, secret := range []string{"sk-very-secret", "db-secret", "line-secret", "line-token"} {
		if strings.Contains(text, secret) {
			t.Errorf("output leaks %q:\n%s", secret, text)
		}
	}
	for _, want := range []string{"gpt-6-luna", "reasoning_effort=none", "transcriptions/gpt-transcribe", "頻道=line", "Asia/Taipei"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("summary lacks %q: %s", want, lines[0])
		}
	}
}

// TestRunSkipsWhatWasAskedAndTheMockLLM: -skip-* and LLM_PROVIDER=mock
// make no request and are reported, not failed.
func TestRunSkipsWhatWasAskedAndTheMockLLM(t *testing.T) {
	never := newFakeLLM(t, func(int, map[string]any) (int, string) {
		t.Error("the LLM was called")
		return 500, ""
	}, func(http.ResponseWriter, *http.Request) { t.Error("speech-to-text was called") })
	cfg := config.Config{
		Location: time.UTC, Storage: config.StorageConfig{Driver: config.StorageMemory},
		LLM:  config.LLMConfig{Provider: config.LLMOpenAI, BaseURL: never.srv.URL + "/v1", Model: "m", STTModel: "gpt-transcribe"},
		LINE: config.LINEConfig{ChannelSecret: "s", ChannelAccessToken: "t"},
	}
	var out bytes.Buffer
	rep := (&Checker{Config: cfg, SkipLLM: true, SkipSTT: true, SkipLINE: true}).Run(context.Background(), &out)
	if rep.Failures != 0 || rep.Warnings != 3 || strings.Count(out.String(), "略過（-skip-") != 3 {
		t.Fatalf("report %+v:\n%s", rep, out.String())
	}

	cfg.LLM = config.LLMConfig{Provider: config.LLMMock}
	cfg.LINE = config.LINEConfig{}
	out.Reset()
	rep = (&Checker{Config: cfg}).Run(context.Background(), &out)
	if rep.Failures != 0 || !strings.Contains(out.String(), "LLM_PROVIDER=mock") || !strings.Contains(out.String(), "LINE：未設定") {
		t.Fatalf("mock run %+v:\n%s", rep, out.String())
	}
}

// TestMainExitCodes runs the subcommand the way `make preflight` does.
func TestMainExitCodes(t *testing.T) {
	t.Chdir(t.TempDir())
	clearEnv(t)
	t.Setenv("STORAGE_DRIVER", "memory")
	t.Setenv("LLM_PROVIDER", "mock")
	var stdout, stderr bytes.Buffer
	if code := Main(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("offline preflight exit %d:\n%s%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "0 項失敗") {
		t.Errorf("summary missing:\n%s", stdout.String())
	}

	// .env is read like the server reads it: here it breaks the config.
	if err := os.WriteFile(filepath.Join(".", ".env"), []byte("LINE_CHANNEL_SECRET=only-half\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := Main(nil, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "❌ 設定") {
		t.Fatalf("invalid config exit %d:\n%s", code, stdout.String())
	}

	if code := Main([]string{"-no-such-flag"}, &stdout, &stderr); code != 2 {
		t.Errorf("bad flag exit %d, want 2", code)
	}
	if code := Main([]string{"-audio", "missing.m4a"}, &stdout, &stderr); code != 2 {
		t.Errorf("missing -audio file exit %d, want 2", code)
	}
}

// clearEnv unsets every variable the configuration reads, for this test.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		for _, p := range []string{"APP_", "HTTP_", "LOG_", "SHUTDOWN_", "STORAGE_", "DATABASE_", "DB_", "LLM_", "STT_", "LINE_", "MOCK_", "SEED_", "BUS_", "TASK_", "RECONCILE_", "AGENT_"} {
			if strings.HasPrefix(k, p) {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}
}

var _ ports.LLMProvider = (*llm.Client)(nil)

// TestConfigSummaryWarnsAboutGPT6WithoutNoneEffort: the summary flags the
// one setting OpenAI's GPT-6 models need for tool calling.
func TestConfigSummaryWarnsAboutGPT6WithoutNoneEffort(t *testing.T) {
	cfg := config.Config{Location: time.UTC, Storage: config.StorageConfig{Driver: config.StorageMemory},
		LLM: config.LLMConfig{Provider: config.LLMOpenAI, BaseURL: "https://api.openai.com/v1", Model: "gpt-6-luna"}}
	if r := checkConfig(cfg, nil); r.Status != Warn || !strings.Contains(hintsText(r), "LLM_REASONING_EFFORT=none") {
		t.Errorf("gpt-6 without effort: %+v", r)
	}
	cfg.LLM.ReasoningEffort = "none"
	if r := checkConfig(cfg, nil); r.Status != Pass {
		t.Errorf("gpt-6 with none: %+v", r)
	}
	cfg.LLM = config.LLMConfig{Provider: config.LLMOpenAI, BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-3.6-flash"}
	if r := checkConfig(cfg, nil); r.Status != Pass {
		t.Errorf("gemini: %+v", r)
	}
}

// TestRejectedAPIKeyOn400GetsTheKeyHint: Google answers a wrong API key
// with HTTP 400 (INVALID_ARGUMENT, API_KEY_INVALID), not 401; the hint
// points at the key, not at the model or the audio.
func TestRejectedAPIKeyOn400GetsTheKeyHint(t *testing.T) {
	cfg := config.LLMConfig{
		BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-3.5-flash-lite",
		STTModel: "gemini-3.5-flash-lite",
	}
	for _, apiErr := range []*llm.APIError{
		{StatusCode: 400, Type: "INVALID_ARGUMENT", Message: "API key not valid. Please pass a valid API key."},
		{StatusCode: 400, Body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`},
	} {
		llmHint := strings.Join(llmHints(cfg, stageFirst, apiErr, false), "\n")
		if !strings.Contains(llmHint, "LLM_API_KEY") || strings.Contains(llmHint, "LLM_TEMPERATURE") {
			t.Errorf("chat hints for %+v = %q, want the LLM_API_KEY hint", apiErr, llmHint)
		}
		sttHint := strings.Join(sttHints(cfg, config.STTModeGemini, fmt.Errorf("transcribe: %w", apiErr)), "\n")
		if !strings.Contains(sttHint, "STT_API_KEY") || strings.Contains(sttHint, "M4A") {
			t.Errorf("speech hints for %+v = %q, want the STT_API_KEY hint", apiErr, sttHint)
		}
	}
	// Another 400 keeps the parameter hints.
	other := &llm.APIError{StatusCode: 400, Message: "Unsupported value: 'temperature'"}
	cfg.Temperature = new(float64)
	if h := strings.Join(llmHints(cfg, stageFirst, other, false), "\n"); strings.Contains(h, "LLM_API_KEY") || !strings.Contains(h, "LLM_TEMPERATURE") {
		t.Errorf("hints for a parameter 400 = %q", h)
	}
}

// TestProviderAndLINEErrorsDoNotPrintSecrets: a provider or proxy whose
// error message repeats the key it was sent, a LINE error that repeats the
// token, and a base URL with a password: the printed report masks every
// configured secret.
func TestProviderAndLINEErrorsDoNotPrintSecrets(t *testing.T) {
	const (
		llmKey  = "sk-SECRET-test-0123456789abcdefghij"
		sttKey  = "sk-STT-SECRET-zzz-9876543210"
		token   = "line-access-token-0123456789"
		secret  = "line-channel-secret-abcdef"
		mockTok = "mock-token-0123456789abcd"
		proxyPW = "s3cr3tpass-proxy"
	)
	f := newFakeLLM(t, func(int, map[string]any) (int, string) {
		return 401, errorReply("Incorrect API key provided: " + llmKey + " (mock " + mockTok + ")")
	}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		_, _ = io.WriteString(w, errorReply("Incorrect API key provided: Bearer "+sttKey))
	})
	lineCfg := fakeLINE(t, map[string]func() (int, string){
		"/v2/bot/info": func() (int, string) {
			return 401, `{"message":"Authentication failed. token ` + token + ` secret ` + secret + `"}`
		},
	})
	u, _ := url.Parse(f.srv.URL + "/v1")
	u.User = url.UserPassword("team", proxyPW)
	cfg := config.Config{
		Location: time.UTC,
		Storage:  config.StorageConfig{Driver: config.StorageMemory},
		LLM: config.LLMConfig{
			Provider: config.LLMOpenAI, BaseURL: u.String(), APIKey: llmKey, STTAPIKey: sttKey, Model: "m",
			Timeout: 5 * time.Second, STTModel: "gpt-transcribe", STTMode: config.STTModeAuto,
		},
		LINE: config.LINEConfig{ChannelSecret: secret, ChannelAccessToken: token},
		Mock: config.MockChannelConfig{Enabled: true, Token: mockTok},
	}
	c := &Checker{Config: cfg, LINE: lineAdapter(t, lineCfg), Storage: fakeStorage(pass("資料庫", "ok"))}
	var out bytes.Buffer
	c.Run(context.Background(), &out)
	text := out.String()
	for _, s := range []string{llmKey, sttKey, token, secret, mockTok, proxyPW} {
		if strings.Contains(text, s) {
			t.Errorf("output leaks %q:\n%s", s, text)
		}
	}
	if !strings.Contains(text, "sk-…ghij") {
		t.Errorf("the provider's message lost its masked key:\n%s", text)
	}

	// A secret that clip cut off at the end of a message is masked too.
	r := newRedactor(cfg)
	if got := r.text(clip("HTTP 401：key "+llmKey, 20)); strings.Contains(got, llmKey[:6]) {
		t.Errorf("clipped secret printed: %q", got)
	}
	if got := maskSecret("short"); got != "****" {
		t.Errorf("short secret masked as %q", got)
	}
}

// TestUnreachableProviderHintHidesTheURLPassword: the hint for an
// unreachable LLM_BASE_URL shows the URL without its password.
func TestUnreachableProviderHintHidesTheURLPassword(t *testing.T) {
	cfg := config.LLMConfig{BaseURL: "https://team:s3cr3tpass@litellm.example.com/v1"}
	h := strings.Join(llmHints(cfg, stageFirst, errors.New("dial tcp: no such host"), false), "\n")
	if strings.Contains(h, "s3cr3tpass") || !strings.Contains(h, "litellm.example.com") {
		t.Errorf("hint = %q", h)
	}
}
