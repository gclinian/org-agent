package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unsetEnv removes key for the test and restores it afterwards.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	os.Unsetenv(key)
}

// offlineEnv gives the test the environment `make run-offline` starts the
// server with, apart from ORG_AGENT_DOTENV, and clears what the .env files
// of these tests set.
func offlineEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"APP_ENV": "development", "STORAGE_DRIVER": "memory", "LLM_PROVIDER": "mock", "LOG_FORMAT": "text",
		"LINE_CHANNEL_SECRET": "", "LINE_CHANNEL_ACCESS_TOKEN": "", "MOCK_CHANNEL_ENABLED": "true",
	} {
		t.Setenv(k, v)
	}
	for _, k := range []string{
		dotEnvModeVar, "HTTP_ADDR", "MOCK_CHANNEL_TOKEN", "LLM_TIMEOUT", "LLM_API_KEY", "LLM_REASONING_EFFORT",
		"SEED_BOSS_LINE_ID", "LOG_LEVEL", "ORGTEST_SRV_FIRST",
	} {
		unsetEnv(t, k)
	}
}

func writeEnvFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	// unreadableEnvFile has a line the loader refuses (an unquoted $)
	// between two good ones.
	unreadableEnvFile = "ORGTEST_SRV_FIRST=1\nLLM_API_KEY=sk-ab$cd-s3cret\nHTTP_ADDR=:9090\n"
	// invalidEnvFile reads, but two of its settings are not valid. The
	// offline mode needs neither of them.
	invalidEnvFile = "ORGTEST_SRV_FIRST=1\nLLM_TIMEOUT=60\nSEED_BOSS_LINE_ID=@boss123\n" +
		"HTTP_ADDR=127.0.0.1:18099\nMOCK_CHANNEL_TOKEN=tok-s3cret-0123456789\n"
)

func TestUnusableEnvFileStopsTheServer(t *testing.T) {
	// Only the exact value "optional" selects the other mode.
	for _, mode := range []string{"true", "1", "OPTIONAL", " optional", "optional "} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, mode)
		for _, content := range []string{unreadableEnvFile, invalidEnvFile} {
			if _, ok := loadConfig(writeEnvFile(t, content), &bytes.Buffer{}); ok {
				t.Errorf("%s=%q let the server go on with a .env it cannot use", dotEnvModeVar, mode)
			}
		}
	}

	offlineEnv(t)
	var stderr bytes.Buffer
	if _, ok := loadConfig(writeEnvFile(t, unreadableEnvFile), &stderr); ok {
		t.Fatal("a .env with a refused line let the server go on")
	}
	out := stderr.String()
	if !strings.Contains(out, "invalid .env file:") || !strings.Contains(out, ".env:2:") || strings.Contains(out, "s3cret") {
		t.Errorf("stderr = %q, want the line number and not the value", out)
	}
	if v, set := os.LookupEnv("ORGTEST_SRV_FIRST"); set {
		t.Errorf("ORGTEST_SRV_FIRST = %q was applied from a refused file", v)
	}

	stderr.Reset()
	if _, ok := loadConfig(writeEnvFile(t, invalidEnvFile), &stderr); ok {
		t.Fatal("a .env with invalid settings let the server go on")
	}
	out = stderr.String()
	if !strings.Contains(out, "LLM_TIMEOUT") || !strings.Contains(out, "SEED_BOSS_LINE_ID") || strings.Contains(out, "warning") || strings.Contains(out, "s3cret") {
		t.Errorf("stderr = %q, want both invalid settings named, no warning and no secret", out)
	}
}

// make run-offline is the fallback when the real demo breaks: a .env it
// cannot read is skipped with a warning, and the server stays on loopback.
func TestOptionalEnvFileThatCannotBeReadIsSkipped(t *testing.T) {
	for _, content := range []string{
		unreadableEnvFile,
		// A note after an empty value: Docker Compose reads it as the value.
		"ORGTEST_SRV_FIRST=1\nLLM_REASONING_EFFORT=     # Gemini 留空\nHTTP_ADDR=:9090\n",
	} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, "optional")
		var stderr bytes.Buffer
		cfg, ok := loadConfig(writeEnvFile(t, content), &stderr)
		if !ok {
			t.Fatalf("the optional .env stopped the server: %s", stderr.String())
		}
		out := stderr.String()
		if !strings.Contains(out, "warning:") || !strings.Contains(out, "skipped as a whole") || !strings.Contains(out, ".env:2:") ||
			strings.Contains(out, "s3cret") || strings.Contains(out, "留空") {
			t.Errorf("stderr = %q, want a warning with the line number and not the value", out)
		}
		if v, set := os.LookupEnv("ORGTEST_SRV_FIRST"); set {
			t.Errorf("ORGTEST_SRV_FIRST = %q was applied from a skipped file", v)
		}
		if cfg.HTTPAddr != offlineAddr {
			t.Errorf("HTTPAddr = %q after a skipped file, want %q", cfg.HTTPAddr, offlineAddr)
		}
	}

	// An address given on the command line is kept.
	offlineEnv(t)
	t.Setenv(dotEnvModeVar, "optional")
	t.Setenv("HTTP_ADDR", "127.0.0.1:18098")
	cfg, ok := loadConfig(writeEnvFile(t, unreadableEnvFile), &bytes.Buffer{})
	if !ok || cfg.HTTPAddr != "127.0.0.1:18098" {
		t.Errorf("ok=%v HTTPAddr=%q, want the preset address", ok, cfg.HTTPAddr)
	}
}

// A .env that reads but holds settings that are not valid does not stop the
// fallback either: its settings are dropped, except the address and the mock
// token, which mockcli reads from the same file.
func TestOptionalEnvFileWithInvalidSettingsIsDropped(t *testing.T) {
	offlineEnv(t)
	t.Setenv(dotEnvModeVar, "optional")
	var stderr bytes.Buffer
	cfg, ok := loadConfig(writeEnvFile(t, invalidEnvFile), &stderr)
	if !ok {
		t.Fatalf("the optional .env stopped the server: %s", stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, "warning:") || !strings.Contains(out, "are dropped") || !strings.Contains(out, "LLM_TIMEOUT") ||
		!strings.Contains(out, "SEED_BOSS_LINE_ID") || strings.Contains(out, "s3cret") ||
		!strings.Contains(out, "kept from the file: HTTP_ADDR and MOCK_CHANNEL_TOKEN; listening on 127.0.0.1:18099:") {
		t.Errorf("stderr = %q, want a warning that names the invalid settings and no secret", out)
	}
	if cfg.HTTPAddr != "127.0.0.1:18099" || cfg.Mock.Token != "tok-s3cret-0123456789" {
		t.Errorf("HTTPAddr=%q token set=%v, want the address and the token of the .env", cfg.HTTPAddr, cfg.Mock.Token != "")
	}
	for _, k := range []string{"ORGTEST_SRV_FIRST", "LLM_TIMEOUT", "SEED_BOSS_LINE_ID"} {
		if v, set := os.LookupEnv(k); set {
			t.Errorf("%s = %q is still set after the .env was dropped", k, v)
		}
	}

	// What the command line itself gets wrong stays fatal, with or without
	// a usable .env, and the .env is not blamed for it.
	for _, content := range []string{invalidEnvFile, unreadableEnvFile, "ORGTEST_SRV_FIRST=1\n"} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, "optional")
		t.Setenv("LOG_LEVEL", "verbose")
		stderr.Reset()
		_, ok := loadConfig(writeEnvFile(t, content), &stderr)
		out := stderr.String()
		if ok || !strings.Contains(out, "LOG_LEVEL") || strings.Contains(out, "are dropped") || strings.Count(out, "invalid configuration") != 1 {
			t.Errorf("ok=%v stderr=%q, want the invalid LOG_LEVEL of the environment to stop the server, reported once and without blaming the .env", ok, out)
		}
	}
}

// When one of the kept settings is itself not valid it is dropped as well.
// The other one is kept when that is safe: a token the file set is only
// given up when the server then listens on loopback.
func TestOptionalEnvFileWithInvalidKeptSettings(t *testing.T) {
	const token = "tok-s3cret-0123456789"
	for _, c := range []struct {
		content   string
		addr      string // where the server listens
		token     string // the token it requires
		kept      string // what the warning says was kept
		stillSet  []string
		nowUnset  []string
		presetEnv map[string]string
	}{
		{ // the token is not valid, the address is loopback: the address stays
			content: "ORGTEST_SRV_FIRST=1\nHTTP_ADDR=127.0.0.1:18097\nMOCK_CHANNEL_TOKEN='#x-s3cret'\n",
			addr:    "127.0.0.1:18097", kept: "kept from the file: HTTP_ADDR;",
			stillSet: []string{"HTTP_ADDR"}, nowUnset: []string{"ORGTEST_SRV_FIRST", "MOCK_CHANNEL_TOKEN"},
		},
		{ // the token is not valid, the address is every interface: both go
			content: "ORGTEST_SRV_FIRST=1\nHTTP_ADDR=:9090\nMOCK_CHANNEL_TOKEN='#x-s3cret'\n",
			addr:    offlineAddr, kept: "kept from the file: nothing;",
			nowUnset: []string{"ORGTEST_SRV_FIRST", "HTTP_ADDR", "MOCK_CHANNEL_TOKEN"},
		},
		{ // the address is not valid: the token stays
			content: "ORGTEST_SRV_FIRST=1\nHTTP_ADDR=18080\nMOCK_CHANNEL_TOKEN=" + token + "\n",
			addr:    offlineAddr, token: token, kept: "kept from the file: MOCK_CHANNEL_TOKEN;",
			stillSet: []string{"MOCK_CHANNEL_TOKEN"}, nowUnset: []string{"ORGTEST_SRV_FIRST", "HTTP_ADDR"},
		},
		{ // the address and another setting are not valid, there is no token
			content: "ORGTEST_SRV_FIRST=1\nLLM_TIMEOUT=60\nHTTP_ADDR=localhost\n",
			addr:    offlineAddr, kept: "kept from the file: nothing;",
			nowUnset: []string{"ORGTEST_SRV_FIRST", "HTTP_ADDR", "LLM_TIMEOUT"},
		},
		{ // a token of the environment is never dropped
			content: "ORGTEST_SRV_FIRST=1\nLLM_TIMEOUT=60\nHTTP_ADDR=:9090\n", presetEnv: map[string]string{"MOCK_CHANNEL_TOKEN": token},
			addr: ":9090", token: token, kept: "kept from the file: HTTP_ADDR;",
			stillSet: []string{"HTTP_ADDR", "MOCK_CHANNEL_TOKEN"}, nowUnset: []string{"ORGTEST_SRV_FIRST", "LLM_TIMEOUT"},
		},
	} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, "optional")
		for k, v := range c.presetEnv {
			t.Setenv(k, v)
		}
		var stderr bytes.Buffer
		cfg, ok := loadConfig(writeEnvFile(t, c.content), &stderr)
		if !ok {
			t.Fatalf("%q stopped the fallback: %s", c.content, stderr.String())
		}
		out := stderr.String()
		if !strings.Contains(out, "warning:") || !strings.Contains(out, c.kept) || !strings.Contains(out, "listening on "+c.addr+":") || strings.Contains(out, "s3cret") {
			t.Errorf("%q: stderr = %q, want a warning with %q, the address %s and no secret", c.content, out, c.kept, c.addr)
		}
		if cfg.HTTPAddr != c.addr || cfg.Mock.Token != c.token {
			t.Errorf("%q: HTTPAddr=%q token set=%v, want %q and token set=%v", c.content, cfg.HTTPAddr, cfg.Mock.Token != "", c.addr, c.token != "")
		}
		for _, k := range c.nowUnset {
			if v, set := os.LookupEnv(k); set {
				t.Errorf("%q: %s = %q is still set after the .env was dropped", c.content, k, v)
			}
		}
		for _, k := range c.stillSet {
			if _, set := os.LookupEnv(k); !set {
				t.Errorf("%q: %s was unset although it was kept", c.content, k)
			}
		}
	}

	// The operator asked for every interface on the command line and the
	// token of the file cannot be used: the fallback does not start without
	// a token there.
	offlineEnv(t)
	t.Setenv(dotEnvModeVar, "optional")
	t.Setenv("HTTP_ADDR", ":18096")
	var stderr bytes.Buffer
	if cfg, ok := loadConfig(writeEnvFile(t, "ORGTEST_SRV_FIRST=1\nMOCK_CHANNEL_TOKEN='#x-s3cret'\n"), &stderr); ok {
		t.Errorf("started on %q with token set=%v although the token of the .env was not usable", cfg.HTTPAddr, cfg.Mock.Token != "")
	}
	if out := stderr.String(); !strings.Contains(out, "MOCK_CHANNEL_TOKEN") || strings.Contains(out, "s3cret") || strings.Contains(out, "are dropped") {
		t.Errorf("stderr = %q, want the token error, no secret and no claim that the file was dropped", out)
	}
}

// The offline default must stay on loopback: the mock channel has no token.
func TestOfflineAddrIsLoopback(t *testing.T) {
	if offlineAddr != "127.0.0.1:8080" || !loopbackAddr(offlineAddr) {
		t.Fatalf("offlineAddr = %q, want 127.0.0.1:8080", offlineAddr)
	}
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true, "localhost:8080": true, "[::1]:8080": true,
		":8080": false, "0.0.0.0:8080": false, "192.168.1.10:8080": false, "example.test:8080": false, "8080": false,
	} {
		if got := loopbackAddr(addr); got != want {
			t.Errorf("loopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

// In the optional mode the server listens on loopback unless an address is
// given: the mock channel of the offline mode has no token.
func TestOptionalModeDefaultsToLoopback(t *testing.T) {
	for content, want := range map[string]string{
		"ORGTEST_SRV_FIRST=1\n":                            offlineAddr,
		"ORGTEST_SRV_FIRST=1\nHTTP_ADDR=' '\n":             offlineAddr,
		"ORGTEST_SRV_FIRST=1\nHTTP_ADDR=\"\u3000\"\n":      offlineAddr,
		"ORGTEST_SRV_FIRST=1\nHTTP_ADDR=\n":                offlineAddr,
		"ORGTEST_SRV_FIRST=1\nHTTP_ADDR = :9090\n":         ":9090",
		"ORGTEST_SRV_FIRST=1\nHTTP_ADDR: 127.0.0.1:9091\n": "127.0.0.1:9091",
	} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, "optional")
		var stderr bytes.Buffer
		cfg, ok := loadConfig(writeEnvFile(t, content), &stderr)
		if !ok || stderr.Len() != 0 {
			t.Fatalf("%q: ok=%v stderr=%q, want a quiet start", content, ok, stderr.String())
		}
		if cfg.HTTPAddr != want || os.Getenv("ORGTEST_SRV_FIRST") != "1" {
			t.Errorf("%q: HTTPAddr=%q applied=%q, want %q and the .env applied", content, cfg.HTTPAddr, os.Getenv("ORGTEST_SRV_FIRST"), want)
		}
	}
	// A missing .env is fine as well, and so is a blank address in the
	// environment itself.
	for _, addr := range []string{"", " "} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, "optional")
		if addr != "" {
			t.Setenv("HTTP_ADDR", addr)
		}
		var stderr bytes.Buffer
		if cfg, ok := loadConfig(filepath.Join(t.TempDir(), ".env"), &stderr); !ok || stderr.Len() != 0 || cfg.HTTPAddr != offlineAddr {
			t.Errorf("missing .env, HTTP_ADDR=%q: ok=%v stderr=%q HTTPAddr=%q", addr, ok, stderr.String(), cfg.HTTPAddr)
		}
	}
}

// Without the optional mode nothing changes: the .env is applied, and the
// default address is the one of the configuration.
func TestStrictModeAppliesTheEnvFile(t *testing.T) {
	offlineEnv(t)
	var stderr bytes.Buffer
	cfg, ok := loadConfig(writeEnvFile(t, "ORGTEST_SRV_FIRST=1\nHTTP_ADDR=:9090\n"), &stderr)
	if !ok || stderr.Len() != 0 || cfg.HTTPAddr != ":9090" || os.Getenv("ORGTEST_SRV_FIRST") != "1" {
		t.Errorf("ok=%v stderr=%q HTTPAddr=%q, want the .env applied quietly", ok, stderr.String(), cfg.HTTPAddr)
	}
	offlineEnv(t)
	if cfg, ok := loadConfig(filepath.Join(t.TempDir(), ".env"), &stderr); !ok || cfg.HTTPAddr != ":8080" {
		t.Errorf("missing .env: ok=%v HTTPAddr=%q, want the configuration default", ok, cfg.HTTPAddr)
	}
}
