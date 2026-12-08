package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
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
	cfg, err := LoadFrom(env(map[string]string{"DATABASE_URL": "postgres://u:p@db:5432/x?sslmode=disable", "LLM_MODEL": "test-model"}))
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
	if cfg.LLM.Provider != LLMOpenAI || cfg.LLM.BaseURL != "https://api.openai.com/v1" || cfg.LLM.Temperature != nil ||
		cfg.LLM.Model != "test-model" || cfg.LLM.STTModel != "" || cfg.LLM.ReasoningEffort != "" || cfg.LLM.STTMode != STTModeAuto {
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
		"DATABASE_URL": "postgres://user:dbpassword@db/x", "LLM_API_KEY": "sk-supersecret", "LLM_MODEL": "test-model", "MOCK_CHANNEL_TOKEN": "mocktoken-0123456789",
		"LINE_CHANNEL_SECRET": "linesecret", "LINE_CHANNEL_ACCESS_TOKEN": "linetoken", "SEED_BOSS_LINE_ID": bossID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.LLM.BaseURL = "https://proxyuser:proxypassword@litellm.internal/v1"
	rendered := cfg.LogValue().String()
	if !strings.Contains(rendered, "litellm.internal/v1") {
		t.Errorf("LogValue lacks the LLM endpoint: %s", rendered)
	}
	for _, secret := range []string{"dbpassword", "sk-supersecret", "mocktoken-0123456789", "linesecret", "linetoken", bossID, "proxypassword"} {
		if strings.Contains(rendered, secret) {
			t.Errorf("LogValue leaks %q: %s", secret, rendered)
		}
	}
	// Operators need to see how voice is transcribed and whether the mock
	// channel is open (it is off by default once LINE is configured).
	for _, want := range []string{"stt_mode=auto", "mock_channel_enabled=false", "mock_channel_token_set=true"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("LogValue lacks %q: %s", want, rendered)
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

func TestMockChannelDefaultsAndToken(t *testing.T) {
	base := map[string]string{"STORAGE_DRIVER": "memory", "LLM_PROVIDER": "mock"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	line := map[string]string{"LINE_CHANNEL_SECRET": "secret", "LINE_CHANNEL_ACCESS_TOKEN": "token"}

	// Development without LINE: on, no token needed.
	cfg, err := LoadFrom(env(base))
	if err != nil || !cfg.Mock.Enabled {
		t.Fatalf("dev without LINE: enabled=%v err=%v", cfg.Mock.Enabled, err)
	}

	// LINE configured: the webhook URL is public, so the mock channel is off
	// unless asked for.
	cfg, err = LoadFrom(env(with(line)))
	if err != nil || cfg.Mock.Enabled {
		t.Fatalf("dev with LINE: enabled=%v err=%v", cfg.Mock.Enabled, err)
	}

	// Asked for next to LINE without a token: refused.
	extra := with(line)
	extra["MOCK_CHANNEL_ENABLED"] = "true"
	if _, err = LoadFrom(env(extra)); err == nil || !strings.Contains(err.Error(), "MOCK_CHANNEL_TOKEN") {
		t.Fatalf("mock next to LINE without a token: err=%v", err)
	}

	// A token someone could guess is refused too: it is all that protects
	// the mock endpoints there.
	extra["MOCK_CHANNEL_TOKEN"] = "s3cret"
	if _, err = LoadFrom(env(extra)); err == nil || !strings.Contains(err.Error(), "at least 16 characters") {
		t.Fatalf("mock next to LINE with a short token: err=%v", err)
	}

	// With a proper token it is allowed.
	const token = "0123456789abcdef"
	extra["MOCK_CHANNEL_TOKEN"] = token
	cfg, err = LoadFrom(env(extra))
	if err != nil || !cfg.Mock.Enabled || cfg.Mock.Token != token {
		t.Fatalf("mock next to LINE with a token: %+v err=%v", cfg.Mock, err)
	}

	// In production the same rules hold without LINE.
	prod := with(map[string]string{"APP_ENV": "production", "STORAGE_DRIVER": "postgres",
		"DATABASE_URL": "postgres://u:p@db/x", "MOCK_CHANNEL_ENABLED": "true", "MOCK_CHANNEL_TOKEN": "short"})
	if _, err = LoadFrom(env(prod)); err == nil || !strings.Contains(err.Error(), "at least 16 characters") {
		t.Fatalf("mock in production with a short token: err=%v", err)
	}

	// Local development without LINE keeps accepting any token (or none).
	if _, err = LoadFrom(env(with(map[string]string{"MOCK_CHANNEL_TOKEN": "dev"}))); err != nil {
		t.Fatalf("dev without LINE and a short token: err=%v", err)
	}
}

func TestSTTMode(t *testing.T) {
	base := map[string]string{"STORAGE_DRIVER": "memory", "LLM_MODEL": "test-model"}
	cfg, err := LoadFrom(env(base))
	if err != nil || cfg.LLM.STTMode != STTModeAuto {
		t.Fatalf("default: mode=%q err=%v", cfg.LLM.STTMode, err)
	}
	for in, want := range map[string]string{
		"Chat": STTModeChat, "gemini": STTModeGemini, "OFF": STTModeOff, "transcriptions": STTModeTranscriptions, "auto": STTModeAuto,
	} {
		base["STT_MODE"] = in
		cfg, err = LoadFrom(env(base))
		if err != nil || cfg.LLM.STTMode != want {
			t.Fatalf("STT_MODE=%s: mode=%q err=%v", in, cfg.LLM.STTMode, err)
		}
	}
	base["STT_MODE"] = "whisper"
	if _, err = LoadFrom(env(base)); err == nil || !strings.Contains(err.Error(), "STT_MODE") {
		t.Fatalf("invalid mode: err=%v", err)
	}
}

// There is no built-in model name: line-ups change too fast for one to stay
// valid, and a wrong default fails only when the first message arrives.
func TestLLMModelIsRequired(t *testing.T) {
	_, err := LoadFrom(env(map[string]string{"STORAGE_DRIVER": "memory"}))
	if err == nil || !strings.Contains(err.Error(), "LLM_MODEL") {
		t.Fatalf("openai provider without LLM_MODEL: err=%v", err)
	}
	// The offline mock needs no model.
	if _, err := LoadFrom(env(map[string]string{"STORAGE_DRIVER": "memory", "LLM_PROVIDER": "mock"})); err != nil {
		t.Fatalf("mock provider: %v", err)
	}
}

func TestReasoningEffort(t *testing.T) {
	base := map[string]string{"STORAGE_DRIVER": "memory", "LLM_MODEL": "test-model"}
	for _, v := range []string{"none", "LOW", "medium", "high", "xhigh", "max", "minimal"} {
		base["LLM_REASONING_EFFORT"] = v
		cfg, err := LoadFrom(env(base))
		if err != nil || cfg.LLM.ReasoningEffort != strings.ToLower(v) {
			t.Fatalf("LLM_REASONING_EFFORT=%s: got %q err=%v", v, cfg.LLM.ReasoningEffort, err)
		}
	}
	base["LLM_REASONING_EFFORT"] = "off"
	if _, err := LoadFrom(env(base)); err == nil || !strings.Contains(err.Error(), "LLM_REASONING_EFFORT") {
		t.Fatalf("invalid effort: err=%v", err)
	}
}

// Every expected value below is what `docker compose config` (v5.8.0) reports
// for the same line in an env_file: the loader and Compose must agree.
func TestDotEnvLinesReadAsDockerComposeReadsThem(t *testing.T) {
	for line, want := range composeVerifiedLines {
		key, got, ok, err := parseDotEnvLine(line)
		if err != nil || !ok || key != "K" || got != want {
			t.Errorf("%q -> key=%q value=%q ok=%v err=%v, want value %q", line, key, got, ok, err, want)
		}
	}
	// Lines that set nothing.
	for _, line := range []string{"", "   ", "\u3000", "\u3000\u2003 ", "# comment", "  # indented comment", "\u3000# comment", "BARE_NAME", "export BARE_NAME"} {
		if _, _, ok, err := parseDotEnvLine(line); ok || err != nil {
			t.Errorf("%q -> ok=%v err=%v, want a skipped line", line, ok, err)
		}
	}
}

// composeVerifiedLines maps .env lines (all setting K) to the value Docker
// Compose gives K. TestDotEnvAgainstDockerCompose re-checks the table against
// the installed Compose when asked to.
var composeVerifiedLines = map[string]string{
	"K=plain":                           "plain",
	"K=  spaced  ":                      "spaced",
	"K=v # note":                        "v",
	"K=v   # note":                      "v",
	"K=a #b #c":                         "a",
	"K=a#b":                             "a#b",
	"K=":                                "",
	"K=v\t# note":                       "v\t# note", // only " #" starts a comment
	`K="a # b"`:                         "a # b",
	"K='# literal'":                     "# literal",
	"K=https://x.test/p?q=1#f":          "https://x.test/p?q=1#f",
	`K="s3cret"   # note`:               "s3cret",
	"K='s3cret'\t#note":                 "s3cret",
	`K="a # b" # c`:                     "a # b",
	`K=""`:                              "",
	`K="" # empty`:                      "",
	`K='a$b\n'`:                         `a$b\n`,
	`K=a\nb`:                            `a\nb`,
	`K=ok"mid"dle`:                      `ok"mid"dle`,
	"K=a=b=c":                           "a=b=c",
	"K = spaced equals":                 "spaced equals",
	"K: yaml style":                     "yaml style",
	"export K=exported":                 "exported",
	"export\tK=tab exported":            "tab exported",
	"  K=indented":                      "indented",
	"K=postgres://u:p@h:5432/db?x=y":    "postgres://u:p@h:5432/db?x=y",
	"K=value\r":                         "value",
	"K=修改意見 # 說明":                       "修改意見",
	"K=  'quoted after spaces'  # note": "quoted after spaces",
	// Docker Compose drops any Unicode space at the start of a line and at
	// the end of a value.
	"K=v\u3000":        "v",
	"K=v\u3000 # note": "v",
	"K=\u3000 # note":  "",
	"K=v\u2003":        "v",
	"\u3000K=lead":     "lead",
	"K='q'\u3000":      "q",
	"K=\u3000":         "",
	"K=v\u3000\u2003":  "v",
	"K=\"q\"\u3000":    "q",
}

// TestDotEnvAgainstDockerCompose asks the installed Docker Compose how it
// reads every line of composeVerifiedLines and compares. It needs docker, so
// it only runs with ORG_AGENT_COMPOSE_PARITY=1 (make test-dotenv-parity).
func TestDotEnvAgainstDockerCompose(t *testing.T) {
	if os.Getenv("ORG_AGENT_COMPOSE_PARITY") == "" {
		t.Skip("set ORG_AGENT_COMPOSE_PARITY=1 to compare the .env loader with the installed docker compose")
	}
	dir := t.TempDir()
	var file strings.Builder
	want := map[string]string{}
	i := 0
	for line, value := range composeVerifiedLines {
		i++
		key := fmt.Sprintf("K%d", i)
		file.WriteString(strings.Replace(line, "K", key, 1) + "\n")
		want[key] = value
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(file.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	compose := "services:\n  app:\n    image: busybox\n    env_file:\n      - path: .env\n"
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte(compose), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("docker", "compose", "-f", "compose.yml", "config", "--format", "json")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker compose config: %v\n%s", err, out)
	}
	var parsed struct {
		Services map[string]struct {
			Environment map[string]*string `json:"environment"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("decode docker compose config: %v\n%s", err, out)
	}
	got := parsed.Services["app"].Environment
	for key, value := range want {
		v, ok := got[key]
		switch {
		case !ok || v == nil:
			t.Errorf("%s: docker compose did not set it, the loader reads %q", key, value)
		// `config` prints a literal $ as $$.
		case strings.ReplaceAll(*v, "$$", "$") != value:
			t.Errorf("%s: docker compose reads %q, the loader reads %q", key, *v, value)
		}
	}
}

// What Docker Compose would read differently (or refuses itself) is an
// error, and the error never repeats the value, which may be a secret.
func TestDotEnvLinesThatWouldDifferAreRefused(t *testing.T) {
	const secret = "sk-proj-s3cret12345"
	for line, want := range map[string]string{
		"K=ab$cd" + secret:              "$",
		`K="x${HOME}` + secret + `"`:    "$",
		`K="esc\"aped` + secret + `"`:   "closing quote",
		`K="line\nbreak` + secret + `"`: `\`,
		`K="say "hi` + secret + `""`:    "closing quote",
		`K="unterminated` + secret:      "does not end",
		"K='it''s" + secret + "'":       "closing quote",
		`K="abc"def` + secret:           "closing quote",
		"K " + secret:                   "no = on this line",
		"LLM_API_KEY " + secret:         "no = on this line",
		// A key pasted on a line of its own looks like a name: it is not echoed.
		secret + " # 我的金鑰": "no = on this line",
		secret + " note":   "no = on this line",
		"K K2=" + secret:   "cannot contain a space",
		// Docker Compose reads the note as the value.
		"K=   # note " + secret: "starts with #",
		"K=#" + secret:          "starts with #",
		// For Docker Compose \' is an escaped quote inside single quotes.
		"K='abc" + secret + `\'`:   "escaped quote",
		"K='a" + secret + `\' #x'`: "escaped quote",
		// Docker Compose keeps a full-width space as part of the value, and
		// refuses one next to the key.
		"K=\u3000" + secret:        "Unicode space",
		"K=\u3000'" + secret + "'": "Unicode space",
		"K=\u2003" + secret:        "Unicode space",
		"K=\u3000#" + secret:       "Unicode space",
		"K\u3000=" + secret:        "cannot contain a space",
		"export\u3000K=" + secret:  "cannot contain a space",
		// A bare name followed by a full-width space: Compose fails on it.
		"K\u3000":                        "no = on this line",
		"export K\u3000":                 "no = on this line",
		"K\u2028":                        "no = on this line",
		"K='" + secret + "'\u3000# note": "closing quote",
		"export":                         "after export",
		"export  ":                       "after export",
		"=" + secret:                     "key is empty",
		"K@Y=" + secret:                  "may only contain",
		"1K=" + secret:                   "may only contain",
	} {
		_, _, ok, err := parseDotEnvLine(line)
		if err == nil || ok {
			t.Errorf("%q was accepted (ok=%v), want an error", line, ok)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q -> error %q, want it to mention %q", line, err, want)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q -> error repeats the value: %v", line, err)
		}
	}
}

// A file with a wrong line is refused as a whole (as Docker Compose does):
// nothing is applied, the error names the line, and a byte order mark or
// CRLF line ends are fine.
func TestLoadDotEnvIsAllOrNothing(t *testing.T) {
	keys := []string{"ORGTEST_FIRST", "ORGTEST_LAST", "ORGTEST_BOM", "ORGTEST_CRLF"}
	for _, k := range keys {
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
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.env")
	if err := os.WriteFile(bad, []byte("ORGTEST_FIRST=1\nORGTEST_KEY sk-s3cret\nORGTEST_LAST=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := LoadDotEnv(bad)
	if err == nil || n != 0 || !strings.Contains(err.Error(), "bad.env:2") || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("bad file: n=%d err=%v, want an error for line 2 that does not repeat the line", n, err)
	}
	for _, k := range []string{"ORGTEST_FIRST", "ORGTEST_LAST"} {
		if v, set := os.LookupEnv(k); set {
			t.Errorf("%s = %q was applied from a refused file", k, v)
		}
	}

	// A NUL character cannot be put in the environment: the file is
	// refused before anything of it is applied, also inside quotes, in a
	// comment and for a file saved as UTF-16.
	for name, content := range map[string]string{
		"nul.env:2":    "ORGTEST_FIRST=1\nORGTEST_KEY=sk-s3\x00cret\nORGTEST_LAST=2\n",
		"quoted.env:2": "ORGTEST_FIRST=1\nORGTEST_KEY='sk-s3\x00cret'\nORGTEST_LAST=2\n",
		"note.env:3":   "ORGTEST_FIRST=1\nORGTEST_LAST=2\n# a note\x00\n",
		"utf16.env:1":  "\xff\xfeO\x00R\x00G\x00T\x00E\x00S\x00T\x00_\x00F\x00I\x00R\x00S\x00T\x00=\x001\x00\n\x00",
	} {
		file, _, _ := strings.Cut(name, ":")
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		n, err := LoadDotEnv(path)
		if err == nil || n != 0 || !strings.Contains(err.Error(), name+": ") || !strings.Contains(err.Error(), "NUL character") || strings.Contains(err.Error(), "s3") {
			t.Errorf("%s: n=%d err=%v, want the NUL error for that line without its content", name, n, err)
		}
		for _, k := range []string{"ORGTEST_FIRST", "ORGTEST_LAST"} {
			if v, set := os.LookupEnv(k); set {
				t.Errorf("%s: %s = %q was applied from a refused file", name, k, v)
			}
		}
	}

	good := filepath.Join(dir, "good.env")
	if err := os.WriteFile(good, []byte("\uFEFFORGTEST_BOM=bom\r\nORGTEST_CRLF=crlf\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := LoadDotEnv(good); err != nil || n != 2 {
		t.Fatalf("good file: n=%d err=%v", n, err)
	}
	for k, want := range map[string]string{"ORGTEST_BOM": "bom", "ORGTEST_CRLF": "crlf"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// A value that starts with "#" is a note that became the value: the
// configuration is refused without repeating it.
func TestCommentLikeValuesAreRefused(t *testing.T) {
	vars := map[string]string{
		"STORAGE_DRIVER": "memory", "LLM_PROVIDER": "mock",
		"LLM_REASONING_EFFORT": "# 留空（不送出這個欄位）",
		"MOCK_CHANNEL_TOKEN":   "# s3cret-note",
	}
	_, err := LoadFrom(env(vars))
	if err == nil {
		t.Fatal("comment-like values were accepted")
	}
	for _, want := range []string{"LLM_REASONING_EFFORT starts with", "MOCK_CHANNEL_TOKEN starts with", "put the note on its own line"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "留空") {
		t.Errorf("error repeats the value: %v", err)
	}
	if n := strings.Count(err.Error(), "LLM_REASONING_EFFORT"); n != 1 {
		t.Errorf("LLM_REASONING_EFFORT reported %d times, want once: %v", n, err)
	}
}

// The shipped template must load cleanly: a value that swallowed its comment
// (KEY=   # note) once turned the mock channel token into the comment text.
func TestEnvExampleParses(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for i, line := range strings.Split(string(raw), "\n") {
		key, value, ok, err := parseDotEnvLine(line)
		if err != nil {
			t.Fatalf(".env.example:%d: %v", i+1, err)
		}
		if !ok {
			continue
		}
		if strings.Contains(value, "#") {
			t.Errorf(".env.example:%d: %s looks like it swallowed a comment: %q", i+1, key, value)
		}
		values[key] = value
	}
	// As shipped (plus nothing else) it must be a valid configuration.
	if _, err := LoadFrom(env(values)); err != nil {
		t.Errorf(".env.example is not a valid configuration: %v", err)
	}
	if v, set := values["MOCK_CHANNEL_TOKEN"]; set && v != "" {
		t.Errorf("MOCK_CHANNEL_TOKEN must not have a default value, got %q", v)
	}
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.openai.com/v1":            "https://api.openai.com/v1",
		"https://user:secret@proxy.example/v1": "https://user:xxxxx@proxy.example/v1",
		"https://tokenonly@proxy.example/v1":   "https://tokenonly@proxy.example/v1",
		"":                                     "",
		"not a url":                            "not a url",
	} {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// A model name with white space is a comment that ended up in the value;
// it must fail at startup, not as a 404 from the provider at demo time.
func TestModelNamesWithWhiteSpaceAreRejected(t *testing.T) {
	base := map[string]string{"STORAGE_DRIVER": "memory", "LLM_API_KEY": "k"}
	for _, tc := range []struct{ key, value string }{
		{"LLM_MODEL", "gpt-6-luna 聊天模型"},
		{"STT_MODEL", "gemini-3.5-flash-lite  語音會自動改走 Gemini 原生 API"},
		{"STT_MODEL", "whisper\u3000說明"},
	} {
		vars := map[string]string{"LLM_MODEL": "chat-model"}
		for k, v := range base {
			vars[k] = v
		}
		vars[tc.key] = tc.value
		if _, err := LoadFrom(env(vars)); err == nil || !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), "white space") {
			t.Errorf("%s=%q: err = %v, want a white-space error", tc.key, tc.value, err)
		}
	}
}

// When a key is set twice in the file the last line wins, as in Docker
// Compose, and the process environment still beats the file.
func TestLoadDotEnvLastValueWins(t *testing.T) {
	keys := []string{"ORGTEST_DUP", "ORGTEST_ENV", "ORGTEST_ONCE"}
	for _, k := range keys {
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
	os.Setenv("ORGTEST_ENV", "from-env")
	path := filepath.Join(t.TempDir(), ".env")
	content := "ORGTEST_DUP=template\nORGTEST_ONCE=1\nORGTEST_ENV=first\nORGTEST_DUP=\nORGTEST_DUP=mine\nORGTEST_ENV=second\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := LoadDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("applied = %d, want 2 distinct variables", n)
	}
	for k, want := range map[string]string{"ORGTEST_DUP": "mine", "ORGTEST_ONCE": "1", "ORGTEST_ENV": "from-env"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// Every commented preset block of .env.example must give a valid
// configuration, with the bare model names, when its lines are uncommented
// on top of the shipped values.
func TestEnvExamplePresetsAreValid(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	shipped := map[string]string{}
	presets := map[string]map[string]string{}
	current := ""
	for i, line := range strings.Split(string(raw), "\n") {
		if key, value, ok, err := parseDotEnvLine(line); err == nil && ok {
			shipped[key] = value
			continue
		}
		body, isComment := strings.CutPrefix(strings.TrimSpace(line), "#")
		if !isComment {
			continue
		}
		// Preset lines are indented further than the preset's title.
		indent := len(body) - len(strings.TrimLeft(body, " "))
		text := strings.TrimSpace(body)
		key, _, isPair := strings.Cut(text, "=")
		switch {
		case indent == 3 && text != "" && !isPair:
			current = text
		case indent >= 5 && isPair && current != "" && key == strings.ToUpper(key) && !strings.ContainsAny(key, " \t"):
			k, v, ok, err := parseDotEnvLine(text)
			if err != nil || !ok {
				t.Fatalf(".env.example:%d: preset line %q does not parse: %v", i+1, text, err)
			}
			if strings.Contains(v, "#") {
				t.Errorf(".env.example:%d: preset line %q: the value swallowed its note (docker compose reads it the same way); put the note on its own line", i+1, text)
			}
			if presets[current] == nil {
				presets[current] = map[string]string{}
			}
			presets[current][k] = v
		case text == "":
		default:
			if indent < 5 {
				current = ""
			}
		}
	}
	if len(presets) < 3 {
		t.Fatalf("found %d preset blocks in .env.example, want at least 3 (OpenAI, Gemini, LiteLLM): %v", len(presets), presets)
	}
	for name, preset := range presets {
		vars := map[string]string{}
		for k, v := range shipped {
			vars[k] = v
		}
		for k, v := range preset {
			if strings.Contains(v, "<") {
				v = "placeholder-model" // <proxy 上的模型名稱>
			}
			vars[k] = v
		}
		vars["LLM_API_KEY"] = "test-key"
		cfg, err := LoadFrom(env(vars))
		if err != nil {
			t.Errorf("preset %q is not a valid configuration: %v", name, err)
			continue
		}
		for _, model := range []string{cfg.LLM.Model, cfg.LLM.STTModel} {
			if strings.ContainsAny(model, " #\t") {
				t.Errorf("preset %q: model %q swallowed its comment", name, model)
			}
		}
		if cfg.LLM.Model == "" || cfg.LLM.STTModel == "" {
			t.Errorf("preset %q: chat model %q, speech model %q; both must be set", name, cfg.LLM.Model, cfg.LLM.STTModel)
		}
	}
}

// HTTP_ADDR is checked at start, not when the listener fails.
func TestListenAddressIsValidated(t *testing.T) {
	base := map[string]string{"STORAGE_DRIVER": "memory", "LLM_PROVIDER": "mock"}
	for _, addr := range []string{":8080", "127.0.0.1:8080", "0.0.0.0:9000", "[::1]:8080", "localhost:8080", ":0"} {
		vars := map[string]string{"HTTP_ADDR": addr}
		for k, v := range base {
			vars[k] = v
		}
		if cfg, err := LoadFrom(env(vars)); err != nil || cfg.HTTPAddr != addr {
			t.Errorf("HTTP_ADDR=%q: HTTPAddr=%q err=%v, want it accepted", addr, cfg.HTTPAddr, err)
		}
	}
	for _, addr := range []string{"8080", "localhost", ":http", ":99999", "127.0.0.1", "a:b:c", ":", ":+8080", "127.0.0.1:-0", ": 8080", ":８０８０"} {
		vars := map[string]string{"HTTP_ADDR": addr}
		for k, v := range base {
			vars[k] = v
		}
		if _, err := LoadFrom(env(vars)); err == nil || !strings.Contains(err.Error(), "HTTP_ADDR must be host:port") {
			t.Errorf("HTTP_ADDR=%q: err=%v, want it refused", addr, err)
		}
	}
}
