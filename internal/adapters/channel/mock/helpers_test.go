package mock

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

var testNow = time.Date(2026, 12, 16, 9, 30, 0, 0, time.FixedZone("Asia/Taipei", 8*3600))

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

type fakeTranscriber struct {
	text string
	err  error

	mu       sync.Mutex
	calls    int
	filename string
	audio    []byte
}

func (f *fakeTranscriber) Transcribe(_ context.Context, req ports.TranscribeRequest) (string, error) {
	audio, err := io.ReadAll(req.Audio)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.filename = req.Filename
	f.audio = audio
	return f.text, f.err
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func newTestAdapter(t *testing.T, cfg Config) *Adapter {
	t.Helper()
	if cfg.Clock == nil {
		cfg.Clock = fixedClock{testNow}
	}
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	return New(cfg)
}

// waitSignal returns a hook for Adapter.waitHook and a channel that receives
// one value every time a WaitFor call is about to block.
func waitSignal() (func(), <-chan struct{}) {
	ch := make(chan struct{}, 64)
	return func() { ch <- struct{}{} }, ch
}

// recv fails the test if nothing arrives on ch within a generous bound; the
// bound only guards against hangs, it is never what the test synchronises on.
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a value")
		var zero T
		return zero
	}
}
