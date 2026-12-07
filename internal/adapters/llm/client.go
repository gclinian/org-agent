// Package llm is an OpenAI-compatible HTTP client implementing
// ports.LLMProvider. It speaks the chat-completions and audio-transcriptions
// endpoints (or, for providers without the latter, transcribes through chat
// completions with an audio input), so OpenAI, Google Gemini's
// OpenAI-compatible endpoint and a LiteLLM proxy are interchangeable through
// configuration alone.
//
// The client is strict in what it sends (only standard fields, omitted when
// unset) and liberal in what it accepts (content as string, null or parts;
// tool arguments as string or object; missing tool-call IDs, usage, model).
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// Defaults applied by New.
const (
	// DefaultTimeout bounds one HTTP attempt, including reading the body.
	DefaultTimeout = 60 * time.Second
	// DefaultMaxRetries is the number of retries after the first attempt.
	DefaultMaxRetries = 2
	// MaxAudioBytes is the largest audio upload Transcribe accepts (25 MB,
	// the OpenAI transcription limit).
	MaxAudioBytes = 25 << 20
)

// Backoff parameters of the retry policy.
const (
	defaultBaseBackoff = 500 * time.Millisecond
	defaultMaxBackoff  = 8 * time.Second
	// maxRetryAfter caps how long a server's Retry-After header may stall us.
	maxRetryAfter = 60 * time.Second
	// maxResponseBytes caps how much of a response body is read.
	maxResponseBytes = 16 << 20
)

// ErrSTTNotConfigured is returned by Transcribe when Config.STTModel is
// empty. It wraps ports.ErrTranscriptionUnavailable, so channel adapters can
// tell the user that voice is not available rather than to try again.
var ErrSTTNotConfigured = fmt.Errorf("llm: speech-to-text is not configured: %w", ports.ErrTranscriptionUnavailable)

// Values of Config.STTMode: how Transcribe reaches the provider.
const (
	// STTModeAuto picks STTModeChat when the speech-to-text base URL is
	// Google's Generative Language API (whose OpenAI-compatible layer has no
	// /audio/transcriptions) and STTModeTranscriptions otherwise. It is the
	// default, also for an empty Config.STTMode.
	STTModeAuto = "auto"
	// STTModeTranscriptions posts the audio as multipart/form-data to
	// {STTBaseURL}/audio/transcriptions (OpenAI, LiteLLM, most proxies).
	STTModeTranscriptions = "transcriptions"
	// STTModeChat sends the audio as an input_audio content part to
	// {STTBaseURL}/chat/completions together with a transcription
	// instruction, and returns the model's text (Gemini).
	STTModeChat = "chat"
)

// geminiAPIHost is the host of Google's Generative Language API, whose
// OpenAI-compatible endpoint only accepts audio inside chat completions.
const geminiAPIHost = "generativelanguage.googleapis.com"

// Config configures a Client.
type Config struct {
	// BaseURL is the API root, e.g. https://api.openai.com/v1. A trailing
	// slash is tolerated. Required.
	BaseURL string
	// APIKey is sent as a Bearer token when non-empty.
	APIKey string
	// Model is the default chat model. Required.
	Model string
	// STTBaseURL is the speech-to-text API root; empty means BaseURL.
	STTBaseURL string
	// STTAPIKey is the speech-to-text key; empty means APIKey.
	STTAPIKey string
	// STTModel is the transcription model, e.g. whisper-1, or in
	// STTModeChat an audio-capable chat model such as a Gemini model. Empty
	// means speech-to-text is not configured and Transcribe returns
	// ErrSTTNotConfigured.
	STTModel string
	// STTMode is STTModeAuto (also when empty), STTModeTranscriptions or
	// STTModeChat; any other value is rejected by New.
	STTMode string
	// DefaultTemperature is applied when ChatRequest.Temperature is nil.
	// Nil means the field is omitted and the provider default applies.
	DefaultTemperature *float64
	// Timeout bounds one HTTP attempt; zero or negative means DefaultTimeout.
	Timeout time.Duration
	// MaxRetries is the number of retries after the first attempt. Zero
	// means DefaultMaxRetries; a negative value disables retries.
	MaxRetries int
	// HTTPClient is the client used for requests; nil means a new
	// http.Client with the default transport. Its own Timeout, if any, also
	// applies.
	HTTPClient *http.Client
	// Logger receives debug-level request metadata; nil means slog.Default().
	Logger *slog.Logger
}

// Client is an OpenAI-compatible LLM client. It is safe for concurrent use.
type Client struct {
	chatURL    string
	apiKey     string
	model      string
	sttURL     string
	sttMode    string
	sttAPIKey  string
	sttModel   string
	temp       *float64
	timeout    time.Duration
	maxRetries int
	http       *http.Client
	log        *slog.Logger

	// Retry knobs; tests shrink them or replace wait to stay fast.
	baseBackoff time.Duration
	maxBackoff  time.Duration
	wait        func(ctx context.Context, d time.Duration) error
}

var _ ports.LLMProvider = (*Client)(nil)

// New validates cfg and returns a Client.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("llm: config: Model is required")
	}
	base, err := normaliseBaseURL("BaseURL", cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	sttBase := base
	if strings.TrimSpace(cfg.STTBaseURL) != "" {
		if sttBase, err = normaliseBaseURL("STTBaseURL", cfg.STTBaseURL); err != nil {
			return nil, err
		}
	}
	sttMode, err := resolveSTTMode(cfg.STTMode, sttBase)
	if err != nil {
		return nil, err
	}
	sttKey := cfg.STTAPIKey
	if sttKey == "" {
		sttKey = cfg.APIKey
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	retries := cfg.MaxRetries
	switch {
	case retries == 0:
		retries = DefaultMaxRetries
	case retries < 0:
		retries = 0
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var temp *float64
	if cfg.DefaultTemperature != nil {
		t := *cfg.DefaultTemperature
		temp = &t
	}
	return &Client{
		chatURL:     base + "/chat/completions",
		apiKey:      cfg.APIKey,
		model:       strings.TrimSpace(cfg.Model),
		sttURL:      sttEndpoint(sttBase, sttMode),
		sttMode:     sttMode,
		sttAPIKey:   sttKey,
		sttModel:    strings.TrimSpace(cfg.STTModel),
		temp:        temp,
		timeout:     timeout,
		maxRetries:  retries,
		http:        hc,
		log:         logger.With(slog.String("component", "llm")),
		baseBackoff: defaultBaseBackoff,
		maxBackoff:  defaultMaxBackoff,
		wait:        sleepCtx,
	}, nil
}

// STTMode reports the resolved speech-to-text mode: STTModeTranscriptions or
// STTModeChat, never STTModeAuto. It lets the application log how voice
// messages will be transcribed.
func (c *Client) STTMode() string { return c.sttMode }

// resolveSTTMode validates mode and resolves STTModeAuto by the host of the
// (already normalised) speech-to-text base URL.
func resolveSTTMode(mode, sttBase string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case STTModeTranscriptions, STTModeChat:
		return m, nil
	case "", STTModeAuto:
		if u, err := url.Parse(sttBase); err == nil && strings.EqualFold(u.Hostname(), geminiAPIHost) {
			return STTModeChat, nil
		}
		return STTModeTranscriptions, nil
	default:
		return "", fmt.Errorf("llm: config: STTMode must be %q, %q or %q, got %q",
			STTModeAuto, STTModeTranscriptions, STTModeChat, mode)
	}
}

// sttEndpoint is the URL Transcribe posts to in mode.
func sttEndpoint(sttBase, mode string) string {
	if mode == STTModeChat {
		return sttBase + "/chat/completions"
	}
	return sttBase + "/audio/transcriptions"
}

// normaliseBaseURL validates an absolute http(s) URL and strips trailing
// slashes so endpoint paths can be appended.
func normaliseBaseURL(field, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("llm: config: %s is required", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("llm: config: %s: %w", field, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("llm: config: %s must be an absolute http(s) URL, got %q", field, raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("llm: config: %s must not contain a query or fragment", field)
	}
	return strings.TrimRight(raw, "/"), nil
}
