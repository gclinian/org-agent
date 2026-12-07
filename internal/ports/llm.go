package ports

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/gclinian/org-agent/internal/domain"
)

// ToolSpec describes a callable function to a model.
type ToolSpec struct {
	Name        string
	Description string
	// Parameters is a JSON Schema object describing the arguments. Keep it
	// to the portable subset every OpenAI-compatible backend accepts:
	// type, properties, required, description, enum, items.
	Parameters json.RawMessage
	// Mutating marks tools with side effects. Employee agents are never
	// handed mutating tools while drafting; see domain.PlannedAction.
	Mutating bool
}

// ToolChoice controls whether the model may, must or must not call a tool.
type ToolChoice string

const (
	ToolChoiceAuto     ToolChoice = "auto"
	ToolChoiceRequired ToolChoice = "required"
	ToolChoiceNone     ToolChoice = "none"
)

// ChatRequest is one chat-completion call.
type ChatRequest struct {
	Messages []domain.ChatMessage
	Tools    []ToolSpec
	// ToolChoice defaults to ToolChoiceAuto when Tools is non-empty.
	ToolChoice ToolChoice
	// Temperature is the sampling temperature; nil uses the provider default.
	Temperature *float64
	// MaxTokens caps the completion; 0 uses the provider default.
	MaxTokens int
	// Model overrides the provider's configured model when non-empty.
	Model string
}

// Usage is the token accounting of one call, when the provider reports it.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// ChatResponse is the model's reply. Message.Role is always assistant;
// Message.ToolCalls is non-empty when the model wants tools run, and every
// ToolCall has a non-empty ID (providers that omit IDs get generated ones).
type ChatResponse struct {
	Message      domain.ChatMessage
	FinishReason string
	Model        string
	Usage        Usage
}

// TranscribeRequest is one speech-to-text call.
type TranscribeRequest struct {
	Audio io.Reader
	// Filename tells the provider the container format, e.g. "voice.m4a".
	Filename    string
	ContentType string
	// Language is an ISO-639-1 hint such as "zh"; empty lets the model detect.
	Language string
	// Prompt optionally biases vocabulary and script (e.g. Traditional Chinese).
	Prompt string
}

// ErrTranscriptionUnavailable is returned (wrapped) by a Transcriber that
// cannot transcribe at all as it is configured: no speech-to-text model, or a
// provider that offers no transcription. Retrying does not help, so channel
// adapters tell the user that voice is not available instead of asking them
// to try again.
var ErrTranscriptionUnavailable = errors.New("speech-to-text is not available")

// Transcriber turns speech into text. Channel adapters depend on this narrow
// interface rather than on the whole LLMProvider.
type Transcriber interface {
	Transcribe(ctx context.Context, req TranscribeRequest) (string, error)
}

// LLMProvider is a chat model with function calling plus speech-to-text.
// The shipped implementation speaks the OpenAI-compatible HTTP API, so
// OpenAI, Gemini and LiteLLM are a configuration change.
type LLMProvider interface {
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
	Transcriber
}
