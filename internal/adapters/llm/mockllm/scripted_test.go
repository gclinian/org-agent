package mockllm

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func userRequest(text string) ports.ChatRequest {
	temp := 0.2
	return ports.ChatRequest{
		Messages: []domain.ChatMessage{
			{Role: domain.ChatRoleSystem, Content: "system"},
			{Role: domain.ChatRoleUser, Content: text},
		},
		Tools:       []ports.ToolSpec{{Name: "t", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Temperature: &temp,
	}
}

func TestScriptedRunsStepsInOrder(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("upstream down")
	call := ToolCall(ports.ToolCRMSearchQuotes, ports.QuoteSearchArgs{CustomerName: "大安科技", Period: ports.PeriodLastQuarter})
	s := NewScripted(Reply("你好"), CallTools(call), Fail(boom))

	if got := s.Remaining(); got != 3 {
		t.Fatalf("Remaining = %d, want 3", got)
	}

	resp, err := s.Chat(ctx, userRequest("一"))
	if err != nil {
		t.Fatalf("step 1: %v", err)
	}
	if resp.Message.Role != domain.ChatRoleAssistant || resp.Message.Content != "你好" || resp.FinishReason != "stop" {
		t.Errorf("step 1 response = %+v", resp)
	}

	resp, err = s.Chat(ctx, userRequest("二"))
	if err != nil {
		t.Fatalf("step 2: %v", err)
	}
	if len(resp.Message.ToolCalls) != 1 || !reflect.DeepEqual(resp.Message.ToolCalls[0], call) || resp.FinishReason != "tool_calls" {
		t.Errorf("step 2 response = %+v", resp)
	}

	if _, err = s.Chat(ctx, userRequest("三")); !errors.Is(err, boom) {
		t.Errorf("step 3 error = %v, want %v", err, boom)
	}

	_, err = s.Chat(ctx, userRequest("四"))
	if !errors.Is(err, ErrScriptExhausted) {
		t.Errorf("exhausted error = %v, want ErrScriptExhausted", err)
	}
	if s.Remaining() != 0 {
		t.Errorf("Remaining = %d, want 0", s.Remaining())
	}

	reqs := s.Requests()
	if len(reqs) != 4 {
		t.Fatalf("recorded %d requests, want 4", len(reqs))
	}
	for i, want := range []string{"一", "二", "三", "四"} {
		if got := reqs[i].Messages[1].Content; got != want {
			t.Errorf("request %d user text = %q, want %q", i, got, want)
		}
	}
}

func TestScriptedRecordsDeepCopies(t *testing.T) {
	s := NewScripted(Reply("ok"))
	req := userRequest("原文")
	req.Messages = append(req.Messages, domain.ChatMessage{
		Role:      domain.ChatRoleAssistant,
		ToolCalls: []domain.ToolCall{{ID: "c1", Name: "n", Arguments: "{}", Extra: json.RawMessage(`{"sig":"A"}`)}},
	})
	if _, err := s.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	req.Messages[1].Content = "被改掉"
	req.Messages[2].ToolCalls[0].Name = "changed"
	req.Messages[2].ToolCalls[0].Extra[2] = 'X'
	req.Tools[0].Parameters[0] = 'X'
	*req.Temperature = 9

	got := s.Requests()[0]
	if got.Messages[1].Content != "原文" || got.Messages[2].ToolCalls[0].Name != "n" ||
		string(got.Messages[2].ToolCalls[0].Extra) != `{"sig":"A"}` ||
		string(got.Tools[0].Parameters) != `{"type":"object"}` || *got.Temperature != 0.2 {
		t.Errorf("recorded request was mutated through the caller's copy: %+v", got)
	}

	// Mutating what Requests returned must not affect the record either.
	got.Messages[1].Content = "再改"
	if s.Requests()[0].Messages[1].Content != "原文" {
		t.Error("Requests returned a shared copy")
	}
}

func TestScriptedStepReceivesRequest(t *testing.T) {
	var seen string
	s := NewScripted(func(req ports.ChatRequest) (*ports.ChatResponse, error) {
		seen = req.Messages[len(req.Messages)-1].Content
		return &ports.ChatResponse{Message: domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: "回聲"}}, nil
	})
	if _, err := s.Chat(context.Background(), userRequest("哈囉")); err != nil {
		t.Fatal(err)
	}
	if seen != "哈囉" {
		t.Errorf("step saw %q", seen)
	}
}

func TestScriptedCanceledContext(t *testing.T) {
	s := NewScripted(Reply("ok"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Chat(ctx, userRequest("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if s.Remaining() != 1 {
		t.Error("a canceled call consumed a step")
	}
	if _, err := s.Transcribe(ctx, ports.TranscribeRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("transcribe err = %v, want context.Canceled", err)
	}
}

func TestScriptedTranscribe(t *testing.T) {
	s := NewScripted()
	if _, err := s.Transcribe(context.Background(), ports.TranscribeRequest{}); !errors.Is(err, ErrNoTranscript) {
		t.Errorf("err = %v, want ErrNoTranscript", err)
	}
	s.SetTranscript("語音內容")
	got, err := s.Transcribe(context.Background(), ports.TranscribeRequest{Audio: strings.NewReader("audio")})
	if err != nil || got != "語音內容" {
		t.Errorf("Transcribe = %q, %v", got, err)
	}
	s.SetTranscript("")
	if got, err := s.Transcribe(context.Background(), ports.TranscribeRequest{}); err != nil || got != "" {
		t.Errorf("empty transcript = %q, %v; want empty and no error", got, err)
	}
}

func TestScriptedConcurrentUse(t *testing.T) {
	const n = 50
	steps := make([]Step, n)
	for i := range steps {
		steps[i] = Reply("ok")
	}
	s := NewScripted(steps...)

	var wg sync.WaitGroup
	errs := make(chan error, n+1)
	for range n + 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Chat(context.Background(), userRequest("x"))
			errs <- err
			_ = s.Remaining()
			_ = s.Requests()
		}()
	}
	wg.Wait()
	close(errs)

	exhausted := 0
	for err := range errs {
		switch {
		case err == nil:
		case errors.Is(err, ErrScriptExhausted):
			exhausted++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if exhausted != 1 {
		t.Errorf("exhausted calls = %d, want 1", exhausted)
	}
	if got := len(s.Requests()); got != n+1 {
		t.Errorf("recorded %d requests, want %d", got, n+1)
	}
}

func TestToolCallHelper(t *testing.T) {
	a := ToolCall(ports.FuncDispatchTask, ports.DispatchTaskArgs{AssigneeName: "小明", Title: "報價<查詢>"})
	b := ToolCall(ports.FuncDispatchTask, map[string]string{"k": "v"})
	if a.ID == "" || a.ID == b.ID {
		t.Errorf("IDs not unique: %q %q", a.ID, b.ID)
	}
	if a.Name != ports.FuncDispatchTask {
		t.Errorf("Name = %q", a.Name)
	}
	var args ports.DispatchTaskArgs
	if err := json.Unmarshal([]byte(a.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args.AssigneeName != "小明" || args.Title != "報價<查詢>" {
		t.Errorf("args = %+v", args)
	}

	defer func() {
		if recover() == nil {
			t.Error("ToolCall with unencodable args did not panic")
		}
	}()
	ToolCall("bad", make(chan int))
}

func TestCallToolsIsolatesCalls(t *testing.T) {
	calls := []domain.ToolCall{{ID: "1", Name: "a", Arguments: "{}"}}
	step := CallTools(calls...)
	calls[0].Name = "changed"
	resp, err := step(ports.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	resp.Message.ToolCalls[0].Name = "mutated"
	resp2, _ := step(ports.ChatRequest{})
	if resp2.Message.ToolCalls[0].Name != "a" {
		t.Errorf("CallTools shares state: %q", resp2.Message.ToolCalls[0].Name)
	}
}
