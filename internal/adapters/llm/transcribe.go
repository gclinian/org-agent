package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/ports"
)

// defaultAudioFilename is used when TranscribeRequest.Filename is empty.
const defaultAudioFilename = "audio.m4a"

// ErrAudioTooLarge is returned by Transcribe when the audio exceeds
// MaxAudioBytes.
var ErrAudioTooLarge = fmt.Errorf("llm: audio exceeds the %d MB upload limit", MaxAudioBytes>>20)

// errEmptyAudio is returned for a clip without a single byte.
var errEmptyAudio = errors.New("llm: transcribe: audio is empty")

// Transcribe implements ports.Transcriber. Depending on the resolved
// STTMode it posts the audio to {STTBaseURL}/audio/transcriptions, to
// Gemini's native generateContent, or to {STTBaseURL}/chat/completions as
// an input_audio part, and returns the trimmed text.
//
// The request body is built while the audio is read, so the clip is held in
// memory once (base64 in the JSON modes) and can still be re-sent on a
// retry.
//
// When speech-to-text is off or has no model, the error is
// ErrSTTNotConfigured. When the provider rejects the request with a client
// error that sending it again cannot fix (see rejectedSTTStatus), the error
// wraps ports.ErrTranscriptionUnavailable as well as the *APIError, and the
// request is not retried.
func (c *Client) Transcribe(ctx context.Context, req ports.TranscribeRequest) (string, error) {
	if !c.sttEnabled() {
		return "", ErrSTTNotConfigured
	}
	if req.Audio == nil {
		return "", errors.New("llm: transcribe: no audio")
	}

	var (
		body        []byte
		contentType = "application/json"
		keyHeader   string
		audioBytes  int64
		err         error
	)
	switch c.sttMode {
	case STTModeChat:
		body, audioBytes, err = c.buildChatTranscribeBody(req)
	case STTModeGemini:
		body, audioBytes, err = c.buildGeminiTranscribeBody(req)
		keyHeader = geminiKeyHeader
	default:
		body, contentType, audioBytes, err = c.buildTranscribeBody(req)
	}
	if err != nil {
		return "", err
	}

	start := time.Now()
	resp, err := c.do(ctx, outbound{
		op:          "transcribe",
		url:         c.sttURL,
		apiKey:      c.sttAPIKey,
		keyHeader:   keyHeader,
		contentType: contentType,
		body:        body,
	})
	if err != nil {
		return "", c.unavailableIfRejected(ctx, err)
	}
	var text string
	switch c.sttMode {
	case STTModeChat:
		text, err = parseChatTranscription(resp, c.sttModel)
	case STTModeGemini:
		text, err = parseGeminiTranscription(resp)
	default:
		text, err = parseTranscription(resp)
	}
	if err != nil {
		return "", err
	}
	c.log.DebugContext(ctx, "llm transcription completed",
		slog.String("mode", c.sttMode),
		slog.String("model", c.sttModel),
		slog.Int64("audio_bytes", audioBytes),
		slog.Int("text_chars", len([]rune(text))),
		slog.Duration("duration", time.Since(start)))
	return text, nil
}

// rejectedSTTStatus reports whether a speech-to-text answer with this HTTP
// status means the setup or the request is wrong in a way that retrying,
// or asking the user to try again later, cannot fix: a bad request or
// unsupported audio (400, 413, 415, 422), a bad or unauthorised key (401,
// 403), or no such route or model (404, 405). 408, 425, 429 and 5xx stay
// temporary.
func rejectedSTTStatus(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// maxLoggedProviderMessage caps the provider's error message in the log.
const maxLoggedProviderMessage = 300

// unavailableIfRejected marks a non-retryable client error of the
// speech-to-text provider (see rejectedSTTStatus) as
// ports.ErrTranscriptionUnavailable, so the user is told that voice does not
// work rather than to try again, and logs it once at error level for the
// operator. The provider's error stays in the chain for errors.As.
func (c *Client) unavailableIfRejected(ctx context.Context, err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !rejectedSTTStatus(apiErr.StatusCode) {
		return err
	}
	msg := apiErr.Message
	if msg == "" {
		msg = apiErr.Body
	}
	c.log.ErrorContext(ctx, "speech-to-text request rejected by the provider; voice messages cannot be transcribed until the setup is fixed",
		slog.String("mode", c.sttMode),
		slog.String("model", c.sttModel),
		slog.Int("status", apiErr.StatusCode),
		slog.String("provider_status", apiErr.Type),
		slog.String("provider_message", truncateText(collapseWhitespace(msg), maxLoggedProviderMessage)))
	return fmt.Errorf("llm: transcribe: the provider rejected %s speech-to-text with model %q (HTTP %d): %w: %w",
		c.sttMode, c.sttModel, apiErr.StatusCode, ports.ErrTranscriptionUnavailable, err)
}

// collapseWhitespace joins whitespace runs into single spaces, keeping a
// provider message on one log line.
func collapseWhitespace(s string) string { return strings.Join(strings.Fields(s), " ") }

// truncateText shortens s to at most n runes, marking the cut.
func truncateText(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// copyAudio streams req.Audio into dst, enforcing MaxAudioBytes and
// rejecting an empty clip. It returns the number of audio bytes.
func copyAudio(dst io.Writer, audio io.Reader) (int64, error) {
	src := &countingReader{r: io.LimitReader(audio, MaxAudioBytes+1)}
	if _, err := io.Copy(dst, src); err != nil {
		// dst is an in-memory buffer, so the failure is the reader's.
		return src.n, fmt.Errorf("llm: transcribe: read audio: %w", err)
	}
	switch {
	case src.n > MaxAudioBytes:
		return src.n, ErrAudioTooLarge
	case src.n == 0:
		return 0, errEmptyAudio
	}
	return src.n, nil
}

// audioSizeHint is the clip's length when the reader knows it (as
// *bytes.Reader and *strings.Reader do), capped at the upload limit, so the
// body buffer can be allocated once instead of growing by doubling.
func audioSizeHint(r io.Reader) int {
	if l, ok := r.(interface{ Len() int }); ok {
		return min(max(l.Len(), 0), MaxAudioBytes+1)
	}
	return 0
}

// bodyOverhead is room for the form fields or the JSON envelope around the
// audio.
const bodyOverhead = 4 << 10

// buildTranscribeBody renders the multipart/form-data upload, streaming the
// audio straight into the form.
func (c *Client) buildTranscribeBody(req ports.TranscribeRequest) ([]byte, string, int64, error) {
	var buf bytes.Buffer
	buf.Grow(audioSizeHint(req.Audio) + bodyOverhead)
	mw := multipart.NewWriter(&buf)

	partType := strings.TrimSpace(req.ContentType)
	if partType == "" {
		partType = "application/octet-stream"
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
		"name":     "file",
		"filename": audioFilename(req),
	}))
	h.Set("Content-Type", partType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return nil, "", 0, fmt.Errorf("llm: transcribe: build form: %w", err)
	}
	n, err := copyAudio(part, req.Audio)
	if err != nil {
		return nil, "", n, err
	}

	fields := [][2]string{
		{"model", c.sttModel},
		{languageField(c.sttModel), strings.TrimSpace(req.Language)},
		{"prompt", req.Prompt},
		{"response_format", "json"},
	}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, "", n, fmt.Errorf("llm: transcribe: build form: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", n, fmt.Errorf("llm: transcribe: build form: %w", err)
	}
	return buf.Bytes(), mw.FormDataContentType(), n, nil
}

// languageField is the multipart field of the language hint: gpt-transcribe
// replaces the singular "language" with the list "languages[]" and rejects
// a request that sends both; every other model takes "language". The choice
// looks at the last path segment of the name, so a proxy's provider prefix
// ("openai/gpt-transcribe", "azure/gpt-transcribe-2") does not hide it.
func languageField(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if strings.HasPrefix(name, "gpt-transcribe") {
		return "languages[]"
	}
	return "language"
}

func audioFilename(req ports.TranscribeRequest) string {
	if f := strings.TrimSpace(req.Filename); f != "" {
		return f
	}
	return defaultAudioFilename
}

// ---- Chat mode -------------------------------------------------------------

// audioPartWire is the OpenAI chat-completions audio content part:
// {"type":"input_audio","input_audio":{"data":"<base64>","format":"wav"}}.
type audioPartWire struct {
	Type       string         `json:"type"`
	Text       string         `json:"text,omitempty"`
	InputAudio *inputAudioArg `json:"input_audio,omitempty"`
}

type inputAudioArg struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

type transcribeChatWire struct {
	Model       string                  `json:"model"`
	Messages    []transcribeMessageWire `json:"messages"`
	Temperature float64                 `json:"temperature"`
}

type transcribeMessageWire struct {
	Role    string          `json:"role"`
	Content []audioPartWire `json:"content"`
}

// audioDataPlaceholder stands in for the base64 audio while the JSON
// envelope is encoded. Searched for with its quotes, it cannot be confused
// with text inside another JSON string, where quotes are escaped.
const audioDataPlaceholder = `"\u0000org-agent-audio\u0000"`

// buildChatTranscribeBody renders a chat-completions request whose single
// user message carries the transcription instruction and the audio. The
// audio is base64-encoded straight into the body.
func (c *Client) buildChatTranscribeBody(req ports.TranscribeRequest) ([]byte, int64, error) {
	envelope := transcribeChatWire{
		Model: c.sttModel,
		Messages: []transcribeMessageWire{{
			Role: "user",
			Content: []audioPartWire{
				{Type: "text", Text: transcriptionInstruction(req)},
				{Type: "input_audio", InputAudio: &inputAudioArg{Data: audioDataMarker, Format: audioFormat(req)}},
			},
		}},
	}
	return encodeWithAudio(envelope, req.Audio)
}

// audioDataMarker is the Go value whose JSON encoding is
// audioDataPlaceholder.
const audioDataMarker = "\x00org-agent-audio\x00"

// encodeWithAudio JSON-encodes envelope, which holds audioDataMarker where
// the audio goes, and replaces the marker with the base64 of audio while
// reading it, so the clip is buffered once.
func encodeWithAudio(envelope any, audio io.Reader) ([]byte, int64, error) {
	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, 0, fmt.Errorf("llm: transcribe: encode request: %w", err)
	}
	at := bytes.Index(raw, []byte(audioDataPlaceholder))
	if at < 0 {
		return nil, 0, errors.New("llm: transcribe: encode request: audio placeholder not found")
	}

	var buf bytes.Buffer
	buf.Grow(base64.StdEncoding.EncodedLen(audioSizeHint(audio)) + len(raw))
	buf.Write(raw[:at])
	buf.WriteByte('"')
	enc := base64.NewEncoder(base64.StdEncoding, &buf)
	n, err := copyAudio(enc, audio)
	if err != nil {
		return nil, n, err
	}
	if err := enc.Close(); err != nil {
		return nil, n, fmt.Errorf("llm: transcribe: encode audio: %w", err)
	}
	buf.WriteByte('"')
	buf.Write(raw[at+len(audioDataPlaceholder):])
	return buf.Bytes(), n, nil
}

// transcriptionInstruction asks a chat model for a verbatim transcript and
// nothing else, honouring the request's language hint and prompt.
func transcriptionInstruction(req ports.TranscribeRequest) string {
	var b strings.Builder
	b.WriteString("Transcribe the attached audio verbatim, in the language that is spoken. " +
		"Reply with the transcript only: no translation, summary, explanation, commentary, labels, timestamps or quotation marks. " +
		"If there is no intelligible speech, reply with nothing.")
	if lang := strings.TrimSpace(req.Language); lang != "" {
		fmt.Fprintf(&b, "\nThe speaker most likely uses the language with ISO-639-1 code %q.", lang)
	}
	if p := strings.TrimSpace(req.Prompt); p != "" {
		b.WriteString("\nContext for vocabulary and writing system (follow it, but do not repeat it): " + p)
	}
	return b.String()
}

// audioFormats maps media types and file extensions to the input_audio
// format names. OpenAI documents only "wav" and "mp3"; Gemini's native API
// lists the other names as audio/<name> MIME types.
var audioFormats = map[string]string{
	"audio/wav": "wav", "audio/x-wav": "wav", "audio/wave": "wav", "audio/vnd.wave": "wav", ".wav": "wav",
	"audio/mpeg": "mp3", "audio/mp3": "mp3", "audio/mpeg3": "mp3", ".mp3": "mp3",
	"audio/m4a": "m4a", "audio/x-m4a": "m4a", "audio/mp4": "m4a", ".m4a": "m4a", ".mp4": "m4a",
	"audio/aac": "aac", "audio/x-aac": "aac", ".aac": "aac",
	"audio/ogg": "ogg", ".ogg": "ogg", ".oga": "ogg",
	"audio/opus": "opus", ".opus": "opus",
	"audio/flac": "flac", "audio/x-flac": "flac", ".flac": "flac",
	"audio/aiff": "aiff", "audio/x-aiff": "aiff", ".aiff": "aiff", ".aif": "aiff",
	"audio/webm": "webm", ".webm": "webm",
}

// audioFormat declares the clip's container: from the content type when it
// is a known audio type, else from the file name's extension, else "m4a"
// (what LINE voice messages are).
func audioFormat(req ports.TranscribeRequest) string {
	if mt, _, err := mime.ParseMediaType(strings.TrimSpace(req.ContentType)); err == nil {
		if f, ok := audioFormats[strings.ToLower(mt)]; ok {
			return f
		}
	}
	if f, ok := audioFormats[strings.ToLower(path.Ext(audioFilename(req)))]; ok {
		return f
	}
	return "m4a"
}

// parseChatTranscription takes the transcript from a chat completion.
func parseChatTranscription(resp *response, model string) (string, error) {
	out, err := parseChatResponse(resp.status, resp.body, model)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return "", err
		}
		return "", fmt.Errorf("llm: transcribe: %w", err)
	}
	return strings.TrimSpace(out.Message.Content), nil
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
