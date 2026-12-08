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

func writeEnvFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// badEnvFile has a line the loader refuses (an unquoted $) between two good
// ones.
const badEnvFile = "ORGTEST_SRV_FIRST=1\nLLM_API_KEY=sk-ab$cd-s3cret\nHTTP_ADDR=:9090\n"

func TestUnreadableEnvFileStopsTheServer(t *testing.T) {
	for _, k := range []string{dotEnvModeVar, "ORGTEST_SRV_FIRST", "LLM_API_KEY", "HTTP_ADDR"} {
		unsetEnv(t, k)
	}
	var stderr bytes.Buffer
	if loadEnvFile(writeEnvFile(t, badEnvFile), &stderr) {
		t.Fatal("a .env with a refused line let the server go on")
	}
	out := stderr.String()
	if !strings.Contains(out, "invalid .env file:") || !strings.Contains(out, ".env:2:") || strings.Contains(out, "s3cret") {
		t.Errorf("stderr = %q, want the line number and not the value", out)
	}
	if v, set := os.LookupEnv("ORGTEST_SRV_FIRST"); set {
		t.Errorf("ORGTEST_SRV_FIRST = %q was applied from a refused file", v)
	}
}

// make run-offline is the fallback when the real demo breaks: a .env it
// cannot read is skipped with a warning, and the server stays on loopback.
func TestOptionalEnvFileIsSkippedWithAWarning(t *testing.T) {
	for _, k := range []string{"ORGTEST_SRV_FIRST", "LLM_API_KEY", "HTTP_ADDR"} {
		unsetEnv(t, k)
	}
	t.Setenv(dotEnvModeVar, "optional")
	for _, content := range []string{
		badEnvFile,
		// A note after an empty value: Docker Compose reads it as the value.
		"ORGTEST_SRV_FIRST=1\nLLM_REASONING_EFFORT=     # Gemini 留空\nHTTP_ADDR=:9090\n",
	} {
		os.Unsetenv("HTTP_ADDR")
		var stderr bytes.Buffer
		if !loadEnvFile(writeEnvFile(t, content), &stderr) {
			t.Fatalf("the optional .env stopped the server: %s", stderr.String())
		}
		out := stderr.String()
		if !strings.Contains(out, "warning:") || !strings.Contains(out, ".env:2:") || strings.Contains(out, "s3cret") || strings.Contains(out, "留空") {
			t.Errorf("stderr = %q, want a warning with the line number and not the value", out)
		}
		if v, set := os.LookupEnv("ORGTEST_SRV_FIRST"); set {
			t.Errorf("ORGTEST_SRV_FIRST = %q was applied from a skipped file", v)
		}
		if got := os.Getenv("HTTP_ADDR"); got != offlineAddr {
			t.Errorf("HTTP_ADDR = %q after a skipped file, want %q", got, offlineAddr)
		}
	}

	// An address given on the command line is kept.
	t.Setenv("HTTP_ADDR", "127.0.0.1:18099")
	if !loadEnvFile(writeEnvFile(t, badEnvFile), &bytes.Buffer{}) {
		t.Fatal("the optional .env stopped the server")
	}
	if got := os.Getenv("HTTP_ADDR"); got != "127.0.0.1:18099" {
		t.Errorf("HTTP_ADDR = %q, want the preset address", got)
	}
}

func TestReadableEnvFileIsAppliedInBothModes(t *testing.T) {
	for _, mode := range []string{"", "optional"} {
		for _, k := range []string{"ORGTEST_SRV_FIRST", "HTTP_ADDR"} {
			unsetEnv(t, k)
		}
		t.Setenv(dotEnvModeVar, mode)
		var stderr bytes.Buffer
		if !loadEnvFile(writeEnvFile(t, "ORGTEST_SRV_FIRST=1\nHTTP_ADDR=:9090\n"), &stderr) || stderr.Len() != 0 {
			t.Fatalf("mode %q: a readable .env was refused or warned about: %s", mode, stderr.String())
		}
		if os.Getenv("ORGTEST_SRV_FIRST") != "1" || os.Getenv("HTTP_ADDR") != ":9090" {
			t.Errorf("mode %q: the .env was not applied", mode)
		}
		// A missing file is fine too.
		if !loadEnvFile(filepath.Join(t.TempDir(), ".env"), &stderr) || stderr.Len() != 0 {
			t.Errorf("mode %q: a missing .env was refused or warned about: %s", mode, stderr.String())
		}
	}
}
