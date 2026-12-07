package mockllm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ErrScriptExhausted is returned by Scripted.Chat when every step has run.
var ErrScriptExhausted = errors.New("mockllm: script exhausted")

// ErrNoTranscript is returned by Scripted.Transcribe when no transcript was
// configured with SetTranscript.
var ErrNoTranscript = errors.New("mockllm: no transcript configured")

// Step produces the response to one Chat call. It receives a private copy
// of the request.
type Step func(req ports.ChatRequest) (*ports.ChatResponse, error)

// Scripted is a ports.LLMProvider that replays canned steps in order and
// records every request it receives. It is safe for concurrent use; with
// concurrent callers, steps are handed out in the order the calls arrive.
type Scripted struct {
	mu         sync.Mutex
	steps      []Step
	requests   []ports.ChatRequest
	transcript string
	hasText    bool
}

var _ ports.LLMProvider = (*Scripted)(nil)

// NewScripted returns a Scripted that will answer len(steps) Chat calls.
func NewScripted(steps ...Step) *Scripted {
	return &Scripted{steps: slices.Clone(steps)}
}

// Chat records a deep copy of req, then pops and runs the next step. It
// returns an error wrapping ErrScriptExhausted when no step is left; the
// request is still recorded so tests can see the unexpected call.
func (s *Scripted) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("mockllm: chat: %w", err)
	}
	s.mu.Lock()
	s.requests = append(s.requests, cloneRequest(req))
	call := len(s.requests)
	if len(s.steps) == 0 {
		s.mu.Unlock()
		return nil, fmt.Errorf("chat call #%d: %w", call, ErrScriptExhausted)
	}
	step := s.steps[0]
	s.steps[0] = nil
	s.steps = s.steps[1:]
	s.mu.Unlock()

	if step == nil {
		return nil, fmt.Errorf("mockllm: chat call #%d: nil step", call)
	}
	resp, err := step(cloneRequest(req))
	if err != nil {
		return nil, fmt.Errorf("mockllm: chat call #%d: %w", call, err)
	}
	return resp, nil
}

// Transcribe returns the transcript set with SetTranscript, or an error
// wrapping ErrNoTranscript.
func (s *Scripted) Transcribe(ctx context.Context, _ ports.TranscribeRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("mockllm: transcribe: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasText {
		return "", ErrNoTranscript
	}
	return s.transcript, nil
}

// SetTranscript sets the text Transcribe returns.
func (s *Scripted) SetTranscript(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transcript, s.hasText = text, true
}

// Requests returns deep copies of every request received so far, in order.
func (s *Scripted) Requests() []ports.ChatRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ports.ChatRequest, len(s.requests))
	for i, r := range s.requests {
		out[i] = cloneRequest(r)
	}
	return out
}

// Remaining returns the number of steps not yet run.
func (s *Scripted) Remaining() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.steps)
}

// Reply is a Step answering with plain assistant text.
func Reply(text string) Step {
	return func(ports.ChatRequest) (*ports.ChatResponse, error) {
		return &ports.ChatResponse{
			Message:      domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: text},
			FinishReason: finishStop,
			Model:        ScriptedModel,
		}, nil
	}
}

// CallTools is a Step answering with an assistant turn requesting calls.
func CallTools(calls ...domain.ToolCall) Step {
	calls = slices.Clone(calls)
	return func(ports.ChatRequest) (*ports.ChatResponse, error) {
		return &ports.ChatResponse{
			Message: domain.ChatMessage{
				Role:      domain.ChatRoleAssistant,
				ToolCalls: slices.Clone(calls),
			},
			FinishReason: finishToolCalls,
			Model:        ScriptedModel,
		}, nil
	}
}

// Fail is a Step that returns err.
func Fail(err error) Step {
	return func(ports.ChatRequest) (*ports.ChatResponse, error) {
		return nil, err
	}
}

// ScriptedModel is the model name Scripted responses report.
const ScriptedModel = "mock-scripted"

// ToolCall builds a domain.ToolCall with args encoded as JSON and a fresh
// unique ID. It panics when args cannot be encoded, which is a bug in the
// test that calls it.
func ToolCall(name string, args any) domain.ToolCall {
	raw, err := marshalArgs(args)
	if err != nil {
		panic(fmt.Sprintf("mockllm.ToolCall(%q): encode arguments: %v", name, err))
	}
	return domain.ToolCall{
		ID:        "call_" + strings.ReplaceAll(domain.NewID(), "-", "")[:24],
		Name:      name,
		Arguments: raw,
	}
}

// cloneRequest deep-copies a ChatRequest so callers cannot mutate records.
func cloneRequest(r ports.ChatRequest) ports.ChatRequest {
	out := r
	if r.Messages != nil {
		out.Messages = make([]domain.ChatMessage, len(r.Messages))
		for i, m := range r.Messages {
			m.ToolCalls = slices.Clone(m.ToolCalls)
			for j := range m.ToolCalls {
				if m.ToolCalls[j].Extra != nil {
					m.ToolCalls[j].Extra = slices.Clone(m.ToolCalls[j].Extra)
				}
			}
			out.Messages[i] = m
		}
	}
	if r.Tools != nil {
		out.Tools = make([]ports.ToolSpec, len(r.Tools))
		for i, t := range r.Tools {
			t.Parameters = json.RawMessage(slices.Clone([]byte(t.Parameters)))
			out.Tools[i] = t
		}
	}
	if r.Temperature != nil {
		t := *r.Temperature
		out.Temperature = &t
	}
	return out
}
