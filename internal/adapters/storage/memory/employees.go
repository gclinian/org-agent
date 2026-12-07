package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// EmployeeRepository is an in-memory ports.EmployeeRepository. It is safe
// for concurrent use.
type EmployeeRepository struct {
	mu         sync.Mutex
	employees  map[string]domain.Employee
	identities []domain.Identity // in binding order, oldest first
}

var _ ports.EmployeeRepository = (*EmployeeRepository)(nil)

// NewEmployeeRepository returns an empty directory.
func NewEmployeeRepository() *EmployeeRepository {
	return &EmployeeRepository{employees: make(map[string]domain.Employee)}
}

// Upsert inserts or replaces an employee. It is meant for seeding.
func (r *EmployeeRepository) Upsert(e domain.Employee) error {
	if e.ID == "" {
		return errors.New("memory: upsert employee: empty id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.employees[e.ID] = cloneEmployee(e)
	return nil
}

// Get implements ports.EmployeeRepository.
func (r *EmployeeRepository) Get(ctx context.Context, id string) (*domain.Employee, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.employees[id]
	if !ok {
		return nil, fmt.Errorf("memory: employee %s: %w", id, ports.ErrNotFound)
	}
	e = cloneEmployee(e)
	return &e, nil
}

// FindByIdentity implements ports.EmployeeRepository.
func (r *EmployeeRepository) FindByIdentity(ctx context.Context, channel domain.ChannelType, externalUserID string) (*domain.Employee, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.identities {
		if id.Channel != channel || id.ExternalUserID != externalUserID {
			continue
		}
		e, ok := r.employees[id.EmployeeID]
		if !ok || !e.Active {
			break
		}
		e = cloneEmployee(e)
		return &e, nil
	}
	return nil, fmt.Errorf("memory: no active employee for %s account: %w", channel, ports.ErrNotFound)
}

// ListSubordinates implements ports.EmployeeRepository. The walk goes
// through inactive employees (their active reports are still listed) and is
// safe against cycles. Names are ordered by byte value (code point order),
// ties broken by ID.
func (r *EmployeeRepository) ListSubordinates(ctx context.Context, managerID string) ([]domain.Employee, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	children := make(map[string][]string, len(r.employees))
	for _, e := range r.employees {
		if e.ManagerID != "" {
			children[e.ManagerID] = append(children[e.ManagerID], e.ID)
		}
	}
	visited := map[string]bool{managerID: true}
	queue := []string{managerID}
	out := make([]domain.Employee, 0)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, child := range children[id] {
			if visited[child] {
				continue
			}
			visited[child] = true
			queue = append(queue, child)
			if e := r.employees[child]; e.Active {
				out = append(out, cloneEmployee(e))
			}
		}
	}
	slices.SortFunc(out, func(a, b domain.Employee) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// ListIdentities implements ports.EmployeeRepository.
func (r *EmployeeRepository) ListIdentities(ctx context.Context, employeeID string) ([]domain.Identity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.Identity, 0)
	for _, id := range r.identities {
		if id.EmployeeID == employeeID {
			out = append(out, id)
		}
	}
	return out, nil
}

// BindIdentity implements ports.EmployeeRepository. Re-binding an identity
// that is already bound exactly so changes nothing (it keeps its position in
// ListIdentities); any other binding counts as a new, youngest binding.
func (r *EmployeeRepository) BindIdentity(ctx context.Context, identity domain.Identity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if identity.Channel == "" || identity.ExternalUserID == "" {
		return errors.New("memory: bind identity: channel and external user id are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.employees[identity.EmployeeID]; !ok {
		return fmt.Errorf("memory: bind identity to employee %s: %w", identity.EmployeeID, ports.ErrNotFound)
	}
	if slices.ContainsFunc(r.identities, func(b domain.Identity) bool { return b == identity }) {
		return nil
	}
	r.identities = slices.DeleteFunc(r.identities, func(b domain.Identity) bool {
		sameAccount := b.Channel == identity.Channel && b.ExternalUserID == identity.ExternalUserID
		sameSlot := b.Channel == identity.Channel && b.EmployeeID == identity.EmployeeID
		return sameAccount || sameSlot
	})
	r.identities = append(r.identities, identity)
	return nil
}
