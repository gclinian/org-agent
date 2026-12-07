// Package channel holds the registry that maps a channel type to the
// ChannelAdapter serving it. Platform adapters live in sub-packages
// (channel/line, channel/mock, ...).
package channel

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Registry is the in-memory ports.ChannelRegistry. It is safe for concurrent
// use.
type Registry struct {
	mu       sync.RWMutex
	adapters map[domain.ChannelType]ports.ChannelAdapter
}

var _ ports.ChannelRegistry = (*Registry)(nil)

// Errors returned by Register.
var (
	// ErrNilAdapter is returned when Register is given a nil adapter.
	ErrNilAdapter = errors.New("channel: nil adapter")
	// ErrEmptyType is returned when an adapter reports an empty channel type.
	ErrEmptyType = errors.New("channel: adapter has an empty channel type")
	// ErrDuplicate is returned when a channel type is registered twice.
	ErrDuplicate = errors.New("channel: adapter already registered")
)

// NewRegistry returns a registry holding the given adapters. It fails with
// the first Register error.
func NewRegistry(adapters ...ports.ChannelAdapter) (*Registry, error) {
	r := &Registry{adapters: make(map[domain.ChannelType]ports.ChannelAdapter, len(adapters))}
	for i, a := range adapters {
		if err := r.Register(a); err != nil {
			return nil, fmt.Errorf("register adapter %d: %w", i, err)
		}
	}
	return r, nil
}

// Register implements ports.ChannelRegistry. It rejects nil adapters, an
// empty Type() and a second adapter for an already registered type.
func (r *Registry) Register(adapter ports.ChannelAdapter) error {
	if isNil(adapter) {
		return ErrNilAdapter
	}
	t := adapter.Type()
	if t == "" {
		return ErrEmptyType
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adapters == nil {
		r.adapters = make(map[domain.ChannelType]ports.ChannelAdapter)
	}
	if _, ok := r.adapters[t]; ok {
		return fmt.Errorf("%w: %q", ErrDuplicate, t)
	}
	r.adapters[t] = adapter
	return nil
}

// Get implements ports.ChannelRegistry.
func (r *Registry) Get(channel domain.ChannelType) (ports.ChannelAdapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[channel]
	return a, ok
}

// Types implements ports.ChannelRegistry; the result is sorted.
func (r *Registry) Types() []domain.ChannelType {
	r.mu.RLock()
	types := make([]domain.ChannelType, 0, len(r.adapters))
	for t := range r.adapters {
		types = append(types, t)
	}
	r.mu.RUnlock()
	slices.Sort(types)
	return types
}

// isNil reports whether a is nil, including a typed nil pointer wrapped in
// the interface, which would otherwise panic on the first method call.
func isNil(a ports.ChannelAdapter) bool {
	if a == nil {
		return true
	}
	switch v := reflect.ValueOf(a); v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	default:
		return false
	}
}
