package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// geminiSignature is the provider metadata a Gemini 3 model attaches to a
// tool call in the OpenAI-compatible API.
const geminiSignature = `{"google":{"thought_signature":"CvcQAdHtim/pKv/c+SIG=="}}`

// newSignatureServer fakes Gemini 3's thought-signature validation: the
// first request is answered with a signed tool call; any later request
// must replay that call with the identical extra_content, or it gets the
// HTTP 400 Gemini sends for a missing signature.
func newSignatureServer(t *testing.T) *scriptedServer {
	t.Helper()
	first := respondJSON(200, `{"model":"gemini-3-flash-preview","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
		{"extra_content":`+geminiSignature+`,"function":{"arguments":"{\"customer_name\":\"大安科技\"}","name":"crm_search_quotes"},"id":"fc-1","type":"function"}]}}]}`)
	var srv *scriptedServer
	validate := func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role      string `json:"role"`
				ToolCalls []struct {
					ID           string          `json:"id"`
					ExtraContent json.RawMessage `json:"extra_content"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		// scriptedServer has consumed r.Body; read the recorded copy.
		body := srv.request(t, int(srv.hits.Load())-1).Body
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("fake Gemini: bad request body: %v", err)
		}
		for _, m := range req.Messages {
			for _, tc := range m.ToolCalls {
				var got, want bytes.Buffer
				_ = json.Compact(&got, tc.ExtraContent)
				_ = json.Compact(&want, []byte(geminiSignature))
				if tc.ID == "fc-1" && got.String() != want.String() {
					respondJSON(400, `[{"error":{"code":400,"message":"Function call is missing a thought_signature in functionCall parts.","status":"INVALID_ARGUMENT"}}]`)(w, r)
					return
				}
			}
		}
		respondJSON(200, okChatBody)(w, r)
	}
	srv = newScriptedServer(t, first, validate)
	return srv
}

func TestChatReplaysThoughtSignature(t *testing.T) {
	srv := newSignatureServer(t)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	transcript := []domain.ChatMessage{
		{Role: domain.ChatRoleSystem, Content: "你是助理。"},
		{Role: domain.ChatRoleUser, Content: "查大安科技的報價"},
	}

	step1, err := c.Chat(context.Background(), ports.ChatRequest{Messages: transcript, Tools: []ports.ToolSpec{{Name: "crm_search_quotes"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(step1.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", step1.Message.ToolCalls)
	}
	assertJSONEqual(t, step1.Message.ToolCalls[0].Extra, geminiSignature)

	// The transcript is persisted with the task and may be replayed by
	// another replica: round-trip it through JSON like the repository does.
	transcript = append(transcript, step1.Message, domain.ChatMessage{
		Role: domain.ChatRoleTool, ToolCallID: "fc-1", Name: "crm_search_quotes", Content: `{"count":0}`,
	})
	stored, err := json.Marshal(transcript)
	if err != nil {
		t.Fatal(err)
	}
	var restored []domain.ChatMessage
	if err := json.Unmarshal(stored, &restored); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Chat(context.Background(), ports.ChatRequest{Messages: restored, Tools: []ports.ToolSpec{{Name: "crm_search_quotes"}}}); err != nil {
		t.Fatalf("replay without the signature: %v", err)
	}
	if n := srv.hits.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2", n)
	}
}

// TestChatSignatureServerRejectsMissingSignature proves the fake really
// enforces the signature, so the test above cannot pass vacuously.
func TestChatSignatureServerRejectsMissingSignature(t *testing.T) {
	srv := newSignatureServer(t)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	req := ports.ChatRequest{Messages: []domain.ChatMessage{{Role: domain.ChatRoleUser, Content: "hi"}}}
	if _, err := c.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages,
		domain.ChatMessage{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{{ID: "fc-1", Name: "crm_search_quotes", Arguments: "{}"}}},
		domain.ChatMessage{Role: domain.ChatRoleTool, ToolCallID: "fc-1", Content: "{}"},
	)
	_, err := c.Chat(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "thought_signature") {
		t.Fatalf("err = %v, want the missing-signature 400", err)
	}
}

func TestChatExtraContentEncoding(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, okChatBody))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	msgs := []domain.ChatMessage{
		{Role: domain.ChatRoleUser, Content: "hi"},
		{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{
			{ID: "a", Name: "f", Arguments: "{}", Extra: json.RawMessage(geminiSignature)},
			{ID: "b", Name: "g", Arguments: "{}"},                                   // parallel call: no signature
			{ID: "c", Name: "h", Arguments: "{}", Extra: json.RawMessage(" null ")}, // explicit null is none
		}},
		{Role: domain.ChatRoleTool, ToolCallID: "a", Content: "{}"},
		{Role: domain.ChatRoleTool, ToolCallID: "b", Content: "{}"},
		{Role: domain.ChatRoleTool, ToolCallID: "c", Content: "{}"},
	}
	if _, err := c.Chat(context.Background(), ports.ChatRequest{Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, srv.request(t, 0).Body, `{"model":"test-model","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"a","type":"function","function":{"name":"f","arguments":"{}"},"extra_content":`+geminiSignature+`},
			{"id":"b","type":"function","function":{"name":"g","arguments":"{}"}},
			{"id":"c","type":"function","function":{"name":"h","arguments":"{}"}}]},
		{"role":"tool","content":"{}","tool_call_id":"a"},
		{"role":"tool","content":"{}","tool_call_id":"b"},
		{"role":"tool","content":"{}","tool_call_id":"c"}]}`)

	// Corrupt stored metadata is a request error, not a silent drop.
	msgs[1].ToolCalls[0].Extra = json.RawMessage(`{"google":`)
	if _, err := c.Chat(context.Background(), ports.ChatRequest{Messages: msgs}); err == nil {
		t.Fatal("expected an error for invalid extra metadata")
	}
	if n := srv.hits.Load(); n != 1 {
		t.Fatalf("invalid request reached the server (%d hits)", n)
	}
}

func TestChatResponseWithoutExtraContent(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"choices":[{"message":{"tool_calls":[
		{"id":"x","function":{"name":"f","arguments":"{}"},"extra_content":null},
		{"id":"y","function":{"name":"g","arguments":"{}"}}]}}]}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	resp, err := c.Chat(context.Background(), sampleRequest())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range resp.Message.ToolCalls {
		if tc.Extra != nil {
			t.Errorf("call %s: Extra = %s, want nil", tc.ID, tc.Extra)
		}
	}
}
