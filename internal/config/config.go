// Package config reads the service configuration from environment variables
// (twelve-factor style) and validates it before anything else starts.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Environment names.
const (
	EnvDevelopment = "development"
	EnvProduction  = "production"
)

// Storage drivers.
const (
	StoragePostgres = "postgres"
	// StorageMemory keeps everything in process memory. It exists for tests
	// and quick local experiments only: data is lost on restart and replicas
	// do not share it.
	StorageMemory = "memory"
)

// LLM providers.
const (
	LLMOpenAI = "openai" // any OpenAI-compatible endpoint (OpenAI, Gemini, LiteLLM, ...)
	LLMMock   = "mock"   // offline rule-based fake, no API key needed
)

// Config is the complete runtime configuration.
type Config struct {
	Env      string
	HTTPAddr string
	// PublishedBind is the host interface a container runtime publishes the
	// HTTP port on. docker-compose.yml passes it into the container as
	// ORG_AGENT_PUBLISHED_BIND, taken from the APP_BIND it publishes the
	// port on; it is not a setting for .env, where it would claim something
	// about a port nobody publishes. Empty when the service does not run
	// behind a published port or the interface is unknown. It only informs a
	// startup warning: inside a container HTTP_ADDR is ":8080" whatever the
	// host exposes.
	PublishedBind   string
	LogLevel        slog.Level
	LogFormat       string // "json" or "text"
	Location        *time.Location
	ShutdownTimeout time.Duration

	Storage  StorageConfig
	LLM      LLMConfig
	LINE     LINEConfig
	Mock     MockChannelConfig
	Seed     SeedConfig
	Bus      BusConfig
	Workflow WorkflowConfig
}

// StorageConfig selects and configures persistence.
type StorageConfig struct {
	Driver         string
	DatabaseURL    string
	MaxConns       int32
	ConnectTimeout time.Duration
}

// LLMConfig configures the chat model and speech-to-text.
type LLMConfig struct {
	Provider string
	BaseURL  string
	APIKey   string
	// Model is the chat model. There is no default: model line-ups change
	// too quickly for a built-in name to stay valid (see .env.example for
	// the presets that were current when it was written).
	Model       string
	Temperature *float64
	// ReasoningEffort, when set, is sent as reasoning_effort with every chat
	// request. OpenAI's GPT-6 family only does function calling over Chat
	// Completions with "none"; other providers map or ignore the value.
	// Empty omits the field.
	ReasoningEffort string
	Timeout         time.Duration
	MaxRetries      int

	STTBaseURL string
	STTAPIKey  string
	// STTModel is the speech-to-text model. Empty means voice messages are
	// not transcribed: senders are asked to type instead.
	STTModel string
	// STTMode is how speech is transcribed:
	//   - STTModeTranscriptions posts the audio to /audio/transcriptions
	//     (OpenAI, LiteLLM and most OpenAI-compatible servers);
	//   - STTModeGemini sends it to Google's native generateContent API,
	//     which accepts the M4A audio LINE voice messages are made of;
	//   - STTModeChat sends it to /chat/completions as an input_audio part
	//     (providers whose chat model hears audio; only wav and mp3 are
	//     widely accepted there);
	//   - STTModeOff disables speech-to-text;
	//   - STTModeAuto picks STTModeGemini when the speech-to-text endpoint is
	//     Google's Generative Language API and STTModeTranscriptions otherwise.
	STTMode     string
	STTLanguage string
	STTPrompt   string
}

// Values of LLMConfig.STTMode.
const (
	STTModeAuto           = "auto"
	STTModeTranscriptions = "transcriptions"
	STTModeGemini         = "gemini"
	STTModeChat           = "chat"
	STTModeOff            = "off"
)

// ValidListenAddr reports whether addr is a listen address of the form
// host:port or :port, the port being a number of digits only (no sign, so
// that the same text is also a valid port in a URL). mockcli uses the same
// rule to decide whether it can take the server's port from HTTP_ADDR.
func ValidListenAddr(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" || strings.Trim(port, "0123456789") != "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n <= 65535
}

// reasoningEfforts are the values LLM_REASONING_EFFORT accepts (the union of
// what the OpenAI-compatible providers document).
var reasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// LINEConfig holds the LINE Messaging API credentials. The LINE channel is
// enabled when both values are set.
type LINEConfig struct {
	ChannelSecret      string
	ChannelAccessToken string
}

// Enabled reports whether the LINE channel is configured.
func (c LINEConfig) Enabled() bool {
	return c.ChannelSecret != "" && c.ChannelAccessToken != ""
}

// MockChannelConfig configures the mock channel used for local testing. It
// can act as any employee, so by default it is enabled only where the
// service is not meant to be reachable from outside: not in production and
// not when LINE is configured (a LINE deployment sits behind a public URL).
// Enabling it there requires Token.
type MockChannelConfig struct {
	Enabled bool
	// Token, when set, must be sent as X-Mock-Token on every mock request.
	Token string
}

// SeedConfig controls demo data and the demo identity bindings.
type SeedConfig struct {
	// DemoData refreshes the mock CRM quotes and calendar on every start so
	// that "last quarter" and "next week" always have data.
	DemoData bool
	// BossLINEID / StaffLINEID bind LINE user IDs to the seeded boss and to
	// the seeded subordinate (王小明) at startup.
	BossLINEID  string
	StaffLINEID string
}

// BusConfig sizes the in-process event bus.
type BusConfig struct {
	Workers     int
	QueueSize   int
	MaxAttempts int
}

// WorkflowConfig tunes task processing.
type WorkflowConfig struct {
	TaskLease         time.Duration
	TaskMaxAttempts   int
	ReconcileInterval time.Duration
	AgentMaxSteps     int
}

// IsProduction reports whether the service runs with production defaults.
func (c Config) IsProduction() bool { return c.Env == EnvProduction }

// LogValue renders the configuration for logs with every secret removed.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("env", c.Env),
		slog.String("http_addr", c.HTTPAddr),
		slog.String("timezone", c.Location.String()),
		slog.String("storage", c.Storage.Driver),
		slog.String("llm_provider", c.LLM.Provider),
		slog.String("llm_base_url", RedactURL(c.LLM.BaseURL)),
		slog.String("llm_model", c.LLM.Model),
		slog.Bool("llm_api_key_set", c.LLM.APIKey != ""),
		slog.String("llm_reasoning_effort", c.LLM.ReasoningEffort),
		slog.String("stt_model", c.LLM.STTModel),
		slog.String("stt_mode", c.LLM.STTMode),
		slog.Bool("line_enabled", c.LINE.Enabled()),
		slog.Bool("mock_channel_enabled", c.Mock.Enabled),
		slog.Bool("mock_channel_token_set", c.Mock.Token != ""),
		slog.Bool("seed_demo_data", c.Seed.DemoData),
		slog.Bool("seed_boss_line_id_set", c.Seed.BossLINEID != ""),
		slog.Bool("seed_staff_line_id_set", c.Seed.StaffLINEID != ""),
	)
}

// RedactURL returns rawURL without the password of its user-info part
// (https://user:xxxxx@host/...), for logs and reports. A proxy protected by
// basic auth is sometimes configured that way. Text that is not a URL is
// returned as it is.
func RedactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		return rawURL
	}
	return u.Redacted()
}

// MinMockTokenLength is the shortest MOCK_CHANNEL_TOKEN accepted where the
// token is required: there the mock endpoints are reachable from outside
// and the token is all that keeps a stranger from acting as any employee.
const MinMockTokenLength = 16

// modelName reports a problem with a model name, or "". A name never
// contains white space; one that does is usually a comment that was pasted
// into the value (MODEL=name some explanation).
func modelName(name string) string {
	if strings.ContainsAny(name, " \t\u3000") {
		return fmt.Sprintf("%q is not a model name: it contains white space (a comment after the value must start with \" #\")", name)
	}
	return ""
}

// Load reads the configuration from the process environment.
func Load() (Config, error) { return LoadFrom(os.LookupEnv) }

// lineUserID is the shape of a LINE user ID: "U" followed by 32 hex digits.
// It is NOT the "LINE ID" people search friends with.
var lineUserID = regexp.MustCompile(`^U[0-9a-f]{32}$`)

// LoadFrom reads the configuration through lookup, which has the signature
// of os.LookupEnv. Every problem found is reported, not just the first.
func LoadFrom(lookup func(string) (string, bool)) (Config, error) {
	r := &reader{lookup: lookup}

	env := strings.ToLower(r.str("APP_ENV", EnvDevelopment))
	if env != EnvDevelopment && env != EnvProduction {
		r.fail("APP_ENV", "must be %q or %q", EnvDevelopment, EnvProduction)
	}

	cfg := Config{
		Env:             env,
		HTTPAddr:        r.str("HTTP_ADDR", ":8080"),
		PublishedBind:   r.str("ORG_AGENT_PUBLISHED_BIND", ""),
		LogLevel:        r.level("LOG_LEVEL", slog.LevelInfo),
		LogFormat:       strings.ToLower(r.str("LOG_FORMAT", "json")),
		Location:        r.location("APP_TIMEZONE", "Asia/Taipei"),
		ShutdownTimeout: r.duration("SHUTDOWN_TIMEOUT", 25*time.Second),
		Storage: StorageConfig{
			Driver:         strings.ToLower(r.str("STORAGE_DRIVER", StoragePostgres)),
			DatabaseURL:    r.str("DATABASE_URL", ""),
			MaxConns:       int32(r.integer("DB_MAX_CONNS", 10, 1, 1000)),
			ConnectTimeout: r.duration("DB_CONNECT_TIMEOUT", 30*time.Second),
		},
		LLM: LLMConfig{
			Provider:        strings.ToLower(r.str("LLM_PROVIDER", LLMOpenAI)),
			BaseURL:         r.str("LLM_BASE_URL", "https://api.openai.com/v1"),
			APIKey:          r.str("LLM_API_KEY", ""),
			Model:           r.str("LLM_MODEL", ""),
			Temperature:     r.optionalFloat("LLM_TEMPERATURE", 0, 2),
			ReasoningEffort: strings.ToLower(r.str("LLM_REASONING_EFFORT", "")),
			Timeout:         r.duration("LLM_TIMEOUT", 60*time.Second),
			MaxRetries:      r.integer("LLM_MAX_RETRIES", 2, 0, 10),
			STTBaseURL:      r.str("STT_BASE_URL", ""),
			STTAPIKey:       r.str("STT_API_KEY", ""),
			STTModel:        r.str("STT_MODEL", ""),
			STTMode:         strings.ToLower(r.str("STT_MODE", STTModeAuto)),
			STTLanguage:     r.str("STT_LANGUAGE", "zh"),
			STTPrompt:       r.str("STT_PROMPT", "以下是繁體中文（台灣）的語音訊息。"),
		},
		LINE: LINEConfig{
			ChannelSecret:      r.str("LINE_CHANNEL_SECRET", ""),
			ChannelAccessToken: r.str("LINE_CHANNEL_ACCESS_TOKEN", ""),
		},
		Mock: MockChannelConfig{
			Token: r.str("MOCK_CHANNEL_TOKEN", ""),
		},
		Seed: SeedConfig{
			DemoData:    r.boolean("SEED_DEMO_DATA", true),
			BossLINEID:  r.str("SEED_BOSS_LINE_ID", ""),
			StaffLINEID: r.str("SEED_STAFF_LINE_ID", ""),
		},
		Bus: BusConfig{
			Workers:     r.integer("BUS_WORKERS", 8, 1, 256),
			QueueSize:   r.integer("BUS_QUEUE_SIZE", 256, 1, 100000),
			MaxAttempts: r.integer("BUS_MAX_ATTEMPTS", 5, 1, 50),
		},
		Workflow: WorkflowConfig{
			TaskLease:         r.duration("TASK_LEASE", 3*time.Minute),
			TaskMaxAttempts:   r.integer("TASK_MAX_ATTEMPTS", 3, 1, 20),
			ReconcileInterval: r.duration("RECONCILE_INTERVAL", 30*time.Second),
			AgentMaxSteps:     r.integer("AGENT_MAX_STEPS", 8, 2, 50),
		},
	}

	// The mock channel defaults to on only where nothing public points at
	// the service; see MockChannelConfig.
	cfg.Mock.Enabled = r.boolean("MOCK_CHANNEL_ENABLED", !cfg.IsProduction() && !cfg.LINE.Enabled())

	if cfg.LogFormat != "json" && cfg.LogFormat != "text" {
		r.fail("LOG_FORMAT", `must be "json" or "text"`)
	}
	if !ValidListenAddr(cfg.HTTPAddr) {
		r.fail("HTTP_ADDR", `must be host:port or :port with a port number, such as "127.0.0.1:8080" or ":8080"`)
	}

	switch cfg.Storage.Driver {
	case StoragePostgres:
		if cfg.Storage.DatabaseURL == "" {
			r.fail("DATABASE_URL", "is required when STORAGE_DRIVER=%s", StoragePostgres)
		} else if u, err := url.Parse(cfg.Storage.DatabaseURL); err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			r.fail("DATABASE_URL", "must be a postgres:// URL")
		}
	case StorageMemory:
		if cfg.IsProduction() {
			r.fail("STORAGE_DRIVER", "%q is not allowed when APP_ENV=%s: the service must stay stateless", StorageMemory, EnvProduction)
		}
	default:
		r.fail("STORAGE_DRIVER", "must be %q or %q", StoragePostgres, StorageMemory)
	}

	switch cfg.LLM.Provider {
	case LLMOpenAI:
		if cfg.LLM.BaseURL == "" {
			r.fail("LLM_BASE_URL", "is required when LLM_PROVIDER=%s", LLMOpenAI)
		} else if u, err := url.Parse(cfg.LLM.BaseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			r.fail("LLM_BASE_URL", "must be an http(s) URL such as https://api.openai.com/v1")
		}
		if cfg.LLM.Model == "" {
			r.fail("LLM_MODEL", "is required when LLM_PROVIDER=%s (there is no default model; see .env.example for current presets)", LLMOpenAI)
		} else if problem := modelName(cfg.LLM.Model); problem != "" {
			r.fail("LLM_MODEL", "%s", problem)
		}
		if problem := modelName(cfg.LLM.STTModel); problem != "" {
			r.fail("STT_MODEL", "%s", problem)
		}
		if e := cfg.LLM.ReasoningEffort; e != "" && !slices.Contains(reasoningEfforts, e) {
			r.fail("LLM_REASONING_EFFORT", "must be empty or one of %s, got %q", strings.Join(reasoningEfforts, ", "), e)
		}
		if cfg.LLM.STTBaseURL != "" {
			if u, err := url.Parse(cfg.LLM.STTBaseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				r.fail("STT_BASE_URL", "must be an http(s) URL")
			}
		}
		switch cfg.LLM.STTMode {
		case STTModeAuto, STTModeTranscriptions, STTModeGemini, STTModeChat, STTModeOff:
		default:
			r.fail("STT_MODE", "must be %q, %q, %q, %q or %q",
				STTModeAuto, STTModeTranscriptions, STTModeGemini, STTModeChat, STTModeOff)
		}
	case LLMMock:
	default:
		r.fail("LLM_PROVIDER", "must be %q or %q", LLMOpenAI, LLMMock)
	}

	if (cfg.LINE.ChannelSecret == "") != (cfg.LINE.ChannelAccessToken == "") {
		r.fail("LINE_CHANNEL_SECRET", "and LINE_CHANNEL_ACCESS_TOKEN must be set together (or both left empty to disable LINE)")
	}
	if !cfg.LINE.Enabled() && !cfg.Mock.Enabled {
		r.fail("MOCK_CHANNEL_ENABLED", "no channel is enabled: configure LINE or enable the mock channel")
	}
	if cfg.Mock.Enabled && (cfg.IsProduction() || cfg.LINE.Enabled()) {
		switch {
		case cfg.Mock.Token == "" && cfg.IsProduction():
			r.fail("MOCK_CHANNEL_TOKEN", "is required when the mock channel is enabled with APP_ENV=%s (it can act as any employee)", EnvProduction)
		case cfg.Mock.Token == "":
			r.fail("MOCK_CHANNEL_TOKEN", "is required when the mock channel is enabled together with LINE: the webhook URL is public and the mock channel can act as any employee (or set MOCK_CHANNEL_ENABLED=false)")
		case len(cfg.Mock.Token) < MinMockTokenLength:
			r.fail("MOCK_CHANNEL_TOKEN", "must be at least %d characters here: the mock endpoints are reachable from outside and the token is all that protects them (for example: openssl rand -hex 16)", MinMockTokenLength)
		}
	}

	for name, id := range map[string]string{"SEED_BOSS_LINE_ID": cfg.Seed.BossLINEID, "SEED_STAFF_LINE_ID": cfg.Seed.StaffLINEID} {
		if id != "" && !lineUserID.MatchString(id) {
			r.fail(name, `must be a LINE user ID ("U" followed by 32 hex digits), not the LINE ID used to add friends`)
		}
	}
	if cfg.Seed.BossLINEID != "" && cfg.Seed.BossLINEID == cfg.Seed.StaffLINEID {
		r.fail("SEED_STAFF_LINE_ID", "must differ from SEED_BOSS_LINE_ID: one LINE account maps to one employee")
	}

	if err := errors.Join(r.errs...); err != nil {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", err)
	}
	return cfg, nil
}

// reader collects typed environment lookups and their errors.
type reader struct {
	lookup func(string) (string, bool)
	errs   []error
	// commented are the keys already reported by raw as comment-like.
	commented map[string]bool
}

func (r *reader) fail(key, format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("  %s %s", key, fmt.Sprintf(format, args...)))
}

// raw returns the trimmed value of key and whether it is set to something.
//
// A value that starts with "#" is refused, wherever it comes from: it is
// what "KEY=   # note" in a .env becomes under Docker Compose (the note is
// the value), where the line looks empty to whoever wrote it, and inside the
// container nothing else can tell the two apart. The price is that no
// setting can take a value that really starts with "#". The value itself is
// not quoted in the error; it may be a secret.
func (r *reader) raw(key string) (string, bool) {
	v, ok := r.lookup(key)
	v = strings.TrimSpace(v)
	if ok && strings.HasPrefix(v, "#") {
		if !r.commented[key] {
			if r.commented == nil {
				r.commented = map[string]bool{}
			}
			r.commented[key] = true
			r.fail(key, `starts with "#": a note after an empty value became the value (docker compose reads "KEY=  # note" that way); leave the value empty and put the note on its own line (a setting cannot start with "#")`)
		}
		return "", false
	}
	return v, ok && v != ""
}

func (r *reader) str(key, def string) string {
	if v, ok := r.raw(key); ok {
		return v
	}
	return def
}

func (r *reader) boolean(key string, def bool) bool {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail(key, "must be true or false, got %q", v)
		return def
	}
	return b
}

func (r *reader) integer(key string, def, min, max int) int {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		r.fail(key, "must be an integer between %d and %d, got %q", min, max, v)
		return def
	}
	return n
}

func (r *reader) optionalFloat(key string, min, max float64) *float64 {
	v, ok := r.raw(key)
	if !ok {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < min || f > max {
		r.fail(key, "must be a number between %g and %g, got %q", min, max, v)
		return nil
	}
	return &f
}

func (r *reader) duration(key string, def time.Duration) time.Duration {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		r.fail(key, `must be a positive duration such as "30s" or "3m", got %q`, v)
		return def
	}
	return d
}

func (r *reader) level(key string, def slog.Level) slog.Level {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(v)); err != nil {
		r.fail(key, "must be debug, info, warn or error, got %q", v)
		return def
	}
	return l
}

func (r *reader) location(key, def string) *time.Location {
	name := r.str(key, def)
	loc, err := time.LoadLocation(name)
	if err != nil {
		r.fail(key, "unknown time zone %q", name)
		return time.UTC
	}
	return loc
}
