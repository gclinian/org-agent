package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// geminiTranscribeRequest is the decoded body of a native Gemini
// transcription, with every field the client may send.
type geminiTranscribeRequest struct {
	Contents []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text       *string `json:"text"`
			InlineData *struct {
				MimeType string `json:"mime_type"`
				Data     string `json:"data"`
			} `json:"inline_data"`
		} `json:"parts"`
	} `json:"contents"`
	GenerationConfig *struct {
		Temperature *float64 `json:"temperature"`
	} `json:"generationConfig"`
}

func decodeGemini(t *testing.T, req captured) geminiTranscribeRequest {
	t.Helper()
	var out geminiTranscribeRequest
	dec := json.NewDecoder(bytes.NewReader(req.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("body is not the expected JSON: %v\n%.400s", err, req.Body)
	}
	if len(out.Contents) != 1 || out.Contents[0].Role != "user" {
		t.Fatalf("contents = %+v", out.Contents)
	}
	return out
}

const geminiOKBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"  明天下午三點開會 \n"}]},"finishReason":"STOP"}],
 "usageMetadata":{"promptTokenCount":10},"modelVersion":"gemini-3.5-flash-lite"}`

func TestTranscribeGeminiNative(t *testing.T) {
	for _, tc := range []struct{ name, base, model string }{
		{"OpenAI-compatible base", "/v1beta/openai/", "gemini-3.5-flash-lite"},
		{"native root", "/v1beta", "models/gemini-3.5-flash-lite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScriptedServer(t, respondJSON(200, geminiOKBody))
			c, _ := newTestClient(t, Config{
				BaseURL: "https://chat.example.com/v1", APIKey: "chat-key",
				STTBaseURL: srv.URL + tc.base, STTAPIKey: "g-key", STTModel: tc.model, STTMode: STTModeGemini,
			})
			audio := []byte("\x00\x01fake-m4a-bytes\xff\"\\")
			text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{
				Audio: bytes.NewReader(audio), Filename: "voice.m4a", ContentType: "audio/x-m4a",
				Language: "zh", Prompt: "以下是繁體中文（台灣）的語音訊息。",
			})
			if err != nil {
				t.Fatal(err)
			}
			if text != "明天下午三點開會" {
				t.Fatalf("text = %q", text)
			}
			req := srv.request(t, 0)
			if req.Method != http.MethodPost || req.Path != "/v1beta/models/gemini-3.5-flash-lite:generateContent" {
				t.Fatalf("got %s %s", req.Method, req.Path)
			}
			if got := req.Header.Get("x-goog-api-key"); got != "g-key" {
				t.Fatalf("x-goog-api-key = %q", got)
			}
			if _, ok := req.Header["Authorization"]; ok {
				t.Fatalf("Authorization must not be sent to the native API: %q", req.Header.Get("Authorization"))
			}
			if ct := req.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Content-Type = %q", ct)
			}
			body := decodeGemini(t, req)
			parts := body.Contents[0].Parts
			if len(parts) != 2 || parts[0].Text == nil || parts[0].InlineData != nil || parts[1].InlineData == nil || parts[1].Text != nil {
				t.Fatalf("parts = %+v", parts)
			}
			for _, want := range []string{"verbatim", "transcript only", `"zh"`, "以下是繁體中文（台灣）的語音訊息。"} {
				if !strings.Contains(*parts[0].Text, want) {
					t.Errorf("instruction lacks %q:\n%s", want, *parts[0].Text)
				}
			}
			if parts[1].InlineData.MimeType != "audio/m4a" {
				t.Errorf("mime_type = %q, want audio/m4a", parts[1].InlineData.MimeType)
			}
			if got, err := base64.StdEncoding.DecodeString(parts[1].InlineData.Data); err != nil || !bytes.Equal(got, audio) {
				t.Fatalf("audio round trip = %q, %v", got, err)
			}
			if body.GenerationConfig == nil || body.GenerationConfig.Temperature == nil || *body.GenerationConfig.Temperature != 0 {
				t.Fatalf("generationConfig = %+v", body.GenerationConfig)
			}
			assertJSONEqual(t, req.Body, `{"contents":[{"role":"user","parts":[{"text":`+mustMarshal(t, *parts[0].Text)+`},
				{"inline_data":{"mime_type":"audio/m4a","data":"`+base64.StdEncoding.EncodeToString(audio)+`"}}]}],
				"generationConfig":{"temperature":0}}`)
		})
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTranscribeGeminiDedicatedModel(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200,
		`{"candidates":[{"content":{"parts":[{"audioTranscription":{"text":" 請幫我約小明 "}},{"audio_transcription":{"text":"開會"}}]}}]}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL + "/v1beta/openai", APIKey: "k", STTModel: "gemini-3.5-transcribe", STTMode: STTModeGemini})
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("abc"), Language: "zh", Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if text != "請幫我約小明 開會" {
		t.Fatalf("text = %q", text)
	}
	req := srv.request(t, 0)
	if req.Path != "/v1beta/models/gemini-3.5-transcribe:generateContent" {
		t.Fatalf("path = %s", req.Path)
	}
	assertJSONEqual(t, req.Body, `{"contents":[{"role":"user","parts":[{"inline_data":{"mime_type":"audio/m4a","data":"YWJj"}}]}]}`)
}

func TestGeminiAudioMIME(t *testing.T) {
	cases := []struct{ contentType, filename, want string }{
		{"audio/x-m4a", "", "audio/m4a"},
		{"audio/mp4", "", "audio/m4a"},
		{"audio/m4a", "", "audio/m4a"},
		{"", "voice.mp4", "audio/m4a"},
		{"", "voice.m4a", "audio/m4a"},
		{"audio/mpeg", "", "audio/mp3"},
		{"", "a.mp3", "audio/mp3"},
		{"audio/x-wav", "", "audio/wav"},
		{"audio/wave", "", "audio/wav"},
		{"audio/aac", "", "audio/aac"},
		{"audio/ogg", "", "audio/ogg"},
		{"audio/x-flac", "", "audio/flac"},
		{"audio/opus", "", "audio/opus"},
		{"audio/x-aiff", "", "audio/aiff"},
		{"audio/webm", "", "audio/webm"},
		{"application/octet-stream", "", "audio/m4a"},
		{"", "", "audio/m4a"},
	}
	for _, tc := range cases {
		if got := geminiAudioMIME(ports.TranscribeRequest{ContentType: tc.contentType, Filename: tc.filename}); got != tc.want {
			t.Errorf("geminiAudioMIME(%q, %q) = %q, want %q", tc.contentType, tc.filename, got, tc.want)
		}
	}
}

func TestTranscribeGeminiResponses(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		want       string
		wantErr    string
		apiStatus  int
	}{
		{name: "thoughts are skipped and parts joined", status: 200,
			body: `{"candidates":[{"content":{"parts":[{"text":"thinking…","thought":true},{"text":"明天"},{"text":"開會"}]}},{"content":{"parts":[{"text":"second candidate"}]}}]}`,
			want: "明天開會"},
		{name: "unknown fields are ignored", status: 200,
			body: `{"candidates":[{"content":{"parts":[{"text":"好","thoughtSignature":"abc"}]},"safetyRatings":[]}],"usageMetadata":{}}`, want: "好"},
		{name: "empty transcript", status: 200, body: `{"candidates":[{"content":{"parts":[{"text":"  "}]},"finishReason":"STOP"}]}`, want: ""},
		{name: "blocked prompt", status: 200, body: `{"promptFeedback":{"blockReason":"SAFETY"}}`, wantErr: "SAFETY"},
		{name: "blocked prompt in snake case", status: 200, body: `{"prompt_feedback":{"block_reason":"OTHER"}}`, wantErr: "OTHER"},
		{name: "no candidates", status: 200, body: `{}`, wantErr: "no candidates"},
		{name: "candidate stopped for safety", status: 200, body: `{"candidates":[{"finishReason":"SAFETY"}]}`, wantErr: "SAFETY"},
		{name: "error envelope on 200", status: 200,
			body: `{"error":{"code":400,"message":"Unsupported MIME type","status":"INVALID_ARGUMENT"}}`, apiStatus: 200},
		{name: "Google error envelope", status: 403,
			body: `{"error":{"code":403,"message":"API key not valid","status":"PERMISSION_DENIED"}}`, apiStatus: 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScriptedServer(t, respondJSON(tc.status, tc.body))
			c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "gemini-3.5-flash-lite", STTMode: STTModeGemini})
			text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")})
			switch {
			case tc.apiStatus != 0:
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.apiStatus || apiErr.Message == "" || apiErr.Type == "" {
					t.Fatalf("err = %v, want an *APIError with HTTP %d", err, tc.apiStatus)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one naming %q", err, tc.wantErr)
				}
			default:
				if err != nil || text != tc.want {
					t.Fatalf("text = %q err = %v, want %q", text, err, tc.want)
				}
			}
			if srv.hits.Load() != 1 {
				t.Fatalf("attempts = %d", srv.hits.Load())
			}
		})
	}
}

func TestTranscribeGeminiRetriesWithSameBody(t *testing.T) {
	srv := newScriptedServer(t,
		respondJSON(503, `{"error":{"code":503,"message":"overloaded","status":"UNAVAILABLE"}}`),
		respondJSON(200, geminiOKBody),
	)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTAPIKey: "g", STTModel: "gemini-3.5-flash-lite", STTMode: STTModeGemini})
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("audio-bytes")})
	if err != nil || text != "明天下午三點開會" {
		t.Fatalf("text = %q err = %v", text, err)
	}
	if srv.hits.Load() != 2 || !bytes.Equal(srv.request(t, 0).Body, srv.request(t, 1).Body) {
		t.Fatal("the retry must re-send the same body")
	}
	if srv.request(t, 1).Header.Get("x-goog-api-key") != "g" {
		t.Fatal("the retry lost the key header")
	}
}

func TestTranscribeOffMode(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"text":"x"}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "gpt-transcribe", STTMode: "off"})
	_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")})
	if !errors.Is(err, ErrSTTNotConfigured) || !errors.Is(err, ports.ErrTranscriptionUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if srv.hits.Load() != 0 {
		t.Fatal("STTModeOff must not call the provider")
	}
	if c.STTMode() != STTModeOff || c.STTModel() != "gpt-transcribe" {
		t.Fatalf("STTMode() = %q STTModel() = %q", c.STTMode(), c.STTModel())
	}
}

func TestTranscribeGPTTranscribeLanguages(t *testing.T) {
	for _, tc := range []struct{ model, field, absent string }{
		{"gpt-transcribe", "languages[]", "language"},
		{"gpt-transcribe-2026-11-01", "languages[]", "language"},
		{"whisper-1", "language", "languages[]"},
		{"gpt-4o-mini-transcribe", "language", "languages[]"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			srv := newScriptedServer(t, respondJSON(200, `{"text":" 好 ","languages":["zh"],"usage":{"type":"duration","seconds":3}}`))
			c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: tc.model})
			text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a"), Language: "zh"})
			if err != nil || text != "好" {
				t.Fatalf("text = %q err = %v", text, err)
			}
			parts := parseForm(t, srv.request(t, 0))
			if got := string(parts[tc.field].data); got != "zh" {
				t.Errorf("field %s = %q, want zh", tc.field, got)
			}
			if _, ok := parts[tc.absent]; ok {
				t.Errorf("field %s must not be sent for %s", tc.absent, tc.model)
			}
		})
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTranscribeRejectedIsLoggedOnce(t *testing.T) {
	long := strings.Repeat("詳細說明", 200)
	srv := newScriptedServer(t, respondJSON(400,
		`{"error":{"code":400,"message":"Invalid audio format \"m4a\". `+long+`","status":"INVALID_ARGUMENT"}}`))
	var logs syncBuffer
	c, rec := newTestClient(t, Config{
		BaseURL: srv.URL, STTAPIKey: "secret-key", STTModel: "gemini-3.5-flash-lite", STTMode: STTModeChat,
		Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	audio := "UNIQUE-AUDIO-PAYLOAD"
	_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader(audio)})
	if !errors.Is(err, ports.ErrTranscriptionUnavailable) {
		t.Fatalf("err = %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("the *APIError is lost: %v", err)
	}
	if srv.hits.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatal("a rejected request must not be retried")
	}
	var errorLines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["level"] == "ERROR" {
			errorLines = append(errorLines, rec)
		}
	}
	if len(errorLines) != 1 {
		t.Fatalf("error log lines = %d, want 1:\n%s", len(errorLines), logs.String())
	}
	got := errorLines[0]
	msg, _ := got["provider_message"].(string)
	if got["status"] != float64(400) || !strings.HasPrefix(msg, `Invalid audio format "m4a".`) ||
		len([]rune(msg)) > maxLoggedProviderMessage+1 {
		t.Fatalf("error log = %v", got)
	}
	all := logs.String()
	for _, secret := range []string{"secret-key", audio, base64.StdEncoding.EncodeToString([]byte(audio))} {
		if strings.Contains(all, secret) {
			t.Fatalf("the log leaks %q:\n%s", secret, all)
		}
	}
}

func TestChatReasoningEffort(t *testing.T) {
	for _, effort := range []string{"none", ""} {
		srv := newScriptedServer(t, respondJSON(200, okChatBody))
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, ReasoningEffort: effort})
		if _, err := c.Chat(context.Background(), ports.ChatRequest{Messages: []domain.ChatMessage{{Role: domain.ChatRoleUser, Content: "hi"}}}); err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(srv.request(t, 0).Body, &body); err != nil {
			t.Fatal(err)
		}
		got, present := body["reasoning_effort"]
		switch {
		case effort == "" && present:
			t.Errorf("reasoning_effort must be omitted when empty, got %v", got)
		case effort != "" && got != effort:
			t.Errorf("reasoning_effort = %v, want %q", got, effort)
		}
	}

	// It is a chat setting: a chat-mode transcription goes to the STT model
	// without it.
	srv := newScriptedServer(t, respondJSON(200, `{"choices":[{"message":{"content":"ok"}}]}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, ReasoningEffort: "none", STTModel: "m", STTMode: STTModeChat})
	if _, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(srv.request(t, 0).Body, []byte("reasoning_effort")) {
		t.Error("a transcription request must not carry reasoning_effort")
	}
}
