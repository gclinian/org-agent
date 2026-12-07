package mockllm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// DemoTranscript is the boss's request of the product demo. Tests that
// simulate a voice message pass it to WithTranscript; Brain never returns it
// on its own.
const DemoTranscript = "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。"

// BrainModel is the model name Brain reports in every response.
const BrainModel = "mock-brain"

// Finish reasons Brain and the Scripted helpers report.
const (
	finishStop      = "stop"
	finishToolCalls = "tool_calls"
)

// Option configures a Brain.
type Option func(*Brain)

// WithTranscript sets the text Transcribe returns for every audio clip.
// Without it (or with an empty text) Transcribe reports that speech-to-text
// is unavailable, because an offline fake cannot hear what was said.
func WithTranscript(text string) Option {
	return func(b *Brain) { b.transcript = text }
}

// WithLogger sets the logger; nil means slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(b *Brain) {
		if l != nil {
			b.log = l
		}
	}
}

// Brain is a deterministic, rule-based stand-in for a chat model. It keeps
// no state between calls: every decision is derived from the ChatRequest.
//
// It picks its role from the offered tools: with ports.FuncDispatchTask it
// acts as the supervisor model, with ports.FuncSubmitDraft as an employee
// model, and otherwise it answers with a short plain reply. "Now" is read
// from the <current_time> block of the system prompt. Brain is safe for
// concurrent use.
type Brain struct {
	transcript string
	log        *slog.Logger
}

var _ ports.LLMProvider = (*Brain)(nil)

// NewBrain returns a Brain configured by opts.
func NewBrain(opts ...Option) *Brain {
	b := &Brain{log: slog.Default()}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Transcribe implements ports.Transcriber. It returns the transcript set
// with WithTranscript without reading the audio. Without one it returns an
// error wrapping ports.ErrTranscriptionUnavailable, so a voice message in
// mock mode is answered with "voice is not available" instead of being
// replaced by made-up words.
func (b *Brain) Transcribe(ctx context.Context, _ ports.TranscribeRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("mockllm: transcribe: %w", err)
	}
	if b.transcript == "" {
		return "", fmt.Errorf("mockllm: the offline mock model cannot transcribe audio: %w", ports.ErrTranscriptionUnavailable)
	}
	return b.transcript, nil
}

// Chat implements ports.LLMProvider.
func (b *Brain) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("mockllm: chat: %w", err)
	}
	system := systemPrompt(req.Messages)
	now := b.now(system)

	var (
		msg  domain.ChatMessage
		mode string
		err  error
	)
	switch {
	case offersTool(req.Tools, ports.FuncDispatchTask):
		mode = "supervisor"
		msg, err = b.supervise(req, system)
	case offersTool(req.Tools, ports.FuncSubmitDraft):
		mode = "employee"
		msg, err = b.employ(req, system, now)
	default:
		mode = "plain"
		msg = assistantText(plainReply(req.Messages))
	}
	if err != nil {
		return nil, fmt.Errorf("mockllm: %s mode: %w", mode, err)
	}

	finish := finishStop
	if len(msg.ToolCalls) > 0 {
		finish = finishToolCalls
	}
	names := make([]string, 0, len(msg.ToolCalls))
	for _, c := range msg.ToolCalls {
		names = append(names, c.Name)
	}
	b.log.DebugContext(ctx, "mockllm brain reply",
		slog.String("mode", mode),
		slog.Int("messages", len(req.Messages)),
		slog.Any("tool_calls", names),
	)
	return &ports.ChatResponse{Message: msg, FinishReason: finish, Model: BrainModel}, nil
}

// now reads <current_time> from the system prompt, falling back to the
// wall clock when it is missing or malformed.
func (b *Brain) now(system string) time.Time {
	if raw, ok := ports.ExtractTag(system, ports.TagCurrentTime); ok {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t
		}
		b.log.Warn("mockllm: malformed current_time in system prompt, using wall clock")
	}
	return time.Now()
}

// systemPrompt concatenates every system message.
func systemPrompt(msgs []domain.ChatMessage) string {
	var parts []string
	for _, m := range msgs {
		if m.Role == domain.ChatRoleSystem {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n")
}

// offersTool reports whether name is among the offered tools.
func offersTool(tools []ports.ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// lastUserIndex returns the index of the last user message, or -1.
func lastUserIndex(msgs []domain.ChatMessage) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == domain.ChatRoleUser {
			return i
		}
	}
	return -1
}

// firstUserIndex returns the index of the first user message, or -1.
func firstUserIndex(msgs []domain.ChatMessage) int {
	for i, m := range msgs {
		if m.Role == domain.ChatRoleUser {
			return i
		}
	}
	return -1
}

// plainReply answers a request without tools with a short digest of the
// last user message.
func plainReply(msgs []domain.ChatMessage) string {
	i := lastUserIndex(msgs)
	if i < 0 {
		return "好的，請問有什麼需要協助的嗎？"
	}
	text := collapseSpace(msgs[i].Content)
	if text == "" {
		return "好的，請問有什麼需要協助的嗎？"
	}
	return "重點摘要：" + truncateRunes(text, 80)
}

func assistantText(text string) domain.ChatMessage {
	return domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: text}
}

// callBuilder collects tool calls with deterministic, unique IDs.
type callBuilder struct {
	calls []domain.ToolCall
}

func (cb *callBuilder) add(name string, args any) error {
	raw, err := marshalArgs(args)
	if err != nil {
		return fmt.Errorf("encode %s arguments: %w", name, err)
	}
	cb.calls = append(cb.calls, domain.ToolCall{
		ID:        fmt.Sprintf("call_mock_%d", len(cb.calls)+1),
		Name:      name,
		Arguments: raw,
	})
	return nil
}

func (cb *callBuilder) message() domain.ChatMessage {
	return domain.ChatMessage{Role: domain.ChatRoleAssistant, ToolCalls: cb.calls}
}

// marshalArgs encodes v as compact JSON without HTML escaping, so Chinese
// text and symbols stay readable in transcripts.
func marshalArgs(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}
