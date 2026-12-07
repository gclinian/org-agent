package llm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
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
