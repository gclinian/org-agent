package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// defaultAudioFilename is used when TranscribeRequest.Filename is empty.
const defaultAudioFilename = "audio.m4a"

// ErrAudioTooLarge is returned by Transcribe when the audio exceeds
// MaxAudioBytes.
var ErrAudioTooLarge = fmt.Errorf("llm: audio exceeds the %d MB upload limit", MaxAudioBytes>>20)

// Transcribe implements ports.Transcriber. It posts the audio to
// {STTBaseURL}/audio/transcriptions and returns the trimmed text. The audio
// is buffered (at most MaxAudioBytes) so the upload can be retried.
func (c *Client) Transcribe(ctx context.Context, req ports.TranscribeRequest) (string, error) {
	if c.sttModel == "" {
		return "", ErrSTTNotConfigured
	}
	if req.Audio == nil {
		return "", errors.New("llm: transcribe: no audio")
	}
	audio, err := io.ReadAll(io.LimitReader(req.Audio, MaxAudioBytes+1))
	if err != nil {
		return "", fmt.Errorf("llm: transcribe: read audio: %w", err)
	}
	if len(audio) > MaxAudioBytes {
		return "", ErrAudioTooLarge
	}
	if len(audio) == 0 {
		return "", errors.New("llm: transcribe: audio is empty")
	}

	body, contentType, err := c.buildTranscribeBody(req, audio)
	if err != nil {
		return "", err
	}
	start := time.Now()
	resp, err := c.do(ctx, outbound{
		op:          "transcribe",
		url:         c.sttURL,
		apiKey:      c.sttAPIKey,
		contentType: contentType,
		body:        body,
	})
	if err != nil {
		return "", err
	}
	text, err := parseTranscription(resp)
	if err != nil {
		return "", err
	}
	c.log.DebugContext(ctx, "llm transcription completed",
		slog.String("model", c.sttModel),
		slog.Int("audio_bytes", len(audio)),
		slog.Int("text_chars", len([]rune(text))),
		slog.Duration("duration", time.Since(start)))
	return text, nil
}

// buildTranscribeBody renders the multipart/form-data upload.
func (c *Client) buildTranscribeBody(req ports.TranscribeRequest, audio []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	filename := strings.TrimSpace(req.Filename)
	if filename == "" {
		filename = defaultAudioFilename
	}
	partType := strings.TrimSpace(req.ContentType)
	if partType == "" {
		partType = "application/octet-stream"
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
		"name":     "file",
		"filename": filename,
	}))
	h.Set("Content-Type", partType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return nil, "", fmt.Errorf("llm: transcribe: build form: %w", err)
	}
	if _, err := part.Write(audio); err != nil {
		return nil, "", fmt.Errorf("llm: transcribe: build form: %w", err)
	}

	fields := [][2]string{
		{"model", c.sttModel},
		{"language", strings.TrimSpace(req.Language)},
		{"prompt", req.Prompt},
		{"response_format", "json"},
	}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, "", fmt.Errorf("llm: transcribe: build form: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", fmt.Errorf("llm: transcribe: build form: %w", err)
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// parseTranscription accepts {"text": "..."} JSON as well as a plain-text
// body, and rejects a JSON error envelope. The body's shape decides, not the
// Content-Type, because proxies are not always accurate about it.
func parseTranscription(resp *response) (string, error) {
	trimmed := bytes.TrimSpace(resp.body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return string(trimmed), nil
	}
	if _, _, _, ok := parseErrorEnvelope(trimmed); ok {
		return "", newAPIError(resp.status, resp.body)
	}
	var out struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return "", fmt.Errorf("llm: transcribe: decode response: %w", err)
	}
	if out.Text == nil {
		return "", errors.New("llm: transcribe: response has no text field")
	}
	return strings.TrimSpace(*out.Text), nil
}
