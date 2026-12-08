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
		!strings.Contains(out, "SEED_BOSS_LINE_ID") || strings.Contains(out, "s3cret") {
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
	// a usable .env.
	for _, content := range []string{invalidEnvFile, unreadableEnvFile, "ORGTEST_SRV_FIRST=1\n"} {
		offlineEnv(t)
		t.Setenv(dotEnvModeVar, "optional")
		t.Setenv("LOG_LEVEL", "verbose")
		stderr.Reset()
		if _, ok := loadConfig(writeEnvFile(t, content), &stderr); ok || !strings.Contains(stderr.String(), "LOG_LEVEL") {
			t.Errorf("ok=%v stderr=%q, want the invalid LOG_LEVEL of the environment to stop the server", ok, stderr.String())
		}
	}

	// So does a kept setting that is itself not valid.
	offlineEnv(t)
	t.Setenv(dotEnvModeVar, "optional")
	stderr.Reset()
	if _, ok := loadConfig(writeEnvFile(t, "ORGTEST_SRV_FIRST=1\nMOCK_CHANNEL_TOKEN='#x'\n"), &stderr); ok || !strings.Contains(stderr.String(), "MOCK_CHANNEL_TOKEN") {
		t.Errorf("ok=%v stderr=%q, want the invalid MOCK_CHANNEL_TOKEN to stop the server", ok, stderr.String())
	}
}

// In the optional mode the server listens on loopback unless an address is
// given: the mock channel of the offline mode has no token.
func TestOptionalModeDefaultsToLoopback(t *testing.T) {
	for content, want := range map[string]string{
		"ORGTEST_SRV_FIRST=1\n":                            offlineAddr,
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
	// A missing .env is fine as well.
	offlineEnv(t)
	t.Setenv(dotEnvModeVar, "optional")
	var stderr bytes.Buffer
	if cfg, ok := loadConfig(filepath.Join(t.TempDir(), ".env"), &stderr); !ok || stderr.Len() != 0 || cfg.HTTPAddr != offlineAddr {
		t.Errorf("missing .env: ok=%v stderr=%q HTTPAddr=%q", ok, stderr.String(), cfg.HTTPAddr)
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
