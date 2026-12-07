package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ConversationRepository is an in-memory ports.ConversationRepository. It
// is safe for concurrent use.
type ConversationRepository struct {
	clock     ports.Clock
	employees *EmployeeRepository
	mu        sync.Mutex
	turns     map[string][]domain.ConversationTurn // by employee, in insertion order
	nextID    int64
}

var _ ports.ConversationRepository = (*ConversationRepository)(nil)

// NewConversationRepository returns an empty conversation log. Turns of
// employees unknown to employees are rejected with ErrNotFound, like the
// foreign key of the PostgreSQL table; nil disables that check. A turn
// without a time is stamped from clock (the system clock when nil).
func NewConversationRepository(employees *EmployeeRepository, clock ports.Clock) *ConversationRepository {
	if clock == nil {
		clock = ports.SystemClock{}
	}
	return &ConversationRepository{clock: clock, employees: employees, turns: make(map[string][]domain.ConversationTurn)}
}

// AppendTurns implements ports.ConversationRepository. Only user and
// assistant turns are accepted. Content is stored cleaned by
// domain.CleanText, as PostgreSQL would have to. Either every turn is
// stored or none.
func (r *ConversationRepository) AppendTurns(ctx context.Context, turns ...domain.ConversationTurn) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := r.clock.Now()
	for i, t := range turns {
		if err := r.validate(ctx, t); err != nil {
			return fmt.Errorf("memory: append conversation turn %d: %w", i, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range turns {
		if t.At.IsZero() {
			t.At = now
		}
		t.Content = sanitize.Text(t.Content)
		r.nextID++
		t.ID = r.nextID
		r.turns[t.EmployeeID] = append(r.turns[t.EmployeeID], t)
	}
	return nil
}

func (r *ConversationRepository) validate(ctx context.Context, t domain.ConversationTurn) error {
	if t.Role != domain.ChatRoleUser && t.Role != domain.ChatRoleAssistant {
		return fmt.Errorf("role %q is neither user nor assistant", t.Role)
	}
	if t.EmployeeID == "" {
		return fmt.Errorf("%w: empty employee id", ports.ErrNotFound)
	}
	if r.employees != nil {
		if _, err := r.employees.Get(ctx, t.EmployeeID); err != nil {
			return err
		}
	}
	return nil
}

// RecentTurns implements ports.ConversationRepository. Turns are ordered by
// time, ties broken by insertion order. A limit of zero or less means no
// limit.
func (r *ConversationRepository) RecentTurns(ctx context.Context, employeeID string, since time.Time, limit int) ([]domain.ConversationTurn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	out := make([]domain.ConversationTurn, 0)
	for _, t := range r.turns[employeeID] {
		if !t.At.Before(since) {
			out = append(out, t)
		}
	}
	r.mu.Unlock()
	slices.SortFunc(out, func(a, b domain.ConversationTurn) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID))
	})
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// Purge implements ports.ConversationRepository: turns whose At is before
// cutoff are removed.
func (r *ConversationRepository) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for id, turns := range r.turns {
		kept := slices.DeleteFunc(turns, func(t domain.ConversationTurn) bool { return t.At.Before(cutoff) })
		n += int64(len(turns) - len(kept))
		if len(kept) == 0 {
			delete(r.turns, id)
		} else {
			r.turns[id] = kept
		}
	}
	return n, nil
}
