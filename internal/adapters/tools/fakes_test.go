package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// taipei is a fixed +08:00 zone so tests never depend on the host's tzdata.
var taipei = time.FixedZone("Asia/Taipei", 8*3600)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// at builds a time in taipei.
func at(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, taipei)
}

type fakeCRM struct {
	mu      sync.Mutex
	quotes  []domain.Quote
	err     error
	queries []domain.QuoteQuery
}

func (f *fakeCRM) SearchQuotes(_ context.Context, q domain.QuoteQuery) ([]domain.Quote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
	if f.err != nil {
		return nil, f.err
	}
	return slices.Clone(f.quotes), nil
}

func (f *fakeCRM) lastQuery(t *testing.T) domain.QuoteQuery {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) == 0 {
		t.Fatal("gateway was not queried")
	}
	return f.queries[len(f.queries)-1]
}

type listCall struct {
	owner    string
	from, to time.Time
}

// fakeCalendar is an in-memory CalendarGateway that honours idempotency keys
// exactly as the port documents.
type fakeCalendar struct {
	mu        sync.Mutex
	meetings  []domain.Meeting
	listErr   error
	createErr error
	lists     []listCall
	creates   int
	nextID    int
}

func (f *fakeCalendar) ListMeetings(_ context.Context, ownerID string, from, to time.Time) ([]domain.Meeting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, listCall{ownerID, from, to})
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []domain.Meeting
	for _, m := range f.meetings {
		if m.OwnerID == ownerID && m.Start.Before(to) && from.Before(m.End) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeCalendar) CreateMeeting(_ context.Context, m domain.Meeting) (domain.Meeting, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return domain.Meeting{}, false, f.createErr
	}
	if m.IdempotencyKey != "" {
		for _, e := range f.meetings {
			if e.IdempotencyKey == m.IdempotencyKey {
				return e, false, nil
			}
		}
	}
	f.creates++
	f.nextID++
	if m.ID == "" {
		m.ID = fmt.Sprintf("mtg-%d", f.nextID)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	f.meetings = append(f.meetings, m)
	return m, true, nil
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func decodeContent[T any](t *testing.T, res ports.ToolResult) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(res.Content, &v); err != nil {
		t.Fatalf("decode content %s: %v", res.Content, err)
	}
	return v
}

func requireArgErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an argument error, got nil")
	}
	if !ports.IsToolArgumentError(err) {
		t.Fatalf("expected ToolArgumentError, got %T: %v", err, err)
	}
}
