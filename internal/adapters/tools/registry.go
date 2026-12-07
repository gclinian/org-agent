package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/gclinian/org-agent/internal/ports"
)

// ErrInvalidTool is returned when a tool cannot be registered: it is nil, its
// name is empty, or the name is already taken.
var ErrInvalidTool = errors.New("invalid tool registration")

// PanicError is returned by Registry.Execute when a tool panics. The panic is
// contained so that one faulty tool cannot crash the agent loop.
type PanicError struct {
	// Tool is the name of the tool that panicked.
	Tool string
	// Value is the value passed to panic.
	Value any
	// Stack is the goroutine stack captured at the point of recovery.
	Stack []byte
}

// Error implements error. The stack is deliberately left out of the message;
// callers that want it read the Stack field.
func (e *PanicError) Error() string {
	return fmt.Sprintf("tool %s panicked: %v", e.Tool, e.Value)
}

// Registry is the in-memory implementation of ports.ToolRegistry. It is safe
// for concurrent use: tools can be registered while others execute.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]ports.Tool
}

var _ ports.ToolRegistry = (*Registry)(nil)

// NewRegistry returns a registry holding tools. It fails when a tool is nil,
// has an empty name, or shares its name with another tool.
func NewRegistry(tools ...ports.Tool) (*Registry, error) {
	r := &Registry{tools: make(map[string]ports.Tool, len(tools))}
	if err := r.Register(tools...); err != nil {
		return nil, err
	}
	return r, nil
}

// Register adds tools atomically: either every tool is added or, when one of
// them is nil, unnamed or a duplicate (of a registered tool or of another
// tool in the same call), none is and an error wrapping ErrInvalidTool is
// returned.
func (r *Registry) Register(tools ...ports.Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	batch := make(map[string]ports.Tool, len(tools))
	for i, t := range tools {
		if t == nil {
			return fmt.Errorf("%w: tool #%d is nil", ErrInvalidTool, i)
		}
		name := t.Spec().Name
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: tool #%d has an empty name", ErrInvalidTool, i)
		}
		if _, dup := r.tools[name]; dup {
			return fmt.Errorf("%w: tool %q is already registered", ErrInvalidTool, name)
		}
		if _, dup := batch[name]; dup {
			return fmt.Errorf("%w: tool %q is listed twice", ErrInvalidTool, name)
		}
		batch[name] = t
	}
	for name, t := range batch {
		r.tools[name] = t
	}
	return nil
}

// RegisterProvider registers every tool p lists, atomically (see Register).
//
// This is the MCP (Model Context Protocol) extension point. An MCP client
// adapter implements ports.ToolProvider as follows: Name returns the server's
// configured name; Tools connects to the server, calls tools/list, and wraps
// each listed tool as a ports.Tool whose Spec carries the tool's name
// (usually prefixed with the server name to avoid clashes), description and
// inputSchema (reduced to the portable JSON Schema subset), with Mutating set
// unless the server annotates the tool as read-only. The wrapper's Execute
// performs tools/call with ToolInput.Arguments, returns the call's content as
// ToolResult.Content, and maps an isError result to ports.NewToolArgumentError
// so the model can correct itself. The composition root then calls
// RegisterProvider once per configured server; nothing in the core changes.
func (r *Registry) RegisterProvider(ctx context.Context, p ports.ToolProvider) error {
	if p == nil {
		return fmt.Errorf("%w: tool provider is nil", ErrInvalidTool)
	}
	tools, err := p.Tools(ctx)
	if err != nil {
		return fmt.Errorf("list tools of provider %q: %w", p.Name(), err)
	}
	if err := r.Register(tools...); err != nil {
		return fmt.Errorf("register tools of provider %q: %w", p.Name(), err)
	}
	return nil
}

// Get returns the tool registered under name.
func (r *Registry) Get(name string) (ports.Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Specs lists the registered tools' specs sorted by name. Mutating tools are
// included only when includeMutating is true. The returned specs do not
// share memory with the registry.
func (r *Registry) Specs(includeMutating bool) []ports.ToolSpec {
	r.mu.RLock()
	specs := make([]ports.ToolSpec, 0, len(r.tools))
	for _, t := range r.tools {
		s := t.Spec()
		if s.Mutating && !includeMutating {
			continue
		}
		s.Parameters = json.RawMessage(slices.Clone([]byte(s.Parameters)))
		specs = append(specs, s)
	}
	r.mu.RUnlock()

	slices.SortFunc(specs, func(a, b ports.ToolSpec) int { return strings.Compare(a.Name, b.Name) })
	return specs
}

// Execute runs the named tool. It returns an error wrapping
// ports.ErrToolNotFound for an unknown name, ctx's error when ctx is already
// done, and a *PanicError when the tool panics. Errors returned by the tool
// itself are passed through unchanged, so ports.IsToolArgumentError keeps
// working on them.
func (r *Registry) Execute(ctx context.Context, name string, in ports.ToolInput) (res ports.ToolResult, err error) {
	t, ok := r.Get(name)
	if !ok {
		return ports.ToolResult{}, fmt.Errorf("%w: %q", ports.ErrToolNotFound, name)
	}
	if err := ctx.Err(); err != nil {
		return ports.ToolResult{}, fmt.Errorf("execute tool %s: %w", name, err)
	}
	defer func() {
		if v := recover(); v != nil {
			res = ports.ToolResult{}
			err = &PanicError{Tool: name, Value: v, Stack: debug.Stack()}
		}
	}()
	return t.Execute(ctx, in)
}
