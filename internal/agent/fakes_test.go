package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// taipei is a fixed +08:00 zone so tests never depend on the host's tzdata.
var taipei = time.FixedZone("Asia/Taipei", 8*3600)

// testNow is Tuesday 2026-12-08 10:00 in Taipei.
var testNow = time.Date(2026, 12, 8, 10, 0, 0, 0, taipei)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// step is one scripted model turn.
type step func(req ports.ChatRequest) (*ports.ChatResponse, error)

// fakeLLM replays a script of turns and records every request it receives.
type fakeLLM struct {
	mu       sync.Mutex
	script   []step
	requests []ports.ChatRequest
}

func newFakeLLM(script ...step) *fakeLLM { return &fakeLLM{script: script} }

func (f *fakeLLM) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req.Messages = slices.Clone(req.Messages)
	req.Tools = slices.Clone(req.Tools)
	f.requests = append(f.requests, req)
	n := len(f.requests) - 1
	if n >= len(f.script) {
		return nil, fmt.Errorf("fakeLLM: unexpected call #%d", n+1)
	}
	return f.script[n](req)
}

func (f *fakeLLM) Transcribe(context.Context, ports.TranscribeRequest) (string, error) {
	return "", errors.New("fakeLLM: transcribe not supported")
}

func (f *fakeLLM) calls() []ports.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// reply is a turn with text content only.
func reply(text string) step {
	return func(ports.ChatRequest) (*ports.ChatResponse, error) {
		return &ports.ChatResponse{Message: domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: text}}, nil
	}
}

// toolCalls is a turn requesting the given calls.
func toolCalls(calls ...domain.ToolCall) step {
	return func(ports.ChatRequest) (*ports.ChatResponse, error) {
		return &ports.ChatResponse{Message: domain.ChatMessage{Role: domain.ChatRoleAssistant, ToolCalls: calls}}, nil
	}
}

func failWith(err error) step {
	return func(ports.ChatRequest) (*ports.ChatResponse, error) { return nil, err }
}

func call(id, name string, args any) domain.ToolCall {
	var s string
	switch a := args.(type) {
	case string:
		s = a
	default:
		b, err := json.Marshal(a)
		if err != nil {
			panic(err)
		}
		s = string(b)
	}
	return domain.ToolCall{ID: id, Name: name, Arguments: s}
}

// fakeTool is a registered tool with a scripted handler.
type fakeTool struct {
	spec ports.ToolSpec
	run  func(in ports.ToolInput) (ports.ToolResult, error)
}

func (t fakeTool) Spec() ports.ToolSpec { return t.spec }

func (t fakeTool) Execute(_ context.Context, in ports.ToolInput) (ports.ToolResult, error) {
	return t.run(in)
}

// executed is one recorded registry execution.
type executed struct {
	Name  string
	Input ports.ToolInput
}

// fakeRegistry is an in-memory ports.ToolRegistry that records executions.
type fakeRegistry struct {
	mu    sync.Mutex
	tools map[string]ports.Tool
	log   []executed
}

func newFakeRegistry(tools ...ports.Tool) *fakeRegistry {
	r := &fakeRegistry{tools: map[string]ports.Tool{}}
	if err := r.Register(tools...); err != nil {
		panic(err)
	}
	return r
}

func (r *fakeRegistry) Register(tools ...ports.Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range tools {
		name := t.Spec().Name
		if _, dup := r.tools[name]; dup {
			return fmt.Errorf("duplicate tool %s", name)
		}
		r.tools[name] = t
	}
	return nil
}

func (r *fakeRegistry) Get(name string) (ports.Tool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tools[name]
	return t, ok
}

func (r *fakeRegistry) Specs(includeMutating bool) []ports.ToolSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.ToolSpec
	for _, t := range r.tools {
		if s := t.Spec(); includeMutating || !s.Mutating {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r *fakeRegistry) Execute(ctx context.Context, name string, in ports.ToolInput) (ports.ToolResult, error) {
	r.mu.Lock()
	t, ok := r.tools[name]
	r.log = append(r.log, executed{Name: name, Input: in})
	r.mu.Unlock()
	if !ok {
		return ports.ToolResult{}, ports.ErrToolNotFound
	}
	return t.Execute(ctx, in)
}

func (r *fakeRegistry) executions() []executed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log)
}

// assertWellFormed checks that every assistant tool call is answered by
// exactly one following tool message, in order, before the next turn.
func assertWellFormed(t *testing.T, msgs []domain.ChatMessage) {
	t.Helper()
	if len(msgs) == 0 || msgs[0].Role != domain.ChatRoleSystem {
		t.Fatalf("transcript must start with a system message")
	}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == domain.ChatRoleTool {
			t.Fatalf("message %d: orphan tool message %+v", i, m)
		}
		if m.Role != domain.ChatRoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		for j, c := range m.ToolCalls {
			k := i + 1 + j
			if k >= len(msgs) {
				t.Fatalf("tool call %s unanswered", c.ID)
			}
			r := msgs[k]
			if r.Role != domain.ChatRoleTool || r.ToolCallID != c.ID || r.Name != c.Name {
				t.Fatalf("message %d answers %q/%q, want %q/%q", k, r.ToolCallID, r.Name, c.ID, c.Name)
			}
		}
		i += len(m.ToolCalls)
	}
}
