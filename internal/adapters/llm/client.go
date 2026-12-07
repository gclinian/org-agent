// Package llm is an OpenAI-compatible HTTP client implementing
// ports.LLMProvider. It speaks the chat-completions and audio-transcriptions
// endpoints, and for speech-to-text also Google Gemini's native
// generateContent API (or chat completions with an audio input), so OpenAI,
// Google Gemini's OpenAI-compatible endpoint and a LiteLLM proxy are
// interchangeable through configuration alone.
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
	"sync"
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
// empty or Config.STTMode is STTModeOff. It wraps ports.ErrTranscriptionUnavailable, so channel adapters can
// tell the user that voice is not available rather than to try again.
var ErrSTTNotConfigured = fmt.Errorf("llm: speech-to-text is not configured: %w", ports.ErrTranscriptionUnavailable)

// Values of Config.STTMode: how Transcribe reaches the provider. They are
// the same strings as the STT_MODE values of package config.
const (
	// STTModeAuto picks STTModeGemini when the speech-to-text base URL is
	// Google's Generative Language API (whose OpenAI-compatible layer has no
	// /audio/transcriptions and accepts little more than wav in chat) and
	// STTModeTranscriptions otherwise. It is the default, also for an empty
	// Config.STTMode.
	STTModeAuto = "auto"
	// STTModeTranscriptions posts the audio as multipart/form-data to
	// {STTBaseURL}/audio/transcriptions (OpenAI, LiteLLM, most proxies).
	STTModeTranscriptions = "transcriptions"
	// STTModeGemini posts the audio inline to Google's native
	// {root}/models/{STTModel}:generateContent, where root is STTBaseURL
	// without a trailing "/openai" segment, authenticated with the
	// x-goog-api-key header. The native API accepts M4A, the format of LINE
	// voice messages.
	STTModeGemini = "gemini"
	// STTModeChat sends the audio as an input_audio content part to
	// {STTBaseURL}/chat/completions together with a transcription
	// instruction, and returns the model's text.
	STTModeChat = "chat"
	// STTModeOff disables speech-to-text: Transcribe returns
	// ErrSTTNotConfigured.
	STTModeOff = "off"
)

// geminiAPIHost is the host of Google's Generative Language API.
const geminiAPIHost = "generativelanguage.googleapis.com"

// geminiKeyHeader carries the API key of Google's native API.
const geminiKeyHeader = "x-goog-api-key"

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
	// STTModel is the transcription model, e.g. gpt-transcribe, or in
	// STTModeGemini and STTModeChat an audio-capable model such as
	// gemini-3.5-flash-lite or gemini-3.5-transcribe. Empty means
	// speech-to-text is not configured and Transcribe returns
	// ErrSTTNotConfigured.
	STTModel string
	// STTMode is STTModeAuto (also when empty), STTModeTranscriptions,
	// STTModeGemini, STTModeChat or STTModeOff; any other value is rejected
	// by New.
	STTMode string
	// ReasoningEffort, when non-empty, is sent as the top-level
	// "reasoning_effort" of every Chat request (OpenAI's GPT-6 family does
	// function calling over Chat Completions only with "none"). Empty omits
	// the field, which older non-reasoning models require. It is not sent
	// with chat-mode transcriptions, which go to the STT model.
	ReasoningEffort string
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
	effort     string
	sttURL     string
	sttMode    string
	sttAPIKey  string
	sttModel   string
	temp       *float64
	timeout    time.Duration
	maxRetries int
	http       *http.Client
	log        *slog.Logger

	// promptUnusedOnce logs, once per client, that a dedicated Gemini
	// transcription model does not take the STT prompt.
	promptUnusedOnce sync.Once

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
	sttModel := strings.TrimSpace(cfg.STTModel)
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
		effort:      strings.TrimSpace(cfg.ReasoningEffort),
		sttURL:      sttEndpoint(sttBase, sttMode, sttModel),
		sttMode:     sttMode,
		sttAPIKey:   sttKey,
		sttModel:    sttModel,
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

// STTMode reports the resolved speech-to-text mode: STTModeTranscriptions,
// STTModeGemini, STTModeChat or STTModeOff, never STTModeAuto. It is
// STTModeOff whenever Transcribe cannot work because speech-to-text was
// switched off or no STT model is configured. It lets the application log
// how voice messages will be transcribed.
func (c *Client) STTMode() string {
	if c.sttModel == "" {
		return STTModeOff
	}
	return c.sttMode
}

// STTModel reports the configured speech-to-text model (trimmed; empty when
// none is configured), for the application's startup log.
func (c *Client) STTModel() string { return c.sttModel }

// sttEnabled reports whether Transcribe may call the provider.
func (c *Client) sttEnabled() bool { return c.sttModel != "" && c.sttMode != STTModeOff }

// resolveSTTMode validates mode and resolves STTModeAuto by the host of the
// (already normalised) speech-to-text base URL.
func resolveSTTMode(mode, sttBase string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case STTModeTranscriptions, STTModeGemini, STTModeChat, STTModeOff:
		return m, nil
	case "", STTModeAuto:
		if isGeminiHost(sttBase) {
			return STTModeGemini, nil
		}
		return STTModeTranscriptions, nil
	default:
		return "", fmt.Errorf("llm: config: STTMode must be %q, %q, %q, %q or %q, got %q",
			STTModeAuto, STTModeTranscriptions, STTModeGemini, STTModeChat, STTModeOff, mode)
	}
}

// isGeminiHost reports whether base is on Google's Generative Language API.
func isGeminiHost(base string) bool {
	u, err := url.Parse(base)
	return err == nil && strings.EqualFold(u.Hostname(), geminiAPIHost)
}

// sttEndpoint is the URL Transcribe posts to in mode.
func sttEndpoint(sttBase, mode, model string) string {
	switch mode {
	case STTModeChat:
		return sttBase + "/chat/completions"
	case STTModeGemini:
		return geminiGenerateURL(sttBase, model)
	case STTModeOff:
		return ""
	default:
		return sttBase + "/audio/transcriptions"
	}
}

// geminiGenerateURL is {root}/models/{model}:generateContent. root is base
// with one trailing "/openai" path segment removed, so the OpenAI-compatible
// base (…/v1beta/openai) and the native root (…/v1beta) both work; a leading
// "models/" of the model name is dropped.
func geminiGenerateURL(base, model string) string {
	root := base
	if strings.HasSuffix(strings.ToLower(root), "/openai") {
		root = root[:len(root)-len("/openai")]
	}
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	return root + "/models/" + url.PathEscape(model) + ":generateContent"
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
