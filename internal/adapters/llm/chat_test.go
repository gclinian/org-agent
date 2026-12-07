package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func TestNewValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"valid", Config{BaseURL: "https://api.openai.com/v1", Model: "m"}, true},
		{"trailing slash", Config{BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai/", Model: "m"}, true},
		{"missing base", Config{Model: "m"}, false},
		{"missing model", Config{BaseURL: "https://x.example/v1"}, false},
		{"relative url", Config{BaseURL: "/v1", Model: "m"}, false},
		{"bad scheme", Config{BaseURL: "ftp://x.example/v1", Model: "m"}, false},
		{"unparsable", Config{BaseURL: "http://[::1", Model: "m"}, false},
		{"query", Config{BaseURL: "https://x.example/v1?a=b", Model: "m"}, false},
		{"bad stt url", Config{BaseURL: "https://x.example/v1", Model: "m", STTBaseURL: "nope"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if (err == nil) != tc.ok {
				t.Fatalf("New() error = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestNewDefaults(t *testing.T) {
	c, err := New(Config{BaseURL: "https://x.example/v1/", Model: "m", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if c.timeout != DefaultTimeout || c.maxRetries != DefaultMaxRetries {
		t.Fatalf("timeout=%v retries=%d", c.timeout, c.maxRetries)
	}
	if c.chatURL != "https://x.example/v1/chat/completions" || c.sttURL != "https://x.example/v1/audio/transcriptions" {
		t.Fatalf("urls: %s %s", c.chatURL, c.sttURL)
	}
	if c.sttAPIKey != "k" {
		t.Fatalf("stt key should default to api key")
	}
	c, err = New(Config{BaseURL: "https://x.example/v1", Model: "m", MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	if c.maxRetries != 0 {
		t.Fatalf("negative MaxRetries should disable retries, got %d", c.maxRetries)
	}
}

func sampleRequest() ports.ChatRequest {
	return ports.ChatRequest{
		Messages: []domain.ChatMessage{
			{Role: domain.ChatRoleSystem, Content: "你是助理。"},
			{Role: domain.ChatRoleUser, Content: "查一下大安科技上季的報價"},
			{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{
				{ID: "call_1", Name: "crm_search_quotes", Arguments: `{"customer_name":"大安科技"}`},
				{ID: "call_2", Name: "calendar_find_free_slots", Arguments: ""},
			}},
			{Role: domain.ChatRoleTool, ToolCallID: "call_1", Name: "crm_search_quotes", Content: `{"count":2}`},
			{Role: domain.ChatRoleTool, ToolCallID: "call_2", Name: "calendar_find_free_slots", Content: ""},
			{Role: domain.ChatRoleAssistant, Content: "找到兩筆。", ToolCalls: []domain.ToolCall{
				{ID: "call_3", Name: "submit_draft", Arguments: `{}`},
			}},
		},
		Tools: []ports.ToolSpec{
			{Name: "crm_search_quotes", Description: "搜尋報價", Parameters: json.RawMessage(`{"type":"object","properties":{"customer_name":{"type":"string"}},"required":["customer_name"]}`)},
			{Name: "no_params", Description: "無參數"},
		},
		ToolChoice: ports.ToolChoiceRequired,
		MaxTokens:  256,
	}
}

const sampleRequestJSON = `{
 "model": "test-model",
 "messages": [
  {"role":"system","content":"你是助理。"},
  {"role":"user","content":"查一下大安科技上季的報價"},
  {"role":"assistant","content":null,"tool_calls":[
    {"id":"call_1","type":"function","function":{"name":"crm_search_quotes","arguments":"{\"customer_name\":\"大安科技\"}"}},
    {"id":"call_2","type":"function","function":{"name":"calendar_find_free_slots","arguments":"{}"}}
  ]},
  {"role":"tool","tool_call_id":"call_1","content":"{\"count\":2}"},
  {"role":"tool","tool_call_id":"call_2","content":""},
  {"role":"assistant","content":"找到兩筆。","tool_calls":[
    {"id":"call_3","type":"function","function":{"name":"submit_draft","arguments":"{}"}}
  ]}
 ],
 "tools": [
  {"type":"function","function":{"name":"crm_search_quotes","description":"搜尋報價","parameters":{"type":"object","properties":{"customer_name":{"type":"string"}},"required":["customer_name"]}}},
  {"type":"function","function":{"name":"no_params","description":"無參數","parameters":{"type":"object","properties":{}}}}
 ],
 "tool_choice": "required",
 "max_tokens": 256
}`

func TestChatRequestEncoding(t *testing.T) {
	for _, suffix := range []string{"/v1", "/v1/", "/v1//"} {
		t.Run(suffix, func(t *testing.T) {
			srv := newScriptedServer(t, respondJSON(200, okChatBody))
			c, _ := newTestClient(t, Config{BaseURL: srv.URL + suffix, APIKey: "sk-secret"})

			resp, err := c.Chat(context.Background(), sampleRequest())
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			got := srv.request(t, 0)
			if got.Method != http.MethodPost || got.Path != "/v1/chat/completions" {
				t.Fatalf("got %s %s", got.Method, got.Path)
			}
			if h := got.Header.Get("Authorization"); h != "Bearer sk-secret" {
				t.Fatalf("Authorization = %q", h)
			}
			if h := got.Header.Get("Content-Type"); h != "application/json" {
				t.Fatalf("Content-Type = %q", h)
			}
			assertJSONEqual(t, got.Body, sampleRequestJSON)

			want := ports.ChatResponse{
				Message:      domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: "好的"},
				FinishReason: "stop",
				Model:        "served-model",
				Usage:        ports.Usage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12},
			}
			if resp.Message.Role != want.Message.Role || resp.Message.Content != want.Message.Content ||
				resp.FinishReason != want.FinishReason || resp.Model != want.Model || resp.Usage != want.Usage ||
				len(resp.Message.ToolCalls) != 0 {
				t.Fatalf("response = %+v", resp)
			}
		})
	}
}

func TestChatMinimalRequest(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, okChatBody))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	_, err := c.Chat(context.Background(), ports.ChatRequest{
		Model:    "override-model",
		Messages: []domain.ChatMessage{{Role: domain.ChatRoleUser, Content: ""}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := srv.request(t, 0)
	if h := got.Header.Get("Authorization"); h != "" {
		t.Fatalf("Authorization must be absent without a key, got %q", h)
	}
	// No tools: neither tools nor tool_choice; empty user content is "".
	assertJSONEqual(t, got.Body, `{"model":"override-model","messages":[{"role":"user","content":""}]}`)
}

func TestChatDefaultToolChoiceIsAuto(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, okChatBody))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	_, err := c.Chat(context.Background(), ports.ChatRequest{
		Messages: []domain.ChatMessage{{Role: domain.ChatRoleUser, Content: "hi"}},
		Tools:    []ports.ToolSpec{{Name: "t", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(srv.request(t, 0).Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["tool_choice"] != "auto" {
		t.Fatalf("tool_choice = %v", body["tool_choice"])
	}
}

func TestChatTemperature(t *testing.T) {
	cases := []struct {
		name    string
		def     *float64
		req     *float64
		want    any // nil means absent
		present bool
	}{
		{"default applied", ptr(0.3), nil, 0.3, true},
		{"request overrides", ptr(0.3), ptr(0.9), 0.9, true},
		{"explicit zero overrides", ptr(0.3), ptr(0.0), 0.0, true},
		{"omitted", nil, nil, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScriptedServer(t, respondJSON(200, okChatBody))
			c, _ := newTestClient(t, Config{BaseURL: srv.URL, DefaultTemperature: tc.def})
			_, err := c.Chat(context.Background(), ports.ChatRequest{
				Messages:    []domain.ChatMessage{{Role: domain.ChatRoleUser, Content: "hi"}},
				Temperature: tc.req,
			})
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			if err := json.Unmarshal(srv.request(t, 0).Body, &body); err != nil {
				t.Fatal(err)
			}
			got, ok := body["temperature"]
			if ok != tc.present || (ok && got != tc.want) {
				t.Fatalf("temperature = %v (present %v), want %v (present %v)", got, ok, tc.want, tc.present)
			}
			if _, ok := body["max_tokens"]; ok {
				t.Fatal("max_tokens must be omitted when 0")
			}
		})
	}
}

func TestChatResponseWithToolCalls(t *testing.T) {
	body := `{"model":"gpt-x","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[
		{"id":"call_abc","type":"function","function":{"name":"crm_search_quotes","arguments":"{\"customer_name\":\"大安\"}"}},
		{"id":"call_def","type":"function","function":{"name":"calendar_find_free_slots","arguments":"{\"date_from\":\"2026-12-16\"}"}}
	]},"finish_reason":"tool_calls"}]}`
	srv := newScriptedServer(t, respondJSON(200, body))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	resp, err := c.Chat(context.Background(), sampleRequest())
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.ToolCall{
		{ID: "call_abc", Name: "crm_search_quotes", Arguments: `{"customer_name":"大安"}`},
		{ID: "call_def", Name: "calendar_find_free_slots", Arguments: `{"date_from":"2026-12-16"}`},
	}
	if len(resp.Message.ToolCalls) != len(want) {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	for i := range want {
		if !reflect.DeepEqual(resp.Message.ToolCalls[i], want[i]) {
			t.Fatalf("tool call %d = %+v, want %+v", i, resp.Message.ToolCalls[i], want[i])
		}
	}
	if resp.Message.Role != domain.ChatRoleAssistant || resp.Message.Content != "" || resp.FinishReason != "tool_calls" {
		t.Fatalf("response = %+v", resp)
	}
	if resp.Usage != (ports.Usage{}) {
		t.Fatalf("usage should be zero when absent: %+v", resp.Usage)
	}
}

func TestChatResponseNormalisation(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		content string
		args    []string // expected arguments, in order
		model   string
		finish  string
		usage   ports.Usage
	}{
		{
			name:    "content null",
			body:    `{"choices":[{"message":{"role":"assistant","content":null}}]}`,
			content: "", model: "test-model",
		},
		{
			name:    "content absent",
			body:    `{"choices":[{"message":{"role":"assistant"}}]}`,
			content: "", model: "test-model",
		},
		{
			name:    "content parts",
			body:    `{"model":"gemini","choices":[{"message":{"content":[{"type":"text","text":"第一段"},{"type":"image_url","image_url":{"url":"x"}},{"type":"text","text":"第二段"}]},"finish_reason":"stop"}]}`,
			content: "第一段第二段", model: "gemini", finish: "stop",
		},
		{
			name:  "object and empty arguments",
			body:  `{"choices":[{"message":{"content":"","tool_calls":[{"id":"a","function":{"name":"f","arguments":{"x": 1, "y":"二"}}},{"id":"b","function":{"name":"g","arguments":""}},{"id":"c","function":{"name":"h"}},{"id":"d","function":{"name":"i","arguments":"  "}}]}}]}`,
			args:  []string{`{"x":1,"y":"二"}`, "{}", "{}", "{}"},
			model: "test-model",
		},
		{
			name:    "usage without total",
			body:    `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`,
			content: "ok", model: "test-model",
			usage: ports.Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScriptedServer(t, respondJSON(200, tc.body))
			c, _ := newTestClient(t, Config{BaseURL: srv.URL})
			resp, err := c.Chat(context.Background(), sampleRequest())
			if err != nil {
				t.Fatal(err)
			}
			if resp.Message.Content != tc.content || resp.Model != tc.model || resp.FinishReason != tc.finish || resp.Usage != tc.usage {
				t.Fatalf("response = %+v", resp)
			}
			if resp.Message.Role != domain.ChatRoleAssistant {
				t.Fatalf("role = %q", resp.Message.Role)
			}
			if len(resp.Message.ToolCalls) != len(tc.args) {
				t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
			}
			for i, a := range tc.args {
				if got := resp.Message.ToolCalls[i].Arguments; got != a {
					t.Fatalf("args %d = %q, want %q", i, got, a)
				}
			}
		})
	}
}

func TestChatGeneratesMissingAndDuplicateIDs(t *testing.T) {
	body := `{"choices":[{"message":{"tool_calls":[
		{"function":{"name":"a","arguments":"{}"}},
		{"id":"","function":{"name":"b","arguments":"{}"}},
		{"id":"dup","function":{"name":"c","arguments":"{}"}},
		{"id":"dup","function":{"name":"d","arguments":"{}"}}
	]}}]}`
	srv := newScriptedServer(t, respondJSON(200, body))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	resp, err := c.Chat(context.Background(), sampleRequest())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, tc := range resp.Message.ToolCalls {
		if tc.ID == "" || seen[tc.ID] {
			t.Fatalf("tool call %d has empty or duplicate id %q", i, tc.ID)
		}
		seen[tc.ID] = true
	}
	calls := resp.Message.ToolCalls
	if !strings.HasPrefix(calls[0].ID, "call_") || !strings.HasPrefix(calls[1].ID, "call_") || !strings.HasPrefix(calls[3].ID, "call_") {
		t.Fatalf("generated ids must start with call_: %+v", calls)
	}
	if calls[2].ID != "dup" {
		t.Fatalf("first provider id must be kept, got %q", calls[2].ID)
	}
}

func TestChatRejectsInvalidRequests(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, okChatBody))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	user := domain.ChatMessage{Role: domain.ChatRoleUser, Content: "hi"}
	cases := map[string]ports.ChatRequest{
		"no messages":      {},
		"unknown role":     {Messages: []domain.ChatMessage{{Role: "robot"}}},
		"tool without id":  {Messages: []domain.ChatMessage{user, {Role: domain.ChatRoleTool, Content: "x"}}},
		"call without id":  {Messages: []domain.ChatMessage{{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{{Name: "f"}}}}},
		"bad tool choice":  {Messages: []domain.ChatMessage{user}, Tools: []ports.ToolSpec{{Name: "f"}}, ToolChoice: "sometimes"},
		"unnamed tool":     {Messages: []domain.ChatMessage{user}, Tools: []ports.ToolSpec{{}}},
		"bad parameters":   {Messages: []domain.ChatMessage{user}, Tools: []ports.ToolSpec{{Name: "f", Parameters: json.RawMessage(`{`)}}},
		"negative max tok": {Messages: []domain.ChatMessage{user}, MaxTokens: -1},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := c.Chat(context.Background(), req); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	if n := srv.hits.Load(); n != 0 {
		t.Fatalf("invalid requests must not reach the server, got %d hits", n)
	}
}

func TestChatRetryOn429HonoursRetryAfter(t *testing.T) {
	srv := newScriptedServer(t,
		respondJSON(429, `{"error":{"message":"rate limited","type":"rate_limit_error"}}`, "Retry-After", "3"),
		respondJSON(200, okChatBody),
	)
	c, rec := newTestClient(t, Config{BaseURL: srv.URL})
	resp, err := c.Chat(context.Background(), sampleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "好的" {
		t.Fatalf("content = %q", resp.Message.Content)
	}
	if n := srv.hits.Load(); n != 2 {
		t.Fatalf("attempts = %d, want 2", n)
	}
	if d := rec.recorded(); len(d) != 1 || d[0] != 3*time.Second {
		t.Fatalf("waits = %v, want [3s]", d)
	}
	// The body must be re-sent intact on retry.
	if string(srv.request(t, 0).Body) != string(srv.request(t, 1).Body) {
		t.Fatal("retry body differs from first attempt")
	}
}

func TestChatRetryOn5xxThenSuccess(t *testing.T) {
	srv := newScriptedServer(t,
		respondJSON(500, `{"error":{"message":"boom"}}`),
		respondJSON(502, `bad gateway`),
		respondJSON(200, okChatBody),
	)
	c, rec := newTestClient(t, Config{BaseURL: srv.URL})
	if _, err := c.Chat(context.Background(), sampleRequest()); err != nil {
		t.Fatal(err)
	}
	if n := srv.hits.Load(); n != 3 {
		t.Fatalf("attempts = %d, want 3", n)
	}
	d := rec.recorded()
	if len(d) != 2 {
		t.Fatalf("waits = %v", d)
	}
	// base 1ms: first retry in [0.5ms,1ms], second in [1ms,2ms].
	if d[0] < 500*time.Microsecond || d[0] > time.Millisecond || d[1] < time.Millisecond || d[1] > 2*time.Millisecond {
		t.Fatalf("backoff out of range: %v", d)
	}
}

func TestChatRetriesOnNetworkError(t *testing.T) {
	srv := newScriptedServer(t,
		func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		},
		respondJSON(200, okChatBody),
	)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	if _, err := c.Chat(context.Background(), sampleRequest()); err != nil {
		t.Fatal(err)
	}
	if n := srv.hits.Load(); n != 2 {
		t.Fatalf("attempts = %d, want 2", n)
	}
}

func TestChatRetriesAttemptTimeout(t *testing.T) {
	srv := newScriptedServer(t,
		func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		respondJSON(200, okChatBody),
	)
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, Timeout: 50 * time.Millisecond})
	if _, err := c.Chat(context.Background(), sampleRequest()); err != nil {
		t.Fatal(err)
	}
	if n := srv.hits.Load(); n != 2 {
		t.Fatalf("attempts = %d, want 2", n)
	}
}

func TestChatNoRetryOn400(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(400,
		`{"error":{"message":"Invalid 'messages'","type":"invalid_request_error","code":"invalid_value","param":"messages"}}`))
	c, rec := newTestClient(t, Config{BaseURL: srv.URL})
	_, err := c.Chat(context.Background(), sampleRequest())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != 400 || apiErr.Type != "invalid_request_error" || apiErr.Code != "invalid_value" ||
		apiErr.Message != "Invalid 'messages'" || !strings.Contains(apiErr.Body, `"param":"messages"`) {
		t.Fatalf("APIError = %+v", apiErr)
	}
	if apiErr.Retryable() {
		t.Fatal("400 must not be retryable")
	}
	if !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "Invalid 'messages'") {
		t.Fatalf("Error() = %q", err.Error())
	}
	if n := srv.hits.Load(); n != 1 || len(rec.recorded()) != 0 {
		t.Fatalf("attempts = %d waits = %v, want 1 attempt and no waits", n, rec.recorded())
	}
}

func TestChatGeminiStyleErrorEnvelope(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(400,
		`[{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT"}}]`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	_, err := c.Chat(context.Background(), sampleRequest())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v", err)
	}
	if apiErr.Code != "400" || apiErr.Type != "INVALID_ARGUMENT" || apiErr.Message != "API key not valid." {
		t.Fatalf("APIError = %+v", apiErr)
	}
}

func TestChatRetriesExhausted(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(503, `{"error":{"message":"overloaded"}}`))
	c, rec := newTestClient(t, Config{BaseURL: srv.URL, MaxRetries: 3})
	_, err := c.Chat(context.Background(), sampleRequest())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 503 {
		t.Fatalf("err = %v, want wrapped 503 APIError", err)
	}
	if !strings.Contains(err.Error(), "4 attempts") {
		t.Fatalf("err = %q", err.Error())
	}
	if n := srv.hits.Load(); n != 4 || len(rec.recorded()) != 3 {
		t.Fatalf("attempts = %d waits = %d, want 4 and 3", n, len(rec.recorded()))
	}
}

func TestChatNoRetriesWhenDisabled(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(500, `{}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL, MaxRetries: -1})
	if _, err := c.Chat(context.Background(), sampleRequest()); err == nil {
		t.Fatal("expected error")
	}
	if n := srv.hits.Load(); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
}

func TestChatContextCancelledDuringBackoff(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(500, `{}`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	c.baseBackoff, c.maxBackoff = time.Hour, time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	c.wait = func(ctx context.Context, d time.Duration) error {
		close(entered)
		return sleepCtx(ctx, d) // the real wait, with an hour-long delay
	}
	errc := make(chan error, 1)
	go func() {
		_, err := c.Chat(ctx, sampleRequest())
		errc <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Chat did not return promptly after cancellation")
	}
	if n := srv.hits.Load(); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
}

func TestChatAlreadyCancelledContext(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, okChatBody))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Chat(ctx, sampleRequest())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestChatErrorEnvelopeOn200(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `{"error":{"message":"quota exceeded","type":"insufficient_quota","code":429}}`))
	c, rec := newTestClient(t, Config{BaseURL: srv.URL})
	_, err := c.Chat(context.Background(), sampleRequest())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v", err)
	}
	if apiErr.StatusCode != 200 || apiErr.Message != "quota exceeded" || apiErr.Code != "429" || apiErr.Type != "insufficient_quota" {
		t.Fatalf("APIError = %+v", apiErr)
	}
	if srv.hits.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatal("an error body on 200 must not be retried")
	}
}

func TestChatEmptyChoices(t *testing.T) {
	for _, body := range []string{`{"choices":[]}`, `{"model":"m"}`} {
		srv := newScriptedServer(t, respondJSON(200, body))
		c, _ := newTestClient(t, Config{BaseURL: srv.URL})
		_, err := c.Chat(context.Background(), sampleRequest())
		if err == nil || !strings.Contains(err.Error(), "no choices") {
			t.Fatalf("body %s: err = %v", body, err)
		}
	}
}

func TestChatMalformedBody(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, `<html>oops</html>`))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	if _, err := c.Chat(context.Background(), sampleRequest()); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestChatConcurrentUse(t *testing.T) {
	srv := newScriptedServer(t, respondJSON(200, okChatBody))
	c, _ := newTestClient(t, Config{BaseURL: srv.URL})
	const n = 16
	errc := make(chan error, n)
	for range n {
		go func() {
			_, err := c.Chat(context.Background(), sampleRequest())
			errc <- err
		}()
	}
	for range n {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackoff(t *testing.T) {
	c, err := New(Config{BaseURL: "https://x.example/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := range 10 {
		want := min(500*time.Millisecond<<attempt, 8*time.Second)
		for range 50 {
			d := c.backoff(attempt, 0)
			if d < want/2 || d > want {
				t.Fatalf("attempt %d: backoff %v outside [%v,%v]", attempt, d, want/2, want)
			}
		}
	}
	if d := c.backoff(0, 7*time.Second); d != 7*time.Second {
		t.Fatalf("Retry-After not honoured: %v", d)
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{
		"":                              0,
		"2":                             2 * time.Second,
		" 5 ":                           5 * time.Second,
		"0":                             0,
		"-1":                            0,
		"abc":                           0,
		"Wed, 21 Oct 2015 07:28:00 GMT": 0,
		"100000":                        maxRetryAfter,
	}
	for in, want := range cases {
		if got := parseRetryAfter(in); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAPIErrorBodyTruncated(t *testing.T) {
	body := strings.Repeat("報", 2000) // 6000 bytes
	e := newAPIError(500, []byte(body))
	if len(e.Body) > maxErrorBody+64 {
		t.Fatalf("body not truncated: %d bytes", len(e.Body))
	}
	if !strings.Contains(e.Body, "truncated") || strings.ContainsRune(e.Body, '�') {
		t.Fatalf("bad truncation: %q", e.Body[len(e.Body)-40:])
	}
	if !e.Retryable() || e.Message != "" {
		t.Fatalf("APIError = %+v", e)
	}
}

func TestRetryableStatus(t *testing.T) {
	for code, want := range map[int]bool{400: false, 401: false, 403: false, 404: false, 408: true, 409: true, 422: false, 429: true, 500: true, 503: true, 599: true} {
		if got := retryableStatus(code); got != want {
			t.Errorf("retryableStatus(%d) = %v", code, got)
		}
	}
}
