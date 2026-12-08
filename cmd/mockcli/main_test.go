package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unsetEnv clears key for this test and restores it afterwards.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

// tokenServer serves an empty outbox to requests carrying token and 401 to
// the rest, like the mock channel does.
func tokenServer(t *testing.T, token string) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get(tokenHeader))
		if r.Header.Get(tokenHeader) != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"messages":[],"last_seq":0}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

// TestDotEnvSuppliesTheToken: after `cp .env.example .env` and setting a
// token there, mockcli authenticates without -token, as `make demo` needs.
func TestDotEnvSuppliesTheToken(t *testing.T) {
	for _, k := range []string{"MOCK_CHANNEL_TOKEN", "HTTP_ADDR", "ORG_AGENT_URL"} {
		unsetEnv(t, k)
	}
	dir := t.TempDir()
	env := "# comment\nHTTP_ADDR=:9123\nMOCK_CHANNEL_TOKEN=s3cret   # the server's token\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	srv, seen := tokenServer(t, "s3cret")
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-url", srv.URL, "outbox"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("outbox with the token from .env: %v", err)
	}
	if len(*seen) == 0 || (*seen)[0] != "s3cret" {
		t.Fatalf("server saw tokens %q, want the one from .env", *seen)
	}
	if got := defaultURL(); got != "http://localhost:9123" {
		t.Errorf("defaultURL() = %q, want the port of HTTP_ADDR from .env", got)
	}
}

// TestRealEnvironmentWinsOverDotEnv mirrors the server's precedence.
func TestRealEnvironmentWinsOverDotEnv(t *testing.T) {
	unsetEnv(t, "HTTP_ADDR")
	unsetEnv(t, "ORG_AGENT_URL")
	t.Setenv("MOCK_CHANNEL_TOKEN", "from-env")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("MOCK_CHANNEL_TOKEN=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	srv, seen := tokenServer(t, "from-env")
	if err := run(context.Background(), []string{"-url", srv.URL, "outbox"}, strings.NewReader(""), io.Discard); err != nil {
		t.Fatalf("outbox: %v (server saw %q)", err, *seen)
	}
	if got := defaultURL(); got != "http://localhost:8080" {
		t.Errorf("defaultURL() = %q without HTTP_ADDR, want http://localhost:8080", got)
	}
}

// TestDefaultURLFollowsTheServersAddressRule: the port of HTTP_ADDR is used
// only when the server would accept the address; otherwise both fall back to
// port 8080 (make run-offline drops an address it cannot use). The host is
// localhost, except for a loopback address other than 127.0.0.1, which is
// dialled as written (without its zone).
func TestDefaultURLFollowsTheServersAddressRule(t *testing.T) {
	unsetEnv(t, "ORG_AGENT_URL")
	for addr, want := range map[string]string{
		":9123":                   "http://localhost:9123",
		"0.0.0.0:9123":            "http://localhost:9123",
		"[::]:9123":               "http://localhost:9123",
		"localhost:9123":          "http://localhost:9123",
		"example.org:9123":        "http://localhost:9123",
		"127.0.0.1:9124":          "http://localhost:9124",
		"[::ffff:127.0.0.1]:9124": "http://localhost:9124",
		"127.0.0.2:9124":          "http://127.0.0.2:9124",
		"[::ffff:127.0.0.2]:9124": "http://127.0.0.2:9124",
		"[::1]:9125":              "http://[::1]:9125",
		"[::1%lo]:9125":           "http://[::1]:9125",
		"[fe80::1%eth0]:9125":     "http://localhost:9125",
		"192.0.2.7:9125":          "http://localhost:9125",
		":0":                      "http://localhost:0",
		"":                        "http://localhost:8080",
		"18080":                   "http://localhost:8080",
		":99999":                  "http://localhost:8080",
		":+9126":                  "http://localhost:8080",
		"127.0.0.1:-0":            "http://localhost:8080",
		"127.0.0.1:http":          "http://localhost:8080",
		"localhost":               "http://localhost:8080",
	} {
		t.Setenv("HTTP_ADDR", addr)
		got := defaultURL()
		if got != want {
			t.Errorf("HTTP_ADDR=%q: defaultURL() = %q, want %q", addr, got, want)
		}
		if _, err := url.Parse(got); err != nil {
			t.Errorf("HTTP_ADDR=%q: defaultURL() = %q is not a URL: %v", addr, got, err)
		}
	}
}

// TestMalformedDotEnvOnlyWarns: a broken .env must not stop the CLI.
func TestMalformedDotEnvOnlyWarns(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("this is not a variable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	var stderr bytes.Buffer
	loadDotEnv(".env", &stderr)
	if !strings.Contains(stderr.String(), "警告") {
		t.Fatalf("stderr = %q, want a warning", stderr.String())
	}
}

// TestIdempotencyKeyIsShown: re-sent deliveries are recognisable in the
// CLI output.
func TestIdempotencyKeyIsShown(t *testing.T) {
	var out bytes.Buffer
	printIncoming(&out, outboxMessage{
		Seq: 7, Recipient: "mock-boss", Kind: kindTaskReport, Text: "結案回報",
		IdempotencyKey: "0a1b2c3d-4e5f-6789-abcd-ef0123456789:report",
	})
	if !strings.Contains(out.String(), "冪等鍵 #0A1B2C:report") {
		t.Fatalf("output = %q", out.String())
	}
}

// TestNotFoundExplainsWhyTheMockChannelIsOff: a 404 names the real causes
// (LINE configured or production) and both ways out, not only
// MOCK_CHANNEL_ENABLED, which on its own makes a LINE-configured server
// refuse to start.
func TestNotFoundExplainsWhyTheMockChannelIsOff(t *testing.T) {
	for _, k := range []string{"MOCK_CHANNEL_TOKEN", "HTTP_ADDR", "ORG_AGENT_URL"} {
		unsetEnv(t, k)
	}
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	err := run(context.Background(), []string{"-url", srv.URL, "outbox"}, strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("outbox against a server without the mock channel succeeded")
	}
	for _, want := range []string{"404", "LINE", "APP_ENV=production", "make run-offline", "MOCK_CHANNEL_ENABLED=true", "MOCK_CHANNEL_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("404 message lacks %q:\n%s", want, err)
		}
	}
}

// TestVoiceFlagSaysNoSpeechToText: -voice sends text that the mock channel
// takes as the transcription, so the help must not suggest STT is tested.
func TestVoiceFlagSaysNoSpeechToText(t *testing.T) {
	for _, want := range []string{"直接當成轉寫結果", "不經過語音轉文字"} {
		if !strings.Contains(voiceFlagHelp, want) {
			t.Errorf("-voice help %q lacks %q", voiceFlagHelp, want)
		}
	}
	if strings.Contains(voiceFlagHelp, "會走語音轉文字路徑") {
		t.Errorf("-voice help still claims the speech-to-text path: %q", voiceFlagHelp)
	}
}

func TestAppPortHint(t *testing.T) {
	const want = "如果服務是用 docker compose 啟動的，對外的埠是 APP_PORT=18445：請加上 -url http://localhost:18445（或 make demo BASE_URL=http://localhost:18445）。"
	for _, tc := range []struct{ base, appPort, want string }{
		{"http://localhost:8080", "18445", want},
		{"http://localhost:8080", " 18445 ", want},
		{"http://localhost:8080", "", ""},
		{"http://localhost:8080", "8080", ""},
		{"http://localhost:18445", "18445", ""},
		{"http://localhost", "80", ""},
		{"http://localhost:8080", "abc", ""},
		{"http://localhost:8080", "70000", ""},
	} {
		if got := appPortHint(tc.base, tc.appPort); got != tc.want {
			t.Errorf("appPortHint(%q, %q) = %q, want %q", tc.base, tc.appPort, got, tc.want)
		}
	}
}

// refusedPort returns a local port nothing listens on.
func refusedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	l.Close()
	return port
}

// TestRefusedDefaultURLMentionsAppPort: under docker compose the host port is
// APP_PORT, so a refused default URL says where the service probably is; an
// explicit -url or ORG_AGENT_URL, or an APP_PORT equal to the default's port,
// keeps the plain error.
func TestRefusedDefaultURLMentionsAppPort(t *testing.T) {
	t.Chdir(t.TempDir())
	unsetEnv(t, "MOCK_CHANNEL_TOKEN")
	port := refusedPort(t)
	hint := "對外的埠是 APP_PORT=18445"
	for _, tc := range []struct {
		name              string
		args              []string
		appPort, agentURL string
		wantHint          bool
	}{
		{"default url, APP_PORT differs", []string{"outbox"}, "18445", "", true},
		{"APP_PORT unset", []string{"outbox"}, "", "", false},
		{"APP_PORT equals the default port", []string{"outbox"}, port, "", false},
		{"explicit -url", []string{"-url", "http://127.0.0.1:" + port, "outbox"}, "18445", "", false},
		{"ORG_AGENT_URL", []string{"outbox"}, "18445", "http://127.0.0.1:" + port, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTP_ADDR", "127.0.0.1:"+port)
			t.Setenv("APP_PORT", tc.appPort)
			t.Setenv("ORG_AGENT_URL", tc.agentURL)
			err := run(context.Background(), tc.args, strings.NewReader(""), io.Discard)
			if err == nil || !strings.Contains(err.Error(), "無法連線到") {
				t.Fatalf("err = %v, want a connection error", err)
			}
			if got := strings.Contains(err.Error(), hint); got != tc.wantHint {
				t.Errorf("err = %q, hint shown = %v, want %v", err, got, tc.wantHint)
			}
		})
	}
}
