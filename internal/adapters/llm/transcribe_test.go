package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/ports"
)

// formPart is one decoded multipart part.
type formPart struct {
	filename    string
	contentType string
	data        []byte
}

func parseForm(t *testing.T, req captured) map[string]formPart {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("Content-Type = %q (%v)", req.Header.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(bytes.NewReader(req.Body), params["boundary"])
	parts := map[string]formPart{}
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return parts
		}
		if err != nil {
			t.Fatalf("multipart: %v", err)
		}
		data, err := io.ReadAll(p)
		if err != nil {
			t.Fatalf("multipart read: %v", err)
		}
		parts[p.FormName()] = formPart{filename: p.FileName(), contentType: p.Header.Get("Content-Type"), data: data}
	}
}

func TestTranscribeMultipart(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"text":"  明天下午三點開會 \n"}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL + "/v1/", APIKey: "sk-chat", STTModel: "whisper-1"})
	audio := []byte("\x00\x01fake-m4a-bytes\xff")

	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{
		Audio:       bytes.NewReader(audio),
		Filename:    "voice.m4a",
		ContentType: "audio/m4a",
		Language:    "zh",
		Prompt:      "以下是繁體中文的語音訊息。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if text != "明天下午三點開會" {
		t.Fatalf("text = %q", text)
	}
	req := srv.request(t, 0)
	if req.Method != http.MethodPost || req.Path != "/v1/audio/transcriptions" {
		t.Fatalf("got %s %s", req.Method, req.Path)
	}
	if h := req.Header.Get("Authorization"); h != "Bearer sk-chat" {
		t.Fatalf("Authorization = %q", h)
	}
	parts := parseForm(t, req)
	file := parts["file"]
	if !bytes.Equal(file.data, audio) || file.filename != "voice.m4a" || file.contentType != "audio/m4a" {
		t.Fatalf("file part = %+v", file)
	}
	for name, want := range map[string]string{
		"model": "whisper-1", "language": "zh", "prompt": "以下是繁體中文的語音訊息。", "response_format": "json",
	} {
		if got := string(parts[name].data); got != want {
			t.Errorf("field %s = %q, want %q", name, got, want)
		}
	}
	if len(parts) != 5 {
		t.Fatalf("unexpected parts: %d", len(parts))
	}
}

func TestTranscribeDefaultsAndSeparateEndpoint(t *testing.T) {
	chat := newScriptedServer(t, respondJSON(200, okChatBody))
	stt := newScriptedServer(t, respondJSON(200, `{"text":"好"}`))
	c, _ := newTestClient(t, Config{
		BaseURL: chat.URL, APIKey: "chat-key",
		STTBaseURL: stt.URL + "/openai", STTAPIKey: "stt-key", STTModel: "gpt-4o-mini-transcribe",
	})
	if _, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("abc")}); err != nil {
		t.Fatal(err)
	}
	if chat.hits.Load() != 0 {
		t.Fatal("transcription must not hit the chat base URL")
	}
	req := stt.request(t, 0)
	if req.Path != "/openai/audio/transcriptions" || req.Header.Get("Authorization") != "Bearer stt-key" {
		t.Fatalf("path %s auth %q", req.Path, req.Header.Get("Authorization"))
	}
	parts := parseForm(t, req)
	if f := parts["file"]; f.filename != "audio.m4a" || f.contentType != "application/octet-stream" || string(f.data) != "abc" {
		t.Fatalf("file part = %+v", f)
	}
	if _, ok := parts["language"]; ok {
		t.Fatal("language must be omitted when empty")
	}
	if _, ok := parts["prompt"]; ok {
		t.Fatal("prompt must be omitted when empty")
	}
	if string(parts["model"].data) != "gpt-4o-mini-transcribe" {
		t.Fatalf("model = %q", parts["model"].data)
	}
}

func TestTranscribePlainTextResponse(t *testing.T) {
	srv := newScriptedServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "\n 請幫我約小明開會 \n")
	})
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("abc")})
	if err != nil {
		t.Fatal(err)
	}
	if text != "請幫我約小明開會" {
		t.Fatalf("text = %q", text)
	}
}

func TestTranscribeRetriesWithSameBody(t *testing.T) {
	srv := newScriptedServer(t,
		respondJSON(500, `{"error":{"message":"busy"}}`),
		respondJSON(200, `{"text":"ok"}`),
	)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("audio-bytes")})
	if err != nil || text != "ok" {
		t.Fatalf("text = %q err = %v", text, err)
	}
	if srv.hits.Load() != 2 {
		t.Fatalf("attempts = %d", srv.hits.Load())
	}
	if f := parseForm(t, srv.request(t, 1))["file"]; string(f.data) != "audio-bytes" {
		t.Fatalf("retried file part = %q", f.data)
	}
}

func TestTranscribeErrors(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"text":"x"}`))

	t.Run("not configured", func(t *testing.T) {
		c, _ := newTestClient(t, Config{BaseURL: srv.URL})
		_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")})
		if !errors.Is(err, ErrSTTNotConfigured) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("oversize", func(t *testing.T) {
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
		audio := io.LimitReader(zeroReader{}, MaxAudioBytes+1)
		_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: audio})
		if !errors.Is(err, ErrAudioTooLarge) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("nil audio", func(t *testing.T) {
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
		if _, err := c.Transcribe(context.Background(), ports.TranscribeRequest{}); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("empty audio", func(t *testing.T) {
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
		if _, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("")}); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("audio read error", func(t *testing.T) {
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
		boom := errors.New("boom")
		_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: errReader{boom}})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
	})
	if n := srv.hits.Load(); n != 0 {
		t.Fatalf("rejected requests reached the server %d times", n)
	}

	t.Run("exactly max size is accepted", func(t *testing.T) {
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
		audio := io.LimitReader(zeroReader{}, MaxAudioBytes)
		if _, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: audio}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTranscribeErrorResponses(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"error envelope on 200": respondJSON(200, `{"error":{"message":"bad audio","type":"invalid_request_error"}}`),
		"400":                   respondJSON(400, `{"error":{"message":"bad audio","type":"invalid_request_error"}}`),
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newScriptedServer(t, h)
			c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
			_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Message != "bad audio" {
				t.Fatalf("err = %v", err)
			}
			if srv.hits.Load() != 1 {
				t.Fatalf("attempts = %d", srv.hits.Load())
			}
		})
	}
	t.Run("json without text", func(t *testing.T) {
		srv := newScriptedServer(t, respondJSON(200, `{"duration":1.2}`))
		c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1"})
		if _, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")}); err == nil {
			t.Fatal("expected error")
		}
	})
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// chatTranscribeRequest is the decoded body of a chat-mode transcription.
type chatTranscribeRequest struct {
	Model       string   `json:"model"`
	Temperature *float64 `json:"temperature"`
	Messages    []struct {
		Role    string `json:"role"`
		Content []struct {
			Type       string `json:"type"`
			Text       string `json:"text"`
			InputAudio *struct {
				Data   string `json:"data"`
				Format string `json:"format"`
			} `json:"input_audio"`
		} `json:"content"`
	} `json:"messages"`
}

func decodeChatTranscribe(t *testing.T, req captured) chatTranscribeRequest {
	t.Helper()
	var out chatTranscribeRequest
	if err := json.Unmarshal(req.Body, &out); err != nil {
		t.Fatalf("body is not JSON: %v\n%.300s", err, req.Body)
	}
	if len(out.Messages) != 1 || out.Messages[0].Role != "user" || len(out.Messages[0].Content) != 2 {
		t.Fatalf("messages = %+v", out.Messages)
	}
	return out
}

func TestTranscribeChatMode(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"model":"gemini-2.5-flash","choices":[{"message":{"role":"assistant","content":"  明天下午三點開會 \n"},"finish_reason":"stop"}]}`))
	c, _ := newTestClient(t, Config{
		BaseURL: "https://chat.example.com/v1", STTBaseURL: srv.URL + "/v1beta/openai/",
		STTAPIKey: "g-key", STTModel: "gemini-2.5-flash", STTMode: STTModeChat,
	})
	audio := []byte("\x00\x01fake-m4a-bytes\xff\"\\")
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{
		Audio:       bytes.NewReader(audio),
		Filename:    "voice.m4a",
		ContentType: "audio/x-m4a",
		Language:    "zh",
		Prompt:      "以下是繁體中文（台灣）的語音訊息。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if text != "明天下午三點開會" {
		t.Fatalf("text = %q", text)
	}
	req := srv.request(t, 0)
	if req.Path != "/v1beta/openai/chat/completions" || req.Header.Get("Authorization") != "Bearer g-key" ||
		req.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("path %s auth %q type %q", req.Path, req.Header.Get("Authorization"), req.Header.Get("Content-Type"))
	}
	body := decodeChatTranscribe(t, req)
	if body.Model != "gemini-2.5-flash" || body.Temperature == nil || *body.Temperature != 0 {
		t.Fatalf("model %q temperature %v", body.Model, body.Temperature)
	}
	instr, part := body.Messages[0].Content[0], body.Messages[0].Content[1]
	if instr.Type != "text" {
		t.Fatalf("first part = %+v", instr)
	}
	for _, want := range []string{"verbatim", "language that is spoken", "transcript only", "commentary", `"zh"`, "以下是繁體中文（台灣）的語音訊息。"} {
		if !strings.Contains(instr.Text, want) {
			t.Errorf("instruction lacks %q:\n%s", want, instr.Text)
		}
	}
	if part.Type != "input_audio" || part.InputAudio == nil || part.InputAudio.Format != "m4a" {
		t.Fatalf("audio part = %+v", part)
	}
	if got, err := base64.StdEncoding.DecodeString(part.InputAudio.Data); err != nil || !bytes.Equal(got, audio) {
		t.Fatalf("audio data round trip = %q, %v", got, err)
	}
}

func TestTranscribeChatModeOmitsEmptyHints(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"choices":[{"message":{"content":[{"type":"text","text":"好"}]}}]}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "gemini-2.5-flash", STTMode: "CHAT"})
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("abc")})
	if err != nil || text != "好" {
		t.Fatalf("text = %q err = %v", text, err)
	}
	instr := decodeChatTranscribe(t, srv.request(t, 0)).Messages[0].Content[0].Text
	if strings.Contains(instr, "ISO-639-1") || strings.Contains(instr, "Context") {
		t.Fatalf("instruction mentions absent hints:\n%s", instr)
	}
}

func TestTranscribeChatModeRetriesWithSameBody(t *testing.T) {
	srv := newScriptedServer(t,
		respondJSON(503, `{"error":{"message":"overloaded"}}`),
		respondJSON(200, `{"choices":[{"message":{"content":"ok"}}]}`),
	)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "m", STTMode: STTModeChat})
	text, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("audio-bytes")})
	if err != nil || text != "ok" {
		t.Fatalf("text = %q err = %v", text, err)
	}
	if !bytes.Equal(srv.request(t, 0).Body, srv.request(t, 1).Body) {
		t.Fatal("the retry sent a different body")
	}
}

func TestSTTModeResolution(t *testing.T) {
	cases := []struct {
		name, base, sttBase, mode string
		want, path                string
	}{
		{"auto on OpenAI", "https://api.openai.com/v1", "", "", STTModeTranscriptions, "/audio/transcriptions"},
		{"auto on Gemini", "https://generativelanguage.googleapis.com/v1beta/openai/", "", STTModeAuto, STTModeGemini, "/v1beta/models/s:generateContent"},
		{"auto on Gemini host in upper case", "https://GenerativeLanguage.googleapis.com/v1beta/openai", "", "auto", STTModeGemini, "/v1beta/models/s:generateContent"},
		{"auto on the native Gemini root", "https://generativelanguage.googleapis.com/v1beta", "", "", STTModeGemini, "/v1beta/models/s:generateContent"},
		{"auto follows the STT base to Gemini", "https://api.openai.com/v1", "https://generativelanguage.googleapis.com/v1beta/openai", "", STTModeGemini, "/v1beta/models/s:generateContent"},
		{"forced chat on Gemini", "https://generativelanguage.googleapis.com/v1beta/openai", "", "chat", STTModeChat, "/v1beta/openai/chat/completions"},
		{"forced gemini", "http://proxy.local/v1beta", "", "GEMINI", STTModeGemini, "/v1beta/models/s:generateContent"},
		{"auto follows the STT base, not the chat base", "https://generativelanguage.googleapis.com/v1beta/openai", "https://api.openai.com/v1", "", STTModeTranscriptions, "/audio/transcriptions"},
		{"auto on LiteLLM", "http://litellm:4000", "", "auto", STTModeTranscriptions, "/audio/transcriptions"},
		{"forced transcriptions on Gemini", "https://generativelanguage.googleapis.com/v1beta/openai", "", " Transcriptions ", STTModeTranscriptions, "/audio/transcriptions"},
		{"forced chat", "http://litellm:4000/v1", "", "chat", STTModeChat, "/chat/completions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Config{BaseURL: tc.base, STTBaseURL: tc.sttBase, Model: "m", STTModel: "s", STTMode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			if c.STTMode() != tc.want || !strings.HasSuffix(c.sttURL, tc.path) {
				t.Fatalf("mode %q url %q, want %q …%s", c.STTMode(), c.sttURL, tc.want, tc.path)
			}
		})
	}
	if _, err := New(Config{BaseURL: "https://api.openai.com/v1", Model: "m", STTMode: "whisper"}); err == nil {
		t.Fatal("an unknown STTMode must be rejected")
	}
	for _, tc := range []struct{ mode, model, want string }{
		{"off", "gpt-transcribe", STTModeOff},
		{"", "", STTModeOff},
		{"chat", " ", STTModeOff},
		{"transcriptions", " gpt-transcribe ", STTModeTranscriptions},
	} {
		c, err := New(Config{BaseURL: "https://api.openai.com/v1", Model: "m", STTModel: tc.model, STTMode: tc.mode})
		if err != nil {
			t.Fatal(err)
		}
		if c.STTMode() != tc.want || c.STTModel() != strings.TrimSpace(tc.model) {
			t.Errorf("mode %q model %q: STTMode() = %q STTModel() = %q, want %q", tc.mode, tc.model, c.STTMode(), c.STTModel(), tc.want)
		}
	}
}

func TestTranscribeUnavailable(t *testing.T) {
	if !errors.Is(ErrSTTNotConfigured, ports.ErrTranscriptionUnavailable) {
		t.Fatal("ErrSTTNotConfigured must wrap ports.ErrTranscriptionUnavailable")
	}
	for _, mode := range []string{STTModeTranscriptions, STTModeChat, STTModeGemini} {
		for _, status := range []int{400, 401, 403, 404, 405, 413, 415, 422} {
			t.Run(fmt.Sprintf("%s %d", mode, status), func(t *testing.T) {
				srv := newScriptedServer(t, respondJSON(status, `{"error":{"message":"Not Found","status":"NOT_FOUND"}}`))
				c, rec := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1", STTMode: mode})
				_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")})
				if !errors.Is(err, ports.ErrTranscriptionUnavailable) {
					t.Fatalf("err = %v, want ErrTranscriptionUnavailable", err)
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
					t.Fatalf("the provider error is lost: %v", err)
				}
				if srv.hits.Load() != 1 || len(rec.recorded()) != 0 {
					t.Fatalf("attempts = %d, waits = %v: must not retry", srv.hits.Load(), rec.recorded())
				}
			})
		}
	}
	t.Run("temporary failures stay temporary and are retried", func(t *testing.T) {
		for _, mode := range []string{STTModeTranscriptions, STTModeChat, STTModeGemini} {
			for _, status := range []int{408, 425, 429, 500, 503} {
				srv := newScriptedServer(t, respondJSON(status, `{"error":{"message":"x"}}`))
				c, _ := newTestClient(t, Config{BaseURL: srv.URL, STTModel: "whisper-1", STTMode: mode, MaxRetries: 1})
				_, err := c.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("a")})
				if err == nil || errors.Is(err, ports.ErrTranscriptionUnavailable) {
					t.Fatalf("%s HTTP %d: err = %v", mode, status, err)
				}
				if srv.hits.Load() != 2 {
					t.Fatalf("%s HTTP %d: attempts = %d, want a retry", mode, status, srv.hits.Load())
				}
			}
		}
	})
}

func TestAudioFormat(t *testing.T) {
	cases := []struct{ contentType, filename, want string }{
		{"audio/x-m4a", "voice.m4a", "m4a"},
		{"audio/m4a", "", "m4a"},
		{"audio/mp4; codecs=mp4a.40.2", "voice.m4a", "m4a"},
		{"audio/mpeg", "x.bin", "mp3"},
		{"audio/wav", "", "wav"},
		{"AUDIO/OGG", "", "ogg"},
		{"application/octet-stream", "clip.WAV", "wav"},
		{"", "clip.mp3", "mp3"},
		{"", "", "m4a"},
		{"not a type", "clip", "m4a"},
	}
	for _, tc := range cases {
		got := audioFormat(ports.TranscribeRequest{ContentType: tc.contentType, Filename: tc.filename})
		if got != tc.want {
			t.Errorf("audioFormat(%q, %q) = %q, want %q", tc.contentType, tc.filename, got, tc.want)
		}
	}
}

// TestTranscribeBodyBuffersAudioOnce bounds the memory a transcription
// allocates for its request body: the audio is streamed into the body, not
// read into a separate buffer and copied again.
func TestTranscribeBodyBuffersAudioOnce(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts; run without -race")
	}
	const size = 8 << 20
	audio := bytes.Repeat([]byte{0x5a}, size)
	allocated := func(build func()) uint64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		build()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	c, _ := newTestClient(t, Config{BaseURL: "http://stt.test", STTModel: "m"})

	got := allocated(func() {
		if _, _, _, err := c.buildTranscribeBody(ports.TranscribeRequest{Audio: bytes.NewReader(audio)}); err != nil {
			t.Fatal(err)
		}
	})
	if limit := uint64(size + size/4); got > limit {
		t.Errorf("multipart body allocated %d bytes for %d bytes of audio (limit %d)", got, size, limit)
	}

	got = allocated(func() {
		if _, _, err := c.buildChatTranscribeBody(ports.TranscribeRequest{Audio: bytes.NewReader(audio)}); err != nil {
			t.Fatal(err)
		}
	})
	if limit := uint64(base64.StdEncoding.EncodedLen(size) + size/4); got > limit {
		t.Errorf("chat body allocated %d bytes for %d bytes of audio (limit %d)", got, size, limit)
	}

	got = allocated(func() {
		if _, _, err := c.buildGeminiTranscribeBody(ports.TranscribeRequest{Audio: bytes.NewReader(audio)}); err != nil {
			t.Fatal(err)
		}
	})
	if limit := uint64(base64.StdEncoding.EncodedLen(size) + size/4); got > limit {
		t.Errorf("gemini body allocated %d bytes for %d bytes of audio (limit %d)", got, size, limit)
	}
}
