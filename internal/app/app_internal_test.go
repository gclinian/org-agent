package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/llm"
	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/adapters/storage/memory"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/internal/service"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// TestBusHandlerTimeoutOutlastsTheLease: a draft may use the lease minus the
// orchestrator's safety margin; storing it (up to 10s detached) and one LINE
// call for the card (30s HTTP time-out) come after. A handler deadline at
// the lease itself would cut those off. Nor may the bus cut an inbound
// event's handling before the orchestrator's own incoming deadline.
func TestBusHandlerTimeoutOutlastsTheLease(t *testing.T) {
	for _, lease := range []time.Duration{30 * time.Second, 3 * time.Minute, 10 * time.Minute} {
		got := busHandlerTimeout(lease, service.DefaultIncomingGrace)
		if got < lease+10*time.Second+30*time.Second {
			t.Errorf("busHandlerTimeout(%s) = %s, want at least the lease plus 40s for storing the draft and delivering the card", lease, got)
		}
		if got < service.DefaultIncomingGrace {
			t.Errorf("busHandlerTimeout(%s) = %s, shorter than the incoming grace", lease, got)
		}
	}
	if got := busHandlerTimeout(time.Minute, 9*time.Minute); got != 9*time.Minute {
		t.Errorf("busHandlerTimeout with a 9m incoming grace = %s, want 9m", got)
	}
}

// TestIncomingGraceCoversOneSupervisorTurn: with slower LLM settings the
// grace grows, so the orchestrator's cut-off (a little before the grace)
// still leaves room for every retry of the one chat call a turn makes.
func TestIncomingGraceCoversOneSupervisorTurn(t *testing.T) {
	cases := []struct {
		cfg  config.LLMConfig
		want time.Duration
	}{
		{config.LLMConfig{Provider: config.LLMMock}, service.DefaultIncomingGrace},
		// 3 x 60s + 2 x 10s + 1m + 30s = 4m50s: the 5m default is enough.
		{config.LLMConfig{Provider: config.LLMOpenAI, Timeout: time.Minute, MaxRetries: 2}, service.DefaultIncomingGrace},
		// 3 x 120s + 2 x 10s + 1m + 30s = 7m50s.
		{config.LLMConfig{Provider: config.LLMOpenAI, Timeout: 2 * time.Minute, MaxRetries: 2}, 7*time.Minute + 50*time.Second},
		// 6 x 60s + 5 x 10s + 1m + 30s = 8m20s.
		{config.LLMConfig{Provider: config.LLMOpenAI, Timeout: time.Minute, MaxRetries: 5}, 8*time.Minute + 20*time.Second},
	}
	for _, c := range cases {
		if got := incomingGrace(c.cfg); got != c.want {
			t.Errorf("incomingGrace(timeout %s, retries %d) = %s, want %s", c.cfg.Timeout, c.cfg.MaxRetries, got, c.want)
		}
		grace := incomingGrace(c.cfg)
		turn := time.Duration(c.cfg.MaxRetries+1) * c.cfg.Timeout
		if cutoff := grace - min(grace/6, 30*time.Second); c.cfg.Provider == config.LLMOpenAI && cutoff < turn+time.Minute {
			t.Errorf("grace %s cuts a turn off at %s, before %d attempts of %s and the turn overhead", grace, cutoff, c.cfg.MaxRetries+1, c.cfg.Timeout)
		}
	}
}

// TestShutdownPlanSplitsTheBudget: the HTTP drain cannot eat the bus's
// minimum drain time or the cleanup reserve, whatever it does.
func TestShutdownPlanSplitsTheBudget(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	plan := func(total time.Duration) (deadline time.Time, p shutdownPlan) {
		deadline = now.Add(total)
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		t.Cleanup(cancel)
		return deadline, planShutdown(ctx, now)
	}

	deadline, p := plan(25 * time.Second)
	if got := p.httpUntil.Sub(now); got != 10*time.Second {
		t.Errorf("default budget: HTTP drain %s, want 10s", got)
	}
	if got := p.drainUntil.Sub(p.httpUntil); got != minBusDrain {
		t.Errorf("default budget: bus minimum %s, want %s", got, minBusDrain)
	}
	if got := deadline.Sub(p.drainUntil); got != shutdownCleanupReserve {
		t.Errorf("default budget: cleanup reserve %s, want %s", got, shutdownCleanupReserve)
	}

	// A short deadline keeps the proportions: 2/5 reserve, 1/5 bus, 2/5 HTTP.
	deadline, p = plan(5 * time.Second)
	if p.httpUntil.Sub(now) != 2*time.Second || p.drainUntil.Sub(p.httpUntil) != time.Second || deadline.Sub(p.drainUntil) != 2*time.Second {
		t.Errorf("5s budget: http until +%s, drain until +%s", p.httpUntil.Sub(now), p.drainUntil.Sub(now))
	}

	// A long one gives the HTTP drain everything above the fixed parts.
	_, p = plan(2 * time.Minute)
	if got := p.httpUntil.Sub(now); got != 2*time.Minute-shutdownCleanupReserve-minBusDrain {
		t.Errorf("2m budget: HTTP drain %s", got)
	}

	if p := planShutdown(context.Background(), now); !p.httpUntil.IsZero() || !p.drainUntil.IsZero() {
		t.Errorf("no deadline: plan %+v, want none", p)
	}
	ctx, stop := shutdownPlan{}.drainContext(context.Background())
	defer stop()
	if _, ok := ctx.Deadline(); ok {
		t.Error("drain context got a deadline the caller did not set")
	}
}

type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *stepClock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.now = t }

// TestDemoRefresherReseedsOnANewLocalDate covers the refresh decision: only a
// change of the local date (in the app's zone, not UTC) re-seeds, the seed
// gets that local day, and a failed re-seed is retried at the next check.
func TestDemoRefresherReseedsOnANewLocalDate(t *testing.T) {
	taipei, err := time.LoadLocation("Asia/Taipei")
	if err != nil {
		t.Fatal(err)
	}
	clock := &stepClock{now: time.Date(2026, 12, 8, 10, 0, 0, 0, taipei)}
	var seeded []time.Time
	var fail error
	r := newDemoRefresher(clock, taipei, func(_ context.Context, today time.Time) error {
		if fail != nil {
			return fail
		}
		seeded = append(seeded, today)
		return nil
	}, clock.Now(), discard())
	ctx := context.Background()

	check := func(want bool) {
		t.Helper()
		got, err := r.refreshIfDue(ctx)
		if err != nil || got != want {
			t.Fatalf("refreshIfDue at %s = %v, %v; want %v", clock.Now(), got, err, want)
		}
	}
	check(false) // same day as the initial seed
	clock.set(time.Date(2026, 12, 8, 23, 59, 0, 0, taipei))
	check(false)
	// 16:30 UTC on the 8th is already the 9th in Taipei.
	clock.set(time.Date(2026, 12, 8, 16, 30, 0, 0, time.UTC))
	check(true)
	if len(seeded) != 1 || seeded[0].Location() != taipei || seeded[0].Format(time.DateOnly) != "2026-12-09" {
		t.Fatalf("seeded for %v, want 2026-12-09 in Asia/Taipei", seeded)
	}
	check(false)

	fail = errors.New("database is down")
	clock.set(time.Date(2026, 12, 10, 8, 0, 0, 0, taipei))
	if got, err := r.refreshIfDue(ctx); err == nil || got {
		t.Fatalf("failing re-seed = %v, %v; want the error", got, err)
	}
	fail = nil
	check(true) // retried, not skipped
	if len(seeded) != 2 || seeded[1].Format(time.DateOnly) != "2026-12-10" {
		t.Fatalf("seeded = %v", seeded)
	}
}

// TestDemoRefresherNeverSeededSeedsOnFirstCheck: a zero seededFor means the
// first check seeds.
func TestDemoRefresherNeverSeededSeedsOnFirstCheck(t *testing.T) {
	clock := &stepClock{now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	calls := 0
	r := newDemoRefresher(clock, time.UTC, func(context.Context, time.Time) error { calls++; return nil }, time.Time{}, discard())
	if got, err := r.refreshIfDue(context.Background()); err != nil || !got || calls != 1 {
		t.Fatalf("first check = %v, %v (calls %d); want a seed", got, err, calls)
	}
}

// TestDemoRefresherRunStopsWithItsContext: the background loop checks on
// every tick and exits when its context ends (App.Shutdown waits for it).
func TestDemoRefresherRunStopsWithItsContext(t *testing.T) {
	clock := &stepClock{now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	var mu sync.Mutex
	calls := 0
	r := newDemoRefresher(clock, time.UTC, func(context.Context, time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}, clock.Now(), discard())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.run(ctx, time.Millisecond) }()

	clock.set(clock.Now().AddDate(0, 0, 1))
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the loop re-seeded %d times after a date change, want 1", n)
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop when its context ended")
	}
}

type failingEmployees struct{ ports.EmployeeRepository }

func (failingEmployees) FindByIdentity(context.Context, domain.ChannelType, string) (*domain.Employee, error) {
	return nil, errors.New("connection refused")
}

// TestLINEKnownSenderIsWired: the LINE adapter is told which accounts are
// bound, so it neither downloads nor transcribes a stranger's voice message.
func TestLINEKnownSenderIsWired(t *testing.T) {
	ctx := context.Background()
	employees := memory.NewEmployeeRepository()
	if err := employees.Upsert(domain.Employee{ID: "emp-1", Name: "王小明", Role: domain.RoleStaff, Active: true}); err != nil {
		t.Fatal(err)
	}
	if err := employees.BindIdentity(ctx, domain.Identity{EmployeeID: "emp-1", Channel: domain.ChannelLINE, ExternalUserID: "U-bound"}); err != nil {
		t.Fatal(err)
	}
	if err := employees.BindIdentity(ctx, domain.Identity{EmployeeID: "emp-1", Channel: domain.ChannelMock, ExternalUserID: "U-mock-only"}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{LINE: config.LINEConfig{ChannelSecret: "s", ChannelAccessToken: "t"}}
	known := lineConfig(cfg, mockllm.NewBrain(), employees, ports.SystemClock{}, discard()).KnownSender
	if known == nil {
		t.Fatal("line.Config.KnownSender is not set: every stranger's voice message would be transcribed")
	}
	for id, want := range map[string]bool{"U-bound": true, "U-stranger": false, "U-mock-only": false} {
		if got, err := known(ctx, id); err != nil || got != want {
			t.Errorf("KnownSender(%q) = %v, %v; want %v", id, got, err, want)
		}
	}
	if _, err := knownSender(failingEmployees{}, domain.ChannelLINE)(ctx, "U-bound"); err == nil {
		t.Error("a lookup failure was reported as an unknown sender (the adapter fails open only on an error)")
	}
}

// logged runs logVoiceSetup and returns the WARN lines and everything logged.
func logged(t *testing.T, cfg config.LLMConfig, model ports.LLMProvider) (warns []string, all string) {
	t.Helper()
	var buf bytes.Buffer
	logVoiceSetup(slog.New(slog.NewTextHandler(&buf, nil)), cfg, model)
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "level=WARN") {
			warns = append(warns, line)
		}
	}
	return warns, buf.String()
}

func llmConfig(base, sttBase, mode, model string) config.LLMConfig {
	return config.LLMConfig{
		Provider: config.LLMOpenAI, BaseURL: base, Model: "m", STTBaseURL: sttBase, STTMode: mode, STTModel: model, STTLanguage: "zh",
	}
}

// TestVoiceSetupIsLoggedAndBadSetupsWarned: the effective speech-to-text
// mode is logged at startup, and setups under which voice messages fail
// are warned about.
func TestVoiceSetupIsLoggedAndBadSetupsWarned(t *testing.T) {
	const (
		openai  = "https://api.openai.com/v1"
		gemini  = "https://generativelanguage.googleapis.com/v1beta/openai"
		litellm = "http://litellm:4000/v1"
	)
	cases := []struct {
		name     string
		cfg      config.LLMConfig
		mode     string
		wantWarn []string
		wantInfo string
	}{
		{"openai gpt-transcribe", llmConfig(openai, "", config.STTModeAuto, "gpt-transcribe"), "transcriptions", nil, ""},
		{"openai retired whisper", llmConfig(openai, "", config.STTModeAuto, "whisper-1"), "transcriptions", []string{"retired"}, ""},
		{"gemini auto with a gemini model", llmConfig(gemini, "", config.STTModeAuto, "gemini-3.5-flash-lite"), "gemini", nil, ""},
		{"gemini auto with the dedicated model", llmConfig(gemini, "", config.STTModeAuto, "gemini-3.5-transcribe"), "gemini", nil, ""},
		{"gemini auto with an openai model", llmConfig(gemini, "", config.STTModeAuto, "gpt-transcribe"), "gemini", []string{"OpenAI model"}, ""},
		{"gemini shut-down model", llmConfig(gemini, "", config.STTModeAuto, "gemini-2.5-flash"), "gemini", []string{"retired"}, ""},
		{"gemini forced to transcriptions", llmConfig(gemini, "", config.STTModeTranscriptions, "gemini-3.5-flash-lite"), "transcriptions", []string{"no /audio/transcriptions"}, ""},
		{"gemini forced to chat", llmConfig(gemini, "", config.STTModeChat, "gemini-3.5-flash-lite"), "chat", []string{"M4A"}, ""},
		{"chat elsewhere", llmConfig(litellm, "", config.STTModeChat, "some-audio-model"), "chat", []string{"M4A"}, ""},
		{"chat with a transcription model", llmConfig(gemini, "", config.STTModeChat, "gpt-transcribe"), "chat", []string{"transcription-only model"}, ""},
		{"gemini model through a proxy's transcriptions", llmConfig(litellm, "", config.STTModeTranscriptions, "gemini-3.5-flash-lite"), "transcriptions", []string{"LiteLLM"}, ""},
		{"native gemini through a proxy", llmConfig(litellm, "", config.STTModeGemini, "gemini-3.5-flash-lite"), "gemini", nil, "native generateContent"},
		{"native gemini sent to openai", llmConfig(openai, "", config.STTModeGemini, "gemini-3.5-flash-lite"), "gemini", []string{"voice messages will fail"}, ""},
		{"native gemini sent to azure openai", llmConfig("https://team.openai.azure.com/openai/v1", "", config.STTModeGemini, "gemini-3.5-flash-lite"), "gemini", []string{"voice messages will fail"}, ""},
		{"gemini chat, openai speech", llmConfig(gemini, openai, config.STTModeAuto, "gpt-transcribe"), "transcriptions", nil, ""},
		{"no speech model", llmConfig(openai, "", config.STTModeAuto, ""), "off", []string{"STT_MODEL is empty"}, ""},
		{"speech switched off", llmConfig(openai, "", config.STTModeOff, "gpt-transcribe"), "off", nil, "STT_MODE=off"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, err := llm.New(llm.Config{
				BaseURL: c.cfg.BaseURL, Model: c.cfg.Model, STTBaseURL: c.cfg.STTBaseURL, STTModel: c.cfg.STTModel, STTMode: c.cfg.STTMode,
			})
			if err != nil {
				t.Fatal(err)
			}
			warns, all := logged(t, c.cfg, client)
			if !strings.Contains(all, "stt_mode="+c.mode+" ") {
				t.Errorf("effective mode %q not logged:\n%s", c.mode, all)
			}
			if len(warns) != len(c.wantWarn) {
				t.Fatalf("warnings = %q, want %d about %q", warns, len(c.wantWarn), c.wantWarn)
			}
			for i, w := range c.wantWarn {
				if !strings.Contains(warns[i], w) {
					t.Errorf("warning %d = %q, want one about %q", i, warns[i], w)
				}
			}
			if c.wantInfo != "" && !strings.Contains(all, c.wantInfo) {
				t.Errorf("log lacks the note about %q:\n%s", c.wantInfo, all)
			}
		})
	}

	warns, all := logged(t, config.LLMConfig{Provider: config.LLMMock}, mockllm.NewBrain())
	if len(warns) != 0 || !strings.Contains(all, "stt_mode=none") {
		t.Errorf("mock provider: warns %q, log %s", warns, all)
	}
}

// TestNewLLMPassesSTTMode: STT_MODE reaches the client, so an OpenAI-style
// endpoint can be told to transcribe through chat completions (Vertex AI's
// endpoint is not auto-detected).
func TestNewLLMPassesSTTMode(t *testing.T) {
	cfg := llmConfig("https://example.com/v1", "", config.STTModeChat, "gemini-3.5-flash-lite")
	model, err := newLLM(cfg, discard())
	if err != nil {
		t.Fatal(err)
	}
	client, ok := model.(*llm.Client)
	if !ok {
		t.Fatalf("newLLM returned %T", model)
	}
	if got := client.STTMode(); got != llm.STTModeChat {
		t.Fatalf("STTMode() = %q, want %q", got, llm.STTModeChat)
	}
}

// TestLLMClientConfigPassesEverySetting: reasoning effort reaches the chat
// requests, and LLM_MAX_RETRIES=0 really disables retries (the client
// reads 0 as its default of 2).
func TestLLMClientConfigPassesEverySetting(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	temp := 0.3
	cfg := config.LLMConfig{
		Provider: config.LLMOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "gpt-6-luna", Temperature: &temp,
		ReasoningEffort: "none", Timeout: 5 * time.Second, MaxRetries: 0,
		STTBaseURL: "https://stt.example.com/v1", STTAPIKey: "sk", STTModel: "gpt-transcribe", STTMode: config.STTModeTranscriptions,
	}
	got := LLMClientConfig(cfg, discard())
	if got.ReasoningEffort != "none" || got.Model != "gpt-6-luna" || got.Timeout != 5*time.Second || got.DefaultTemperature != &temp ||
		got.STTBaseURL != cfg.STTBaseURL || got.STTAPIKey != "sk" || got.STTModel != "gpt-transcribe" || got.STTMode != config.STTModeTranscriptions {
		t.Fatalf("LLMClientConfig = %+v", got)
	}
	if got.MaxRetries >= 0 {
		t.Fatalf("LLM_MAX_RETRIES=0 maps to MaxRetries %d, which the client reads as its default", got.MaxRetries)
	}
	cfg.MaxRetries = 3
	if got := LLMClientConfig(cfg, discard()); got.MaxRetries != 3 {
		t.Fatalf("LLM_MAX_RETRIES=3 maps to %d", got.MaxRetries)
	}

	cfg.MaxRetries = 0
	model, err := newLLM(cfg, discard())
	if err != nil {
		t.Fatal(err)
	}
	_, err = model.Chat(context.Background(), ports.ChatRequest{Messages: []domain.ChatMessage{{Role: domain.ChatRoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("chat against a failing server succeeded")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("server saw %d requests with LLM_MAX_RETRIES=0, want 1", len(bodies))
	}
	if bodies[0]["reasoning_effort"] != "none" {
		t.Fatalf("chat body reasoning_effort = %v, want none", bodies[0]["reasoning_effort"])
	}
}

// TestReasoningModelWithoutEffortNoneIsWarned: an OpenAI GPT-6 model calls
// tools over Chat Completions only with reasoning_effort none; the server
// says so at startup, like preflight does.
func TestReasoningModelWithoutEffortNoneIsWarned(t *testing.T) {
	cases := []struct {
		name, base, model, effort string
		warn                      bool
	}{
		{"gpt-6 without effort", "https://api.openai.com/v1", "gpt-6-luna", "", true},
		{"gpt-6 with low effort", "https://api.openai.com/v1", "gpt-6-luna", "low", true},
		{"gpt-6 through a proxy", "http://litellm:4000/v1", "gpt-6-luna", "", true},
		{"gpt-6 with effort none", "https://api.openai.com/v1", "gpt-6-luna", "none", false},
		{"gpt-4o-mini", "https://api.openai.com/v1", "gpt-4o-mini", "", false},
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-3.5-flash-lite", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			cfg := config.LLMConfig{Provider: config.LLMOpenAI, BaseURL: c.base, APIKey: "k", Model: c.model, ReasoningEffort: c.effort}
			logModelSetup(slog.New(slog.NewTextHandler(&buf, nil)), cfg)
			got := strings.Contains(buf.String(), "level=WARN") && strings.Contains(buf.String(), "LLM_REASONING_EFFORT=none")
			if got != c.warn {
				t.Errorf("warned = %v, want %v; log:\n%s", got, c.warn, buf.String())
			}
		})
	}
	var buf bytes.Buffer
	logModelSetup(slog.New(slog.NewTextHandler(&buf, nil)), config.LLMConfig{Provider: config.LLMMock})
	if buf.Len() != 0 {
		t.Errorf("mock provider: %s", buf.String())
	}
}

// TestTokenlessMockChannelOffLoopbackIsWarned: without MOCK_CHANNEL_TOKEN
// the mock endpoints let anyone act as any employee; the server warns unless
// it listens on loopback only.
func TestTokenlessMockChannelOffLoopbackIsWarned(t *testing.T) {
	cases := []struct {
		addr, token, published string
		warn                   bool
	}{
		{":8080", "", "", true},
		{"0.0.0.0:8080", "", "", true},
		{"[::]:8080", "", "", true},
		{"192.168.0.10:8080", "", "", true},
		{"devbox.local:8080", "", "", true},
		{"127.0.0.1:8080", "", "", false},
		{"[::1]:8080", "", "", false},
		{"localhost:8080", "", "", false},
		{":8080", "a-long-enough-mock-token", "", false},
		// docker compose: the container listens on every interface, and the
		// host publishes the port where APP_BIND says (compose passes it in
		// as ORG_AGENT_PUBLISHED_BIND).
		{":8080", "", "127.0.0.1", false},
		{":8080", "", "::1", false},
		{":8080", "", "0.0.0.0", true},
		{":8080", "", "192.168.0.10", true},
	}
	for _, c := range cases {
		t.Run(c.addr+"/"+c.token+"/"+c.published, func(t *testing.T) {
			var buf bytes.Buffer
			cfg := config.Config{HTTPAddr: c.addr, PublishedBind: c.published}
			cfg.Mock.Enabled, cfg.Mock.Token = true, c.token
			if _, _, err := newChannels(cfg, mockllm.NewBrain(), memory.NewEmployeeRepository(), ports.SystemClock{}, nil, nil,
				slog.New(slog.NewTextHandler(&buf, nil))); err != nil {
				t.Fatal(err)
			}
			got := strings.Contains(buf.String(), "anyone who can reach the port")
			if got != c.warn {
				t.Errorf("warned = %v, want %v; log:\n%s", got, c.warn, buf.String())
			}
			if got && !strings.Contains(buf.String(), "level=WARN msg=\"mock channel") {
				t.Errorf("not a WARN line:\n%s", buf.String())
			}
		})
	}
}
