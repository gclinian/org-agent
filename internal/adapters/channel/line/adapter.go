// Package line is the LINE Messaging API channel adapter. It verifies and
// parses LINE webhooks into domain.IncomingEvents (transcribing voice
// messages on the way) and renders domain.OutboundMessages as LINE text and
// Flex Messages.
//
// A user's later webhook requests are held until that user's earlier
// voice-carrying requests have been handed to the core, so a text typed right
// after a voice message does not overtake it. That ordering holds within one
// process only (see orderGate).
//
// It is the only package in the system that knows LINE's wire format.
package line

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const (
	// DefaultMaxAudioBytes is the largest voice message downloaded for
	// transcription when Config.MaxAudioBytes is zero.
	DefaultMaxAudioBytes int64 = 10 << 20
	// DefaultVoiceTimeout bounds downloading and transcribing the voice
	// messages of one webhook when Config.VoiceTimeout is zero.
	DefaultVoiceTimeout = 60 * time.Second
	// MaxWebhookBodyBytes caps the size of an accepted webhook body.
	MaxWebhookBodyBytes int64 = 1 << 20
	// SignatureHeader carries the base64 HMAC-SHA256 of the webhook body.
	SignatureHeader = "X-Line-Signature"

	defaultHTTPTimeout = 30 * time.Second
)

// Config configures an Adapter.
type Config struct {
	// ChannelSecret verifies X-Line-Signature (required).
	ChannelSecret string
	// ChannelAccessToken authenticates Messaging API calls (required).
	ChannelAccessToken string
	// Transcriber turns voice messages into text (optional). Without it voice
	// messages become EventUnsupported with an explanatory notice.
	Transcriber ports.Transcriber
	// STTLanguage is the ISO-639-1 language hint for transcription, e.g. "zh".
	STTLanguage string
	// STTPrompt biases transcription vocabulary and script, e.g. a
	// Traditional Chinese hint.
	STTPrompt string
	// MaxAudioBytes caps a downloaded voice message; zero or negative means
	// DefaultMaxAudioBytes.
	MaxAudioBytes int64
	// VoiceTimeout bounds downloading and transcribing the voice messages
	// of one webhook; zero or negative means DefaultVoiceTimeout.
	VoiceTimeout time.Duration
	// KnownSender, when set, reports whether a LINE user ID belongs to a
	// bound employee. A voice message from an unknown sender is neither
	// downloaded nor transcribed (speech-to-text is paid per call and
	// anyone who adds the bot can send audio): it becomes EventUnsupported
	// with NoticeVoiceDisabled, and the core answers the unbound account as
	// it does for any event. When the hook fails the error is logged and
	// the message is transcribed anyway (fail open). Nil means every sender
	// is transcribed.
	KnownSender func(ctx context.Context, externalUserID string) (bool, error)
	// APIEndpoint overrides the Messaging API base URL (tests).
	APIEndpoint string
	// DataEndpoint overrides the content (blob) API base URL (tests).
	DataEndpoint string
	// HTTPClient is used for every LINE API call; nil means a client with a
	// 30-second timeout.
	HTTPClient *http.Client
	// Clock supplies "now" for events without a platform timestamp; nil means
	// ports.SystemClock{}.
	Clock ports.Clock
	// Logger receives structured logs; nil means slog.Default().
	Logger *slog.Logger
}

// Adapter is the LINE implementation of ports.ChannelAdapter. It is safe for
// concurrent use.
type Adapter struct {
	secret        string
	token         string
	transcriber   ports.Transcriber
	sttLanguage   string
	sttPrompt     string
	maxAudioBytes int64
	voiceTimeout  time.Duration
	knownSender   func(ctx context.Context, externalUserID string) (bool, error)
	// voices remembers recent voice transcriptions by webhook event ID so
	// that a redelivered webhook is not transcribed twice.
	voices *voiceCache
	// order keeps a user's later webhook requests behind that user's
	// earlier voice-carrying ones.
	order *orderGate
	// contentPoll lists the waits between checks of a voice message's
	// preparation status; the last entry repeats until the voice deadline.
	contentPoll []time.Duration
	apiOpts     []messaging_api.MessagingApiAPIOption
	blobOpts    []messaging_api.MessagingApiBlobAPIOption
	clock       ports.Clock
	log         *slog.Logger
}

var _ ports.ChannelAdapter = (*Adapter)(nil)

// New validates cfg and returns an Adapter.
func New(cfg Config) (*Adapter, error) {
	if cfg.ChannelSecret == "" {
		return nil, errors.New("line: channel secret is required")
	}
	if cfg.ChannelAccessToken == "" {
		return nil, errors.New("line: channel access token is required")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	a := &Adapter{
		secret:        cfg.ChannelSecret,
		token:         cfg.ChannelAccessToken,
		transcriber:   cfg.Transcriber,
		sttLanguage:   cfg.STTLanguage,
		sttPrompt:     cfg.STTPrompt,
		maxAudioBytes: cfg.MaxAudioBytes,
		voiceTimeout:  cfg.VoiceTimeout,
		knownSender:   cfg.KnownSender,
		contentPoll:   defaultContentPoll,
		clock:         cfg.Clock,
		log:           cfg.Logger,
		apiOpts:       []messaging_api.MessagingApiAPIOption{messaging_api.WithHTTPClient(httpClient)},
		blobOpts:      []messaging_api.MessagingApiBlobAPIOption{messaging_api.WithBlobHTTPClient(httpClient)},
	}
	if a.voiceTimeout <= 0 {
		a.voiceTimeout = DefaultVoiceTimeout
	}
	if a.maxAudioBytes <= 0 {
		a.maxAudioBytes = DefaultMaxAudioBytes
	}
	if a.clock == nil {
		a.clock = ports.SystemClock{}
	}
	if a.log == nil {
		a.log = slog.Default()
	}
	a.voices = newVoiceCache(voiceCacheTTL, voiceCacheSize, a.clock)
	a.log = a.log.With("channel", domain.ChannelLINE.String())
	a.order = newOrderGate(a.log)
	if cfg.APIEndpoint != "" {
		a.apiOpts = append(a.apiOpts, messaging_api.WithEndpoint(cfg.APIEndpoint))
	}
	if cfg.DataEndpoint != "" {
		a.blobOpts = append(a.blobOpts, messaging_api.WithBlobEndpoint(cfg.DataEndpoint))
	}
	// Build each client once so a malformed endpoint fails fast here rather
	// than on the first webhook.
	if _, err := a.api(context.Background()); err != nil {
		return nil, err
	}
	if _, err := a.blob(context.Background()); err != nil {
		return nil, err
	}
	return a, nil
}

// Type implements ports.ChannelAdapter.
func (a *Adapter) Type() domain.ChannelType { return domain.ChannelLINE }

// api returns a Messaging API client bound to ctx. The SDK client stores its
// context in a field (WithContext mutates the receiver), so a shared client
// would race under concurrent use; building one per call is cheap and safe.
func (a *Adapter) api(ctx context.Context) (*messaging_api.MessagingApiAPI, error) {
	c, err := messaging_api.NewMessagingApiAPI(a.token, a.apiOpts...)
	if err != nil {
		return nil, fmt.Errorf("line: create messaging api client: %w", err)
	}
	return c.WithContext(ctx), nil
}

// blob returns a content (blob) API client bound to ctx; see api.
func (a *Adapter) blob(ctx context.Context) (*messaging_api.MessagingApiBlobAPI, error) {
	c, err := messaging_api.NewMessagingApiBlobAPI(a.token, a.blobOpts...)
	if err != nil {
		return nil, fmt.Errorf("line: create blob api client: %w", err)
	}
	return c.WithContext(ctx), nil
}

// APIError is a failed LINE platform call. StatusCode is the HTTP status
// LINE answered with, or 0 when no response was received.
type APIError struct {
	// Op names the call: "reply", "push", "content", "transcoding",
	// "bot info", "webhook info" or "profile".
	Op         string
	StatusCode int
	Err        error
}

// Error implements error.
func (e *APIError) Error() string {
	if e.StatusCode == 0 {
		return fmt.Sprintf("line: %s failed: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("line: %s failed with HTTP %d: %v", e.Op, e.StatusCode, e.Err)
}

// Unwrap returns the underlying error.
func (e *APIError) Unwrap() error { return e.Err }

// newAPIError builds an APIError from an SDK call's response and error.
func newAPIError(op string, res *http.Response, err error) *APIError {
	e := &APIError{Op: op, Err: err}
	if res != nil {
		e.StatusCode = res.StatusCode
	}
	return e
}
