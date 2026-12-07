package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// TestBusHandlerTimeoutOutlastsTheLease: a draft may use the lease minus the
// orchestrator's safety margin; storing it (up to 10s detached) and one LINE
// call for the card (30s HTTP time-out) come after. A handler deadline at
// the lease itself would cut those off.
func TestBusHandlerTimeoutOutlastsTheLease(t *testing.T) {
	for _, lease := range []time.Duration{30 * time.Second, 3 * time.Minute, 10 * time.Minute} {
		got := busHandlerTimeout(lease)
		if got < lease+10*time.Second+30*time.Second {
			t.Errorf("busHandlerTimeout(%s) = %s, want at least the lease plus 40s for storing the draft and delivering the card", lease, got)
		}
	}
}

// TestDrainContextKeepsTheCleanupReserve: Shutdown stops draining early
// enough that the cancelled handlers' detached bookkeeping still fits in the
// caller's deadline.
func TestDrainContextKeepsTheCleanupReserve(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	outer, _ := ctx.Deadline()
	drain, stop := drainContext(ctx)
	defer stop()
	inner, ok := drain.Deadline()
	if !ok || outer.Sub(inner) < shutdownCleanupReserve-time.Millisecond || outer.Sub(inner) > shutdownCleanupReserve {
		t.Fatalf("drain deadline %v before the shutdown deadline, want %s", outer.Sub(inner), shutdownCleanupReserve)
	}

	short, cancelShort := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancelShort()
	outer, _ = short.Deadline()
	drain, stop = drainContext(short)
	defer stop()
	inner, _ = drain.Deadline()
	if left := time.Until(inner); left <= 0 || outer.Sub(inner) < time.Second {
		t.Fatalf("short deadline: drain ends %v before it with %v left; want about half each", outer.Sub(inner), left)
	}

	drain, stop = drainContext(context.Background())
	defer stop()
	if _, ok := drain.Deadline(); ok {
		t.Fatal("drain context got a deadline the caller did not set")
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
// mode is logged at startup, and setups under which every voice message
// fails are warned about.
func TestVoiceSetupIsLoggedAndBadSetupsWarned(t *testing.T) {
	const (
		openai = "https://api.openai.com/v1"
		gemini = "https://generativelanguage.googleapis.com/v1beta/openai"
	)
	cases := []struct {
		name     string
		cfg      config.LLMConfig
		mode     string
		wantWarn string
	}{
		{"openai whisper", llmConfig(openai, "", config.STTModeAuto, "whisper-1"), "transcriptions", ""},
		{"gemini auto with gemini model", llmConfig(gemini, "", config.STTModeAuto, "gemini-2.5-flash"), "chat", ""},
		{"gemini auto with the whisper default", llmConfig(gemini, "", config.STTModeAuto, "whisper-1"), "chat", "transcription-only model"},
		{"gemini forced to transcriptions", llmConfig(gemini, "", config.STTModeTranscriptions, "gemini-2.5-flash"), "transcriptions", "no /audio/transcriptions"},
		{"gemini chat, openai speech", llmConfig(gemini, openai, config.STTModeAuto, "whisper-1"), "transcriptions", ""},
		{"no speech model", llmConfig(openai, "", config.STTModeAuto, ""), "transcriptions", "STT_MODEL is empty"},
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
			if !strings.Contains(all, "stt_mode="+c.mode) {
				t.Errorf("effective mode %q not logged:\n%s", c.mode, all)
			}
			switch {
			case c.wantWarn == "" && len(warns) > 0:
				t.Errorf("unexpected warning: %q", warns)
			case c.wantWarn != "" && (len(warns) != 1 || !strings.Contains(warns[0], c.wantWarn)):
				t.Errorf("warnings = %q, want one about %q", warns, c.wantWarn)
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
	cfg := llmConfig("https://example.com/v1", "", config.STTModeChat, "gemini-2.5-flash")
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
