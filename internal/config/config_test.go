package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

const (
	bossID  = "U0123456789abcdef0123456789abcdef"
	staffID = "Ufedcba9876543210fedcba9876543210"
)

func TestDefaultsWithPostgres(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{"DATABASE_URL": "postgres://u:p@db:5432/x?sslmode=disable"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env != EnvDevelopment || cfg.HTTPAddr != ":8080" || cfg.LogLevel != slog.LevelInfo || cfg.LogFormat != "json" {
		t.Errorf("unexpected basics: %+v", cfg)
	}
	if cfg.Location.String() != "Asia/Taipei" || cfg.ShutdownTimeout != 25*time.Second {
		t.Errorf("location/shutdown: %v %v", cfg.Location, cfg.ShutdownTimeout)
	}
	if cfg.Storage.Driver != StoragePostgres || cfg.Storage.MaxConns != 10 {
		t.Errorf("storage: %+v", cfg.Storage)
	}
	if cfg.LLM.Provider != LLMOpenAI || cfg.LLM.BaseURL != "https://api.openai.com/v1" || cfg.LLM.Temperature != nil || cfg.LLM.STTModel != "whisper-1" {
		t.Errorf("llm: %+v", cfg.LLM)
	}
	if cfg.LINE.Enabled() || !cfg.Mock.Enabled || !cfg.Seed.DemoData {
		t.Errorf("channels/seed: %+v %+v %+v", cfg.LINE, cfg.Mock, cfg.Seed)
	}
	if cfg.Workflow.TaskLease != 3*time.Minute || cfg.Workflow.TaskMaxAttempts != 3 || cfg.Bus.Workers != 8 {
		t.Errorf("workflow/bus: %+v %+v", cfg.Workflow, cfg.Bus)
	}
}

func TestFullConfiguration(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{
		"APP_ENV": "production", "HTTP_ADDR": ":9000", "LOG_LEVEL": "debug", "LOG_FORMAT": "text", "APP_TIMEZONE": "UTC",
		"DATABASE_URL": "postgresql://u:p@db/x", "DB_MAX_CONNS": "25",
		"LLM_BASE_URL": "http://litellm:4000/v1", "LLM_API_KEY": " sk-test ", "LLM_MODEL": "gemini-2.5-flash", "LLM_TEMPERATURE": "0.2",
		"STT_BASE_URL": "https://api.groq.com/openai/v1", "STT_API_KEY": "gsk", "STT_MODEL": "whisper-large-v3",
		"LINE_CHANNEL_SECRET": "secret", "LINE_CHANNEL_ACCESS_TOKEN": "token",
		"SEED_BOSS_LINE_ID": bossID, "SEED_STAFF_LINE_ID": staffID, "SEED_DEMO_DATA": "false",
		"TASK_LEASE": "90s", "RECONCILE_INTERVAL": "10s", "BUS_WORKERS": "16",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsProduction() || cfg.Mock.Enabled {
		t.Errorf("production must default the mock channel off: %+v", cfg.Mock)
	}
	if !cfg.LINE.Enabled() || cfg.LLM.APIKey != "sk-test" || cfg.LLM.Temperature == nil || *cfg.LLM.Temperature != 0.2 {
		t.Errorf("line/llm: %+v %+v", cfg.LINE, cfg.LLM)
	}
	if cfg.Seed.BossLINEID != bossID || cfg.Seed.DemoData || cfg.Workflow.TaskLease != 90*time.Second || cfg.Bus.Workers != 16 || cfg.Storage.MaxConns != 25 {
		t.Errorf("seed/workflow/bus/storage mismatch: %+v", cfg)
	}
}

func TestMockLLMAndMemoryNeedNothingElse(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{"STORAGE_DRIVER": "memory", "LLM_PROVIDER": "mock"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.Driver != StorageMemory || cfg.LLM.Provider != LLMMock {
		t.Errorf("%+v", cfg)
	}
}

func TestValidationErrors(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://u:p@db/x"}
	cases := []struct {
		name string
		set  map[string]string
		want string
	}{
		{"missing database url", map[string]string{"DATABASE_URL": ""}, "DATABASE_URL is required"},
		{"bad database url", map[string]string{"DATABASE_URL": "mysql://x"}, "DATABASE_URL must be a postgres:// URL"},
		{"bad storage", map[string]string{"STORAGE_DRIVER": "sqlite"}, "STORAGE_DRIVER must be"},
		{"memory in production", map[string]string{"APP_ENV": "production", "STORAGE_DRIVER": "memory", "LINE_CHANNEL_SECRET": "s", "LINE_CHANNEL_ACCESS_TOKEN": "t"}, "must stay stateless"},
		{"bad env", map[string]string{"APP_ENV": "staging"}, "APP_ENV must be"},
		{"bad llm provider", map[string]string{"LLM_PROVIDER": "claude"}, "LLM_PROVIDER must be"},
		{"bad llm url", map[string]string{"LLM_BASE_URL": "api.openai.com"}, "LLM_BASE_URL must be an http(s) URL"},
		{"bad stt url", map[string]string{"STT_BASE_URL": "nope"}, "STT_BASE_URL must be an http(s) URL"},
		{"half line config", map[string]string{"LINE_CHANNEL_SECRET": "s"}, "must be set together"},
		{"no channel", map[string]string{"MOCK_CHANNEL_ENABLED": "false"}, "no channel is enabled"},
		{"mock without token in production", map[string]string{"APP_ENV": "production", "MOCK_CHANNEL_ENABLED": "true"}, "MOCK_CHANNEL_TOKEN is required"},
		{"line id is not a user id", map[string]string{"SEED_BOSS_LINE_ID": "@myhandle"}, "SEED_BOSS_LINE_ID must be a LINE user ID"},
		{"same line id twice", map[string]string{"SEED_BOSS_LINE_ID": bossID, "SEED_STAFF_LINE_ID": bossID}, "must differ from SEED_BOSS_LINE_ID"},
		{"bad bool", map[string]string{"SEED_DEMO_DATA": "yes please"}, "SEED_DEMO_DATA must be true or false"},
		{"bad int", map[string]string{"BUS_WORKERS": "0"}, "BUS_WORKERS must be an integer"},
		{"bad duration", map[string]string{"TASK_LEASE": "3"}, "TASK_LEASE must be a positive duration"},
		{"bad level", map[string]string{"LOG_LEVEL": "loud"}, "LOG_LEVEL must be"},
		{"bad format", map[string]string{"LOG_FORMAT": "xml"}, "LOG_FORMAT must be"},
		{"bad timezone", map[string]string{"APP_TIMEZONE": "Mars/Olympus"}, "unknown time zone"},
		{"bad temperature", map[string]string{"LLM_TEMPERATURE": "9"}, "LLM_TEMPERATURE must be a number"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kv := map[string]string{}
			for k, v := range base {
				kv[k] = v
			}
			for k, v := range tc.set {
				kv[k] = v
			}
			_, err := LoadFrom(env(kv))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestAllErrorsAreReportedTogether(t *testing.T) {
	_, err := LoadFrom(env(map[string]string{"LLM_PROVIDER": "x", "LOG_FORMAT": "y", "BUS_WORKERS": "z"}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"LLM_PROVIDER", "LOG_FORMAT", "BUS_WORKERS", "DATABASE_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error misses %s:\n%v", want, err)
		}
	}
}

func TestLogValueHidesSecrets(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{
		"DATABASE_URL": "postgres://user:dbpassword@db/x", "LLM_API_KEY": "sk-supersecret", "MOCK_CHANNEL_TOKEN": "mocktoken",
		"LINE_CHANNEL_SECRET": "linesecret", "LINE_CHANNEL_ACCESS_TOKEN": "linetoken", "SEED_BOSS_LINE_ID": bossID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	rendered := cfg.LogValue().String()
	for _, secret := range []string{"dbpassword", "sk-supersecret", "mocktoken", "linesecret", "linetoken", bossID} {
		if strings.Contains(rendered, secret) {
			t.Errorf("LogValue leaks %q: %s", secret, rendered)
		}
	}
}

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "# comment\n\nORGTEST_A=1\nexport ORGTEST_B=\"two words\"\nORGTEST_C='single'\nORGTEST_D=value # trailing note\nORGTEST_E=\nORGTEST_KEEP=from-file\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := []string{"ORGTEST_A", "ORGTEST_B", "ORGTEST_C", "ORGTEST_D", "ORGTEST_E", "ORGTEST_KEEP"}
	for _, k := range keys {
		k := k
		old, had := os.LookupEnv(k)
		os.Unsetenv(k)
		t.Cleanup(func() {
			if had {
				os.Setenv(k, old)
			} else {
				os.Unsetenv(k)
			}
		})
	}
	os.Setenv("ORGTEST_KEEP", "from-env")

	n, err := LoadDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("applied = %d, want 5", n)
	}
	for k, want := range map[string]string{"ORGTEST_A": "1", "ORGTEST_B": "two words", "ORGTEST_C": "single", "ORGTEST_D": "value", "ORGTEST_E": "", "ORGTEST_KEEP": "from-env"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	if n, err := LoadDotEnv(filepath.Join(dir, "missing.env")); err != nil || n != 0 {
		t.Errorf("missing file: n=%d err=%v", n, err)
	}
	bad := filepath.Join(dir, "bad.env")
	if err := os.WriteFile(bad, []byte("NOT A PAIR\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDotEnv(bad); err == nil || !strings.Contains(err.Error(), "bad.env:1") {
		t.Errorf("bad file error = %v", err)
	}
}
