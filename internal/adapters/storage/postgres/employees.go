package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// EmployeeRepository is the PostgreSQL ports.EmployeeRepository over the
// employees and employee_identities tables.
type EmployeeRepository struct {
	pool *pgxpool.Pool
}

var _ ports.EmployeeRepository = (*EmployeeRepository)(nil)

// NewEmployeeRepository returns an employee directory on pool.
func NewEmployeeRepository(pool *pgxpool.Pool) *EmployeeRepository {
	return &EmployeeRepository{pool: pool}
}

// employeeColumns is the column list of scanEmployee, qualified with "e".
const employeeColumns = `e.id, e.name, e.aliases, e.role, e.title, e.department, e.email,
	COALESCE(e.manager_id, ''), e.active`

func scanEmployee(row pgx.Row) (domain.Employee, error) {
	var (
		e       domain.Employee
		role    string
		aliases []string
	)
	if err := row.Scan(&e.ID, &e.Name, &aliases, &role, &e.Title, &e.Department, &e.Email, &e.ManagerID, &e.Active); err != nil {
		return domain.Employee{}, err
	}
	e.Role = domain.Role(role)
	if len(aliases) > 0 {
		e.Aliases = aliases
	}
	return e, nil
}

// Get implements ports.EmployeeRepository.
func (r *EmployeeRepository) Get(ctx context.Context, id string) (*domain.Employee, error) {
	e, err := scanEmployee(r.pool.QueryRow(ctx, `SELECT `+employeeColumns+` FROM employees e WHERE e.id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("postgres: get employee %s: %w", id, notFound(err))
	}
	return &e, nil
}

// FindByIdentity implements ports.EmployeeRepository.
func (r *EmployeeRepository) FindByIdentity(ctx context.Context, channel domain.ChannelType, externalUserID string) (*domain.Employee, error) {
	e, err := scanEmployee(r.pool.QueryRow(ctx, `
		SELECT `+employeeColumns+`
		FROM employee_identities i JOIN employees e ON e.id = i.employee_id
		WHERE i.channel_type = $1 AND i.external_user_id = $2 AND e.active`,
		string(channel), externalUserID))
	if err != nil {
		return nil, fmt.Errorf("postgres: find active employee by %s account: %w", channel, notFound(err))
	}
	return &e, nil
}

// ListSubordinates implements ports.EmployeeRepository. The recursive walk
// goes through inactive employees (their active reports are still listed)
// and terminates on cycles. Names are ordered by code point, ties broken by
// ID.
func (r *EmployeeRepository) ListSubordinates(ctx context.Context, managerID string) ([]domain.Employee, error) {
	rows, err := r.pool.Query(ctx, `
		WITH RECURSIVE below (id) AS (
			SELECT id FROM employees WHERE manager_id = $1
			UNION -- not UNION ALL: discarding revisited ids ends cycles
			SELECT e.id FROM employees e JOIN below b ON e.manager_id = b.id
		)
		SELECT `+employeeColumns+`
		FROM employees e JOIN below b ON b.id = e.id
		WHERE e.active AND e.id <> $1
		ORDER BY e.name COLLATE "C", e.id COLLATE "C"`, managerID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list subordinates of %s: %w", managerID, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Employee, error) {
		return scanEmployee(row)
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list subordinates of %s: %w", managerID, err)
	}
	return out, nil
}

// ListIdentities implements ports.EmployeeRepository.
func (r *EmployeeRepository) ListIdentities(ctx context.Context, employeeID string) ([]domain.Identity, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT employee_id, channel_type, external_user_id
		FROM employee_identities WHERE employee_id = $1
		ORDER BY binding_seq`, employeeID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list identities of %s: %w", employeeID, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Identity, error) {
		var (
			id      domain.Identity
			channel string
		)
		err := row.Scan(&id.EmployeeID, &channel, &id.ExternalUserID)
		id.Channel = domain.ChannelType(channel)
		return id, err
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list identities of %s: %w", employeeID, err)
	}
	return out, nil
}

// bindAttempts bounds BindIdentity's retries in the unlikely case that a
// concurrent bind still wins the race (an advisory-lock hash collision).
const bindAttempts = 3

// BindIdentity implements ports.EmployeeRepository. Re-binding an identity
// that is already bound exactly so changes nothing (it keeps its position
// in ListIdentities); any other binding counts as a new, youngest binding.
func (r *EmployeeRepository) BindIdentity(ctx context.Context, identity domain.Identity) error {
	if identity.Channel == "" || identity.ExternalUserID == "" {
		return errors.New("postgres: bind identity: channel and external user id are required")
	}
	var err error
	for range bindAttempts {
		err = inTx(ctx, r.pool, func(tx pgx.Tx) error { return bindIdentity(ctx, tx, identity) })
		if code := pgCode(err); code != codeUniqueViolation && code != codeDeadlockDetected {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("postgres: bind %s account to employee %s: %w", identity.Channel, identity.EmployeeID, err)
	}
	return nil
}

// bindLockClass is the first key of the transaction-scoped advisory locks
// that serialise concurrent binds of one account or one employee slot.
const bindLockClass = 0x6f726762 // "orgb"

func bindIdentity(ctx context.Context, tx pgx.Tx, id domain.Identity) error {
	// Serialise with every concurrent bind touching the same account or the
	// same (employee, channel) slot, so the delete-then-insert below cannot
	// trip over the unique constraints. Locks are taken in a fixed order to
	// avoid deadlocks.
	keys := []string{
		fmt.Sprintf("account %q %q", id.Channel, id.ExternalUserID),
		fmt.Sprintf("slot %q %q", id.Channel, id.EmployeeID),
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext(current_schema() || ':' || $2))`,
			int32(bindLockClass), k); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
	}
	// FOR KEY SHARE keeps the employee from being deleted until commit.
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM employees WHERE id = $1 FOR KEY SHARE`, id.EmployeeID).Scan(&one)
	if err != nil {
		return notFound(err)
	}
	var bound bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM employee_identities
		               WHERE channel_type = $1 AND external_user_id = $2 AND employee_id = $3)`,
		string(id.Channel), id.ExternalUserID, id.EmployeeID).Scan(&bound)
	if err != nil || bound {
		return err
	}
	// Free both the account and the employee's slot on this channel.
	if _, err := tx.Exec(ctx, `
		DELETE FROM employee_identities
		WHERE channel_type = $1 AND (external_user_id = $2 OR employee_id = $3)`,
		string(id.Channel), id.ExternalUserID, id.EmployeeID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO employee_identities (channel_type, external_user_id, employee_id) VALUES ($1, $2, $3)`,
		string(id.Channel), id.ExternalUserID, id.EmployeeID)
	return err
}
