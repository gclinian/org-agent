package channel

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

type fakeAdapter struct{ typ domain.ChannelType }

func (f *fakeAdapter) Type() domain.ChannelType { return f.typ }

func (f *fakeAdapter) ParseWebhook(*http.Request) ([]domain.IncomingEvent, error) { return nil, nil }

func (f *fakeAdapter) SendMessage(context.Context, string, domain.OutboundMessage) error {
	return nil
}

func TestNewRegistryRegistersAdapters(t *testing.T) {
	line := &fakeAdapter{typ: domain.ChannelLINE}
	mock := &fakeAdapter{typ: domain.ChannelMock}
	r, err := NewRegistry(mock, line)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if got, ok := r.Get(domain.ChannelLINE); !ok || got != line {
		t.Fatalf("Get(line) = %v, %v; want the line adapter", got, ok)
	}
	if got, ok := r.Get(domain.ChannelMock); !ok || got != mock {
		t.Fatalf("Get(mock) = %v, %v; want the mock adapter", got, ok)
	}
	if got, ok := r.Get(domain.ChannelSlack); ok || got != nil {
		t.Fatalf("Get(slack) = %v, %v; want nil, false", got, ok)
	}
	want := []domain.ChannelType{domain.ChannelLINE, domain.ChannelMock}
	if got := r.Types(); !slices.Equal(got, want) {
		t.Fatalf("Types() = %v, want %v", got, want)
	}
}

func TestNewRegistryEmpty(t *testing.T) {
	r, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if got := r.Types(); len(got) != 0 {
		t.Fatalf("Types() = %v, want empty", got)
	}
	if err := r.Register(&fakeAdapter{typ: domain.ChannelTeams}); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

func TestZeroValueRegistryIsUsable(t *testing.T) {
	var r Registry
	if err := r.Register(&fakeAdapter{typ: domain.ChannelSlack}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, ok := r.Get(domain.ChannelSlack); !ok {
		t.Fatal("Get(slack) not found")
	}
}

func TestRegisterRejects(t *testing.T) {
	var typedNil *fakeAdapter
	tests := []struct {
		name    string
		adapter ports.ChannelAdapter
		want    error
	}{
		{"nil", nil, ErrNilAdapter},
		{"typed nil", typedNil, ErrNilAdapter},
		{"empty type", &fakeAdapter{}, ErrEmptyType},
		{"duplicate", &fakeAdapter{typ: domain.ChannelLINE}, ErrDuplicate},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRegistry(&fakeAdapter{typ: domain.ChannelLINE})
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			if err := r.Register(tc.adapter); !errors.Is(err, tc.want) {
				t.Fatalf("Register error = %v, want %v", err, tc.want)
			}
			if got := r.Types(); !slices.Equal(got, []domain.ChannelType{domain.ChannelLINE}) {
				t.Fatalf("Types() after rejected Register = %v", got)
			}
		})
	}
}

func TestNewRegistryFailsOnDuplicate(t *testing.T) {
	_, err := NewRegistry(&fakeAdapter{typ: domain.ChannelMock}, &fakeAdapter{typ: domain.ChannelMock})
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("NewRegistry error = %v, want ErrDuplicate", err)
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	r, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	types := []domain.ChannelType{"a", "b", "c", "d", "e", "f", "g", "h"}
	var wg sync.WaitGroup
	errs := make(chan error, len(types)*2)
	for _, typ := range types {
		for range 2 { // every type is registered twice concurrently: exactly one wins
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- r.Register(&fakeAdapter{typ: typ})
				r.Get(typ)
				r.Types()
			}()
		}
	}
	wg.Wait()
	close(errs)
	var ok, dup int
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrDuplicate):
			dup++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != len(types) || dup != len(types) {
		t.Fatalf("ok=%d dup=%d, want %d each", ok, dup, len(types))
	}
	if got := r.Types(); !slices.Equal(got, types) {
		t.Fatalf("Types() = %v, want %v", got, types)
	}
}
