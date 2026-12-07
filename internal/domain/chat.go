package domain

import "encoding/json"

// ChatRole is the speaker of one turn in an agent's LLM conversation.
type ChatRole string

const (
	ChatRoleSystem    ChatRole = "system"
	ChatRoleUser      ChatRole = "user"
	ChatRoleAssistant ChatRole = "assistant"
	ChatRoleTool      ChatRole = "tool"
)

// ToolCall is the model asking for a tool to be run. Arguments is the raw
// JSON object text exactly as the model produced it.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	// Extra is provider-specific metadata that came with the call and must be
	// sent back unchanged whenever the call is replayed to the model (Gemini's
	// thought signatures, for example). The core never looks inside it; it is
	// stored with the transcript so a redraft on another replica still has it.
	Extra json.RawMessage `json:"extra,omitempty"`
}

// ChatMessage is one turn of an agent conversation. A task's transcript is a
// []ChatMessage persisted with the task, which is what lets any replica pick
// a task up and continue it.
type ChatMessage struct {
	Role    ChatRole `json:"role"`
	Content string   `json:"content,omitempty"`
	// ToolCalls is set on assistant turns that request tool execution.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID and Name are set on tool turns: the result of one ToolCall.
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
}
