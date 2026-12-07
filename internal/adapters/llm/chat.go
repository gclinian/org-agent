package llm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ---- Wire format: request --------------------------------------------------

type chatRequestWire struct {
	Model       string        `json:"model"`
	Messages    []messageWire `json:"messages"`
	Tools       []toolWire    `json:"tools,omitempty"`
	ToolChoice  string        `json:"tool_choice,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	// ReasoningEffort is Config.ReasoningEffort, omitted when empty.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// messageWire always carries "content": a string, or null for an assistant
// turn that only calls tools.
type messageWire struct {
	Role       string         `json:"role"`
	Content    *string        `json:"content"`
	ToolCalls  []toolCallWire `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type toolCallWire struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function functionCallWire `json:"function"`
	// ExtraContent echoes the provider metadata the call came with (see
	// responseToolCallWire), byte for byte.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

type functionCallWire struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolWire struct {
	Type     string          `json:"type"`
	Function functionDefWire `json:"function"`
}

type functionDefWire struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// emptyParameters is sent for a tool that declares no parameters.
var emptyParameters = json.RawMessage(`{"type":"object","properties":{}}`)

// ---- Wire format: response -------------------------------------------------

type chatResponseWire struct {
	Model   string          `json:"model"`
	Choices []choiceWire    `json:"choices"`
	Usage   *usageWire      `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

type choiceWire struct {
	Message      responseMessageWire `json:"message"`
	FinishReason *string             `json:"finish_reason"`
}

type responseMessageWire struct {
	Content   json.RawMessage        `json:"content"`
	ToolCalls []responseToolCallWire `json:"tool_calls"`
}

type responseToolCallWire struct {
	ID       string `json:"id"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
	// ExtraContent is provider-specific metadata attached to the call, such
	// as Gemini's {"google":{"thought_signature":"..."}}. Gemini 3 rejects
	// a replayed call without it (HTTP 400), so it is kept opaque in
	// domain.ToolCall.Extra and sent back unchanged.
	ExtraContent json.RawMessage `json:"extra_content"`
}

type usageWire struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type contentPartWire struct {
	Type string  `json:"type"`
	Text *string `json:"text"`
}

// ---- Chat ------------------------------------------------------------------

// Chat implements ports.LLMProvider. It posts to {BaseURL}/chat/completions
// and normalises the reply so the result honours ports.ChatResponse: the role
// is assistant and every tool call has a unique, non-empty ID and a JSON
// object string as arguments.
func (c *Client) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	wire, err := c.buildChatRequest(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("llm: chat: encode request: %w", err)
	}

	start := time.Now()
	resp, err := c.do(ctx, outbound{
		op:          "chat",
		url:         c.chatURL,
		apiKey:      c.apiKey,
		contentType: "application/json",
		body:        body,
	})
	if err != nil {
		return nil, err
	}
	out, err := parseChatResponse(resp.status, resp.body, wire.Model)
	if err != nil {
		return nil, err
	}
	c.log.DebugContext(ctx, "llm chat completed",
		slog.String("model", out.Model),
		slog.Int("messages", len(wire.Messages)),
		slog.Int("tools", len(wire.Tools)),
		slog.Int("tool_calls", len(out.Message.ToolCalls)),
		slog.String("finish_reason", out.FinishReason),
		slog.Int("prompt_tokens", out.Usage.PromptTokens),
		slog.Int("completion_tokens", out.Usage.CompletionTokens),
		slog.Int("total_tokens", out.Usage.TotalTokens),
		slog.Duration("duration", time.Since(start)))
	return out, nil
}

// buildChatRequest maps a ports.ChatRequest onto the OpenAI wire format.
func (c *Client) buildChatRequest(req ports.ChatRequest) (*chatRequestWire, error) {
	if len(req.Messages) == 0 {
		return nil, errors.New("llm: chat: request has no messages")
	}
	if req.MaxTokens < 0 {
		return nil, fmt.Errorf("llm: chat: MaxTokens must not be negative, got %d", req.MaxTokens)
	}
	wire := &chatRequestWire{
		Model:           c.model,
		Messages:        make([]messageWire, 0, len(req.Messages)),
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: c.effort,
	}
	if req.Model != "" {
		wire.Model = req.Model
	}
	if wire.Temperature == nil {
		wire.Temperature = c.temp
	}

	for i, m := range req.Messages {
		wm, err := toWireMessage(m)
		if err != nil {
			return nil, fmt.Errorf("llm: chat: message %d: %w", i, err)
		}
		wire.Messages = append(wire.Messages, wm)
	}

	if len(req.Tools) > 0 {
		wire.Tools = make([]toolWire, 0, len(req.Tools))
		for i, t := range req.Tools {
			if t.Name == "" {
				return nil, fmt.Errorf("llm: chat: tool %d has no name", i)
			}
			params := t.Parameters
			if len(bytes.TrimSpace(params)) == 0 {
				params = emptyParameters
			} else if !json.Valid(params) {
				return nil, fmt.Errorf("llm: chat: tool %s: parameters are not valid JSON", t.Name)
			}
			wire.Tools = append(wire.Tools, toolWire{
				Type: "function",
				Function: functionDefWire{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
		switch req.ToolChoice {
		case "":
			wire.ToolChoice = string(ports.ToolChoiceAuto)
		case ports.ToolChoiceAuto, ports.ToolChoiceRequired, ports.ToolChoiceNone:
			wire.ToolChoice = string(req.ToolChoice)
		default:
			return nil, fmt.Errorf("llm: chat: unknown tool choice %q", req.ToolChoice)
		}
	}
	return wire, nil
}

// toWireMessage maps one domain turn.
func toWireMessage(m domain.ChatMessage) (messageWire, error) {
	content := m.Content
	wm := messageWire{Role: string(m.Role), Content: &content}
	switch m.Role {
	case domain.ChatRoleSystem, domain.ChatRoleUser:
	case domain.ChatRoleAssistant:
		if len(m.ToolCalls) == 0 {
			break
		}
		wm.ToolCalls = make([]toolCallWire, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || tc.Name == "" {
				return messageWire{}, errors.New("assistant tool call needs an id and a name")
			}
			args := tc.Arguments
			if len(bytes.TrimSpace([]byte(args))) == 0 {
				args = "{}"
			}
			extra, err := extraContent(tc.Extra)
			if err != nil {
				return messageWire{}, fmt.Errorf("tool call %s: %w", tc.ID, err)
			}
			wm.ToolCalls = append(wm.ToolCalls, toolCallWire{
				ID:           tc.ID,
				Type:         "function",
				Function:     functionCallWire{Name: tc.Name, Arguments: args},
				ExtraContent: extra,
			})
		}
		if m.Content == "" {
			wm.Content = nil
		}
	case domain.ChatRoleTool:
		if m.ToolCallID == "" {
			return messageWire{}, errors.New("tool message needs a tool_call_id")
		}
		wm.ToolCallID = m.ToolCallID
	default:
		return messageWire{}, fmt.Errorf("unknown role %q", m.Role)
	}
	return wm, nil
}

// parseChatResponse decodes a 2xx body. requestedModel is reported when the
// provider omits the model.
func parseChatResponse(status int, body []byte, requestedModel string) (*ports.ChatResponse, error) {
	var wire chatResponseWire
	if err := json.Unmarshal(body, &wire); err != nil {
		if _, _, _, ok := parseErrorEnvelope(body); ok {
			return nil, newAPIError(status, body)
		}
		return nil, fmt.Errorf("llm: chat: decode response: %w", err)
	}
	if e := bytes.TrimSpace(wire.Error); len(e) > 0 && string(e) != "null" {
		return nil, newAPIError(status, body)
	}
	if len(wire.Choices) == 0 {
		return nil, fmt.Errorf("llm: chat: response has no choices (HTTP %d)", status)
	}
	choice := wire.Choices[0]

	content, err := normaliseContent(choice.Message.Content)
	if err != nil {
		return nil, fmt.Errorf("llm: chat: %w", err)
	}
	out := &ports.ChatResponse{
		Message: domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: content},
		Model:   wire.Model,
	}
	if out.Model == "" {
		out.Model = requestedModel
	}
	if choice.FinishReason != nil {
		out.FinishReason = *choice.FinishReason
	}
	if u := wire.Usage; u != nil {
		out.Usage = ports.Usage{
			PromptTokens:     u.PromptTokens,
			CompletionTokens: u.CompletionTokens,
			TotalTokens:      u.TotalTokens,
		}
		if out.Usage.TotalTokens == 0 {
			out.Usage.TotalTokens = u.PromptTokens + u.CompletionTokens
		}
	}

	if n := len(choice.Message.ToolCalls); n > 0 {
		seen := make(map[string]bool, n)
		out.Message.ToolCalls = make([]domain.ToolCall, 0, n)
		for _, tc := range choice.Message.ToolCalls {
			id := tc.ID
			for id == "" || seen[id] {
				id = newCallID()
			}
			seen[id] = true
			out.Message.ToolCalls = append(out.Message.ToolCalls, domain.ToolCall{
				ID:        id,
				Name:      tc.Function.Name,
				Arguments: normaliseArguments(tc.Function.Arguments),
				Extra:     keepExtra(tc.ExtraContent),
			})
		}
	}
	return out, nil
}

// keepExtra returns a tool call's provider metadata unchanged, or nil when
// there is none (absent or JSON null).
func keepExtra(raw json.RawMessage) json.RawMessage {
	if t := bytes.TrimSpace(raw); len(t) == 0 || string(t) == "null" {
		return nil
	}
	return raw
}

// extraContent validates stored provider metadata before it is replayed;
// nil means there is none to send.
func extraContent(extra json.RawMessage) (json.RawMessage, error) {
	if t := bytes.TrimSpace(extra); len(t) == 0 || string(t) == "null" {
		return nil, nil
	}
	if !json.Valid(extra) {
		return nil, errors.New("extra provider metadata is not valid JSON")
	}
	return extra, nil
}

// normaliseContent turns a string, null, absent or array-of-parts content
// into plain text. Text parts are concatenated in order; non-text parts are
// ignored.
func normaliseContent(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", fmt.Errorf("decode message content: %w", err)
		}
		return s, nil
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(raw, &parts); err != nil {
			return "", fmt.Errorf("decode message content parts: %w", err)
		}
		var buf bytes.Buffer
		for _, p := range parts {
			text, err := normaliseContent(p)
			if err != nil {
				return "", err
			}
			buf.WriteString(text)
		}
		return buf.String(), nil
	case '{':
		var part contentPartWire
		if err := json.Unmarshal(raw, &part); err != nil {
			return "", fmt.Errorf("decode message content part: %w", err)
		}
		if part.Text != nil && (part.Type == "" || part.Type == "text" || part.Type == "output_text") {
			return *part.Text, nil
		}
		return "", nil
	default:
		return "", fmt.Errorf("unexpected message content %.40q", raw)
	}
}

// normaliseArguments turns tool-call arguments sent as a JSON string or as a
// JSON object into JSON text; empty arguments become "{}".
func normaliseArguments(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "{}"
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if len(bytes.TrimSpace([]byte(s))) == 0 {
				return "{}"
			}
			return s
		}
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		return buf.String()
	}
	return string(raw)
}

// newCallID returns a random tool-call ID such as call_1f3a….
func newCallID() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error.
	return "call_" + hex.EncodeToString(b[:])
}
