package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// ConversationRepository is the PostgreSQL ports.ConversationRepository
// over the conversation_turns table.
type ConversationRepository struct {
	pool  *pgxpool.Pool
	clock ports.Clock
}

var _ ports.ConversationRepository = (*ConversationRepository)(nil)

// NewConversationRepository returns a conversation log on pool. A turn
// without a time is stamped from the WithClock option (the system clock by
// default).
func NewConversationRepository(pool *pgxpool.Pool, opts ...Option) *ConversationRepository {
	o := buildOptions(opts)
	return &ConversationRepository{pool: pool, clock: o.clock}
}

// AppendTurns implements ports.ConversationRepository. The turns are stored
// in one transaction, in order, so their IDs follow the given order.
// Content is stored cleaned by domain.CleanText, since PostgreSQL rejects
// NUL and invalid UTF-8. Only
// user and assistant turns are accepted; a turn of an unknown employee is
// ErrNotFound. Either every turn is stored or none.
func (r *ConversationRepository) AppendTurns(ctx context.Context, turns ...domain.ConversationTurn) error {
	if len(turns) == 0 {
		return ctx.Err()
	}
	now := r.clock.Now()
	for i := range turns {
		if err := validateTurn(turns[i]); err != nil {
			return fmt.Errorf("postgres: append conversation turn %d: %w", i, err)
		}
	}
	err := inTx(ctx, r.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		for _, t := range turns {
			at := t.At
			if at.IsZero() {
				at = now
			}
			batch.Queue(`INSERT INTO conversation_turns (employee_id, role, content, created_at) VALUES ($1, $2, $3, $4)`,
				t.EmployeeID, string(t.Role), sanitize.Text(t.Content), at)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
	if err != nil {
		if pgCode(err) == codeForeignKeyViolation {
			err = fmt.Errorf("%w: unknown employee", ports.ErrNotFound)
		}
		return fmt.Errorf("postgres: append conversation turns of %s: %w", turns[0].EmployeeID, err)
	}
	return nil
}

// validateTurn checks what the schema would reject anyway, with a clearer
// message.
func validateTurn(t domain.ConversationTurn) error {
	if t.EmployeeID == "" {
		return fmt.Errorf("%w: empty employee id", ports.ErrNotFound)
	}
	if t.Role != domain.ChatRoleUser && t.Role != domain.ChatRoleAssistant {
		return fmt.Errorf("role %q is neither user nor assistant", t.Role)
	}
	return nil
}

// RecentTurns implements ports.ConversationRepository. Turns are ordered by
// time, ties broken by insertion order. A limit of zero or less means no
// limit.
func (r *ConversationRepository) RecentTurns(ctx context.Context, employeeID string, since time.Time, limit int) ([]domain.ConversationTurn, error) {
	var lim any
	if limit > 0 {
		lim = limit
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, employee_id, role, content, created_at FROM (
			SELECT id, employee_id, role, content, created_at
			FROM conversation_turns
			WHERE employee_id = $1 AND created_at >= $2
			ORDER BY created_at DESC, id DESC
			LIMIT $3
		) AS latest
		ORDER BY created_at, id`, employeeID, since, lim)
	if err != nil {
		return nil, fmt.Errorf("postgres: recent conversation turns of %s: %w", employeeID, err)
	}
	turns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.ConversationTurn, error) {
		var (
			t    domain.ConversationTurn
			role string
		)
		if err := row.Scan(&t.ID, &t.EmployeeID, &role, &t.Content, &t.At); err != nil {
			return t, err
		}
		t.Role = domain.ChatRole(role)
		t.At = utc(t.At)
		return t, nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: recent conversation turns of %s: %w", employeeID, err)
	}
	return turns, nil
}

// Purge implements ports.ConversationRepository: turns created before
// cutoff are deleted.
func (r *ConversationRepository) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM conversation_turns WHERE created_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("postgres: purge conversation turns: %w", err)
	}
	return tag.RowsAffected(), nil
}
