package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Calendar is the mock ports.CalendarGateway backed by the mock_meetings
// table.
type Calendar struct {
	pool  *pgxpool.Pool
	clock ports.Clock
}

var _ ports.CalendarGateway = (*Calendar)(nil)

// NewCalendar returns the mock calendar on pool. A missing CreatedAt is
// stamped from the WithClock option (the system clock by default).
func NewCalendar(pool *pgxpool.Pool, opts ...Option) *Calendar {
	o := buildOptions(opts)
	return &Calendar{pool: pool, clock: o.clock}
}

const meetingColumns = `id, owner_id, title, starts_at, ends_at, attendees, location, agenda, source,
	task_id, idempotency_key, created_at`

func scanMeeting(row pgx.Row) (domain.Meeting, error) {
	var (
		m         domain.Meeting
		source    string
		attendees []string
	)
	err := row.Scan(&m.ID, &m.OwnerID, &m.Title, &m.Start, &m.End, &attendees, &m.Location, &m.Agenda,
		&source, &m.TaskID, &m.IdempotencyKey, &m.CreatedAt)
	if err != nil {
		return domain.Meeting{}, err
	}
	m.Source = domain.MeetingSource(source)
	if len(attendees) > 0 {
		m.Attendees = attendees
	}
	m.Start, m.End, m.CreatedAt = utc(m.Start), utc(m.End), utc(m.CreatedAt)
	return m, nil
}

// ListMeetings implements ports.CalendarGateway. Meetings are ordered by
// start time, ties broken by end time and then ID.
func (c *Calendar) ListMeetings(ctx context.Context, ownerID string, from, to time.Time) ([]domain.Meeting, error) {
	rows, err := c.pool.Query(ctx, `
		SELECT `+meetingColumns+` FROM mock_meetings
		WHERE owner_id = $1 AND starts_at < $3 AND ends_at > $2
		ORDER BY starts_at, ends_at, id COLLATE "C"`, ownerID, from, to)
	if err != nil {
		return nil, fmt.Errorf("postgres: list meetings of %s: %w", ownerID, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Meeting, error) {
		return scanMeeting(row)
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list meetings of %s: %w", ownerID, err)
	}
	return out, nil
}

// CreateMeeting implements ports.CalendarGateway. Text a model chose is
// cleaned first (sanitize.Meeting), since PostgreSQL rejects NUL and invalid
// UTF-8. An empty Source becomes agent. A meeting without an owner, or whose End is not after its Start,
// is rejected; so is an explicit ID that already exists (ErrConflict).
// Concurrent creates with one idempotency key are arbitrated by a unique
// index: exactly one of them reports created.
func (c *Calendar) CreateMeeting(ctx context.Context, m domain.Meeting) (domain.Meeting, bool, error) {
	if m.OwnerID == "" {
		return domain.Meeting{}, false, errors.New("postgres: create meeting: owner is required")
	}
	if !m.End.After(m.Start) {
		return domain.Meeting{}, false, fmt.Errorf("postgres: create meeting: end %v is not after start %v", m.End, m.Start)
	}
	m = sanitize.Meeting(m)
	if m.Source == "" {
		m.Source = domain.MeetingSourceAgent
	}
	if m.ID == "" {
		m.ID = domain.NewID()
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = c.clock.Now()
	}
	attendees := m.Attendees
	if attendees == nil {
		attendees = []string{}
	}

	const insert = `
		INSERT INTO mock_meetings (id, owner_id, title, starts_at, ends_at, attendees, location, agenda,
			source, task_id, idempotency_key, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (idempotency_key) WHERE idempotency_key <> '' DO NOTHING
		RETURNING ` + meetingColumns
	// The loop only repeats in the theoretical case that the meeting holding
	// the key disappears between the insert and the lookup.
	for range 3 {
		got, err := scanMeeting(c.pool.QueryRow(ctx, insert, m.ID, m.OwnerID, m.Title, m.Start, m.End, attendees,
			m.Location, m.Agenda, string(m.Source), m.TaskID, m.IdempotencyKey, m.CreatedAt))
		if err == nil {
			return got, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			if pgCode(err) == codeUniqueViolation {
				err = fmt.Errorf("%w: id already exists", ports.ErrConflict)
			}
			return domain.Meeting{}, false, fmt.Errorf("postgres: create meeting %s: %w", m.ID, err)
		}
		existing, err := scanMeeting(c.pool.QueryRow(ctx,
			`SELECT `+meetingColumns+` FROM mock_meetings WHERE idempotency_key = $1`, m.IdempotencyKey))
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return domain.Meeting{}, false, fmt.Errorf("postgres: create meeting: load meeting with idempotency key: %w", err)
		}
		return existing, false, nil
	}
	return domain.Meeting{}, false, fmt.Errorf("postgres: create meeting %s: idempotency key kept changing: %w", m.ID, ports.ErrConflict)
}
