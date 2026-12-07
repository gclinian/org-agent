package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gclinian/org-agent/internal/ports"
)

type stubTool struct {
	spec ports.ToolSpec
	run  func(ctx context.Context, in ports.ToolInput) (ports.ToolResult, error)
}

func (s *stubTool) Spec() ports.ToolSpec { return s.spec }

func (s *stubTool) Execute(ctx context.Context, in ports.ToolInput) (ports.ToolResult, error) {
	if s.run != nil {
		return s.run(ctx, in)
	}
	return ports.ToolResult{Content: json.RawMessage(`{"tool":"` + s.spec.Name + `"}`), Summary: s.spec.Name}, nil
}

func newStub(name string, mutating bool) *stubTool {
	return &stubTool{spec: ports.ToolSpec{Name: name, Parameters: json.RawMessage(`{"type":"object"}`), Mutating: mutating}}
}

type stubProvider struct {
	name  string
	tools []ports.Tool
	err   error
}

func (p stubProvider) Name() string { return p.name }

func (p stubProvider) Tools(context.Context) ([]ports.Tool, error) { return p.tools, p.err }

func TestNewRegistryRejectsInvalidTools(t *testing.T) {
	tests := []struct {
		name  string
		tools []ports.Tool
	}{
		{"empty name", []ports.Tool{newStub("", false)}},
		{"blank name", []ports.Tool{newStub("  ", false)}},
		{"nil tool", []ports.Tool{nil}},
		{"duplicate", []ports.Tool{newStub("a", false), newStub("a", true)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRegistry(tc.tools...)
			if !errors.Is(err, ErrInvalidTool) || r != nil {
				t.Fatalf("NewRegistry = %v, %v; want nil, ErrInvalidTool", r, err)
			}
		})
	}
}

func TestRegisterIsAtomicAndRejectsDuplicates(t *testing.T) {
	r, err := NewRegistry(newStub("a", false))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Register(newStub("b", false), newStub("a", false)); !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("duplicate of registered tool: err = %v", err)
	}
	if _, ok := r.Get("b"); ok {
		t.Fatal("a failed Register must not add any tool")
	}
	if err := r.Register(newStub("b", false)); err != nil {
		t.Fatalf("Register b: %v", err)
	}
	if _, ok := r.Get("b"); !ok {
		t.Fatal("b not registered")
	}
}

func TestExecuteUnknownTool(t *testing.T) {
	r, _ := NewRegistry()
	_, err := r.Execute(context.Background(), "nope", ports.ToolInput{})
	if !errors.Is(err, ports.ErrToolNotFound) {
		t.Fatalf("err = %v, want ErrToolNotFound", err)
	}
	if want := `"nope"`; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not name the tool", err)
	}
}

func TestExecuteRunsToolAndPassesErrorsThrough(t *testing.T) {
	argErr := ports.NewToolArgumentError("bad", "壞參數")
	bad := &stubTool{spec: ports.ToolSpec{Name: "bad"}, run: func(context.Context, ports.ToolInput) (ports.ToolResult, error) {
		return ports.ToolResult{}, argErr
	}}
	var gotIn ports.ToolInput
	good := &stubTool{spec: ports.ToolSpec{Name: "good"}, run: func(_ context.Context, in ports.ToolInput) (ports.ToolResult, error) {
		gotIn = in
		return ports.ToolResult{Summary: "ok"}, nil
	}}
	r, err := NewRegistry(bad, good)
	if err != nil {
		t.Fatal(err)
	}
	in := ports.ToolInput{TaskID: "task-1", IdempotencyKey: "k"}
	res, err := r.Execute(context.Background(), "good", in)
	if err != nil || res.Summary != "ok" || gotIn.TaskID != "task-1" || gotIn.IdempotencyKey != "k" {
		t.Fatalf("Execute good = %+v, %v (input %+v)", res, err, gotIn)
	}
	if _, err := r.Execute(context.Background(), "bad", in); !ports.IsToolArgumentError(err) {
		t.Fatalf("argument error lost: %v", err)
	}
}

func TestExecuteHonoursCancelledContext(t *testing.T) {
	called := false
	tool := &stubTool{spec: ports.ToolSpec{Name: "x"}, run: func(context.Context, ports.ToolInput) (ports.ToolResult, error) {
		called = true
		return ports.ToolResult{}, nil
	}}
	r, _ := NewRegistry(tool)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Execute(ctx, "x", ports.ToolInput{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("tool ran with a cancelled context")
	}
}

func TestExecuteRecoversFromPanic(t *testing.T) {
	boom := &stubTool{spec: ports.ToolSpec{Name: "boom"}, run: func(context.Context, ports.ToolInput) (ports.ToolResult, error) {
		panic("kaboom")
	}}
	r, _ := NewRegistry(boom)
	res, err := r.Execute(context.Background(), "boom", ports.ToolInput{})
	var pe *PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *PanicError", err)
	}
	if pe.Tool != "boom" || pe.Value != "kaboom" || len(pe.Stack) == 0 {
		t.Fatalf("PanicError = %+v", pe)
	}
	if res.Content != nil || res.Summary != "" {
		t.Fatalf("result after panic = %+v, want zero", res)
	}
	if ports.IsToolArgumentError(err) {
		t.Fatal("a panic must not look like an argument error")
	}
	// The registry stays usable afterwards.
	if _, err := r.Execute(context.Background(), "boom", ports.ToolInput{}); err == nil {
		t.Fatal("second panic not reported")
	}
}

func TestSpecsSortedAndFilteredByMutating(t *testing.T) {
	r, err := NewRegistry(newStub("zeta", false), newStub("alpha", true), newStub("mid", false))
	if err != nil {
		t.Fatal(err)
	}
	names := func(specs []ports.ToolSpec) []string {
		var out []string
		for _, s := range specs {
			out = append(out, s.Name)
		}
		return out
	}
	if got, want := names(r.Specs(false)), []string{"mid", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("Specs(false) = %v, want %v", got, want)
	}
	if got, want := names(r.Specs(true)), []string{"alpha", "mid", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("Specs(true) = %v, want %v", got, want)
	}
	// Mutating the returned schema must not leak into the registry.
	specs := r.Specs(true)
	specs[0].Parameters[0] = 'X'
	if again := r.Specs(true); string(again[0].Parameters) != `{"type":"object"}` {
		t.Fatalf("registry schema was modified through Specs: %s", again[0].Parameters)
	}
}

func TestRegisterProvider(t *testing.T) {
	r, _ := NewRegistry(newStub("local", false))
	ctx := context.Background()

	p := stubProvider{name: "mcp-crm", tools: []ports.Tool{newStub("mcp_a", false), newStub("mcp_b", true)}}
	if err := r.RegisterProvider(ctx, p); err != nil {
		t.Fatalf("RegisterProvider: %v", err)
	}
	for _, n := range []string{"mcp_a", "mcp_b"} {
		if _, ok := r.Get(n); !ok {
			t.Fatalf("%s not registered", n)
		}
	}
	if res, err := r.Execute(ctx, "mcp_b", ports.ToolInput{}); err != nil || res.Summary != "mcp_b" {
		t.Fatalf("Execute provider tool = %+v, %v", res, err)
	}

	listErr := errors.New("server unreachable")
	if err := r.RegisterProvider(ctx, stubProvider{name: "down", err: listErr}); !errors.Is(err, listErr) {
		t.Fatalf("provider error not wrapped: %v", err)
	}
	dup := stubProvider{name: "dup", tools: []ports.Tool{newStub("fresh", false), newStub("local", false)}}
	if err := r.RegisterProvider(ctx, dup); !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("duplicate from provider: %v", err)
	}
	if _, ok := r.Get("fresh"); ok {
		t.Fatal("failed provider registration must be atomic")
	}
	if err := r.RegisterProvider(ctx, nil); !errors.Is(err, ErrInvalidTool) {
		t.Fatalf("nil provider: %v", err)
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	r, err := NewRegistry(newStub("base", false))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("t%02d", i)
			if err := r.Register(newStub(name, i%2 == 0)); err != nil {
				errs <- err
				return
			}
			for range 50 {
				if _, err := r.Execute(ctx, "base", ports.ToolInput{}); err != nil {
					errs <- err
					return
				}
				if _, err := r.Execute(ctx, name, ports.ToolInput{}); err != nil {
					errs <- err
					return
				}
				_ = r.Specs(true)
				_, _ = r.Get(name)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := len(r.Specs(true)); got != workers+1 {
		t.Fatalf("len(Specs) = %d, want %d", got, workers+1)
	}
}

func TestBuiltinRegistersCleanly(t *testing.T) {
	r, err := NewRegistry(Builtin(&fakeCRM{}, &fakeCalendar{}, fixedClock{at(2026, 12, 8, 10, 0)}, taipei)...)
	if err != nil {
		t.Fatal(err)
	}
	var readOnly []string
	for _, s := range r.Specs(false) {
		readOnly = append(readOnly, s.Name)
	}
	if want := []string{ports.ToolCalendarFindFreeSlots, ports.ToolCRMSearchQuotes}; !slices.Equal(readOnly, want) {
		t.Fatalf("read-only tools = %v, want %v", readOnly, want)
	}
	all := r.Specs(true)
	if len(all) != 3 || all[0].Name != ports.ToolCalendarCreateMeeting || !all[0].Mutating {
		t.Fatalf("Specs(true) = %+v", all)
	}
}

// allowedSchemaKeys is the portable JSON Schema subset of ports.ToolSpec.
var allowedSchemaKeys = map[string]bool{
	"type": true, "properties": true, "required": true, "description": true, "enum": true, "items": true,
}

func checkSchema(t *testing.T, path string, node map[string]any) {
	t.Helper()
	for k, v := range node {
		if !allowedSchemaKeys[k] {
			t.Errorf("%s: non-portable schema keyword %q", path, k)
		}
		switch k {
		case "properties":
			props, ok := v.(map[string]any)
			if !ok {
				t.Errorf("%s.properties is not an object", path)
				continue
			}
			for name, p := range props {
				pm, ok := p.(map[string]any)
				if !ok {
					t.Errorf("%s.properties.%s is not an object", path, name)
					continue
				}
				if _, ok := pm["description"]; !ok {
					t.Errorf("%s.properties.%s has no description", path, name)
				}
				checkSchema(t, path+".properties."+name, pm)
			}
		case "items":
			im, ok := v.(map[string]any)
			if !ok {
				t.Errorf("%s.items is not an object", path)
				continue
			}
			checkSchema(t, path+".items", im)
		}
	}
}

func TestBuiltinSpecsArePortable(t *testing.T) {
	for _, tool := range Builtin(&fakeCRM{}, &fakeCalendar{}, fixedClock{}, taipei) {
		spec := tool.Spec()
		t.Run(spec.Name, func(t *testing.T) {
			if spec.Description == "" {
				t.Fatal("empty description")
			}
			var schema map[string]any
			if err := json.Unmarshal(spec.Parameters, &schema); err != nil {
				t.Fatalf("schema is not valid JSON: %v", err)
			}
			if schema["type"] != "object" {
				t.Fatalf("top-level type = %v", schema["type"])
			}
			props := schema["properties"].(map[string]any)
			for _, req := range schema["required"].([]any) {
				if _, ok := props[req.(string)]; !ok {
					t.Errorf("required %q is not a property", req)
				}
			}
			checkSchema(t, spec.Name, schema)
		})
	}
}
