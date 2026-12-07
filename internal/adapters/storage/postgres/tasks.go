package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/sanitize"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// TaskRepository is the PostgreSQL ports.TaskRepository over the tasks and
// task_events tables.
type TaskRepository struct {
	pool  *pgxpool.Pool
	clock ports.Clock
}

var _ ports.TaskRepository = (*TaskRepository)(nil)

// NewTaskRepository returns a task repository on pool.
func NewTaskRepository(pool *pgxpool.Pool, opts ...Option) *TaskRepository {
	o := buildOptions(opts)
	return &TaskRepository{pool: pool, clock: o.clock}
}

// taskColumns is the column list every task query selects, in scanTask order.
const taskColumns = `id, COALESCE(dedup_key, ''), title, instructions, original_request, assigner_id, assignee_id,
	source_channel, status, revision, draft, feedback, transcript, result, failure_reason, attempt,
	lease_expires_at, card_delivered_revision, report_delivered_at, closure_notified_at, delivery_failed_since,
	delivery_failures, closure_claimed_until, created_at, updated_at, closed_at`

// scanTask reads one row of taskColumns.
func scanTask(row pgx.Row) (*domain.Task, error) {
	var (
		t                                   domain.Task
		draft, feedback, transcript, result []byte
		lease, reportDelivered, closed      *time.Time
		closureNotified, deliveryFailed     *time.Time
		closureClaimed                      *time.Time
		sourceChannel, status               string
	)
	err := row.Scan(&t.ID, &t.DedupKey, &t.Title, &t.Instructions, &t.OriginalRequest, &t.AssignerID, &t.AssigneeID,
		&sourceChannel, &status, &t.Revision, &draft, &feedback, &transcript, &result, &t.FailureReason, &t.Attempt,
		&lease, &t.CardDeliveredRevision, &reportDelivered, &closureNotified, &deliveryFailed,
		&t.DeliveryFailures, &closureClaimed, &t.CreatedAt, &t.UpdatedAt, &closed)
	if err != nil {
		return nil, err
	}
	t.SourceChannel = domain.ChannelType(sourceChannel)
	t.Status = domain.TaskStatus(status)
	if draft != nil {
		t.Draft = new(domain.Draft)
		if err := json.Unmarshal(draft, t.Draft); err != nil {
			return nil, fmt.Errorf("decode draft of task %s: %w", t.ID, err)
		}
	}
	if err := unmarshalList(feedback, &t.Feedback); err != nil {
		return nil, fmt.Errorf("decode feedback of task %s: %w", t.ID, err)
	}
	if err := unmarshalList(transcript, &t.Transcript); err != nil {
		return nil, fmt.Errorf("decode transcript of task %s: %w", t.ID, err)
	}
	if result != nil {
		t.Result = new(domain.TaskResult)
		if err := json.Unmarshal(result, t.Result); err != nil {
			return nil, fmt.Errorf("decode result of task %s: %w", t.ID, err)
		}
	}
	t.LeaseExpiresAt = utcPtr(lease)
	t.ReportDeliveredAt = utcPtr(reportDelivered)
	t.ClosureNotifiedAt = utcPtr(closureNotified)
	t.DeliveryFailedSince = utcPtr(deliveryFailed)
	t.ClosureClaimedUntil = utcPtr(closureClaimed)
	t.ClosedAt = utcPtr(closed)
	t.CreatedAt = utc(t.CreatedAt)
	t.UpdatedAt = utc(t.UpdatedAt)
	return &t, nil
}

// unmarshalList decodes a JSON array column; NULL or an empty array leaves
// *dst nil.
func unmarshalList[T any](data []byte, dst *[]T) error {
	*dst = nil
	if len(data) == 0 {
		return nil
	}
	var v []T
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if len(v) > 0 {
		*dst = v
	}
	return nil
}

// marshalList encodes a slice as a JSON array; nil becomes [].
func marshalList[T any](v []T) ([]byte, error) {
	if len(v) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(v)
}

// marshalOptional encodes *v as JSON, or returns nil (SQL NULL) for nil.
func marshalOptional[T any](v *T) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

// Create implements ports.TaskRepository. An empty ID is replaced by a new
// UUID, a zero CreatedAt by the current time, a zero UpdatedAt by CreatedAt
// and an empty Status by DISPATCHED; DeliveryFailures is made consistent
// with DeliveryFailedSince (see normalizeDeliveryFailures) and user and model
// text is cleaned (package sanitize), since PostgreSQL rejects NUL and
// invalid UTF-8; the stored values are written back into *task. A task
// whose ID already exists is an ErrConflict.
func (r *TaskRepository) Create(ctx context.Context, task *domain.Task) (bool, error) {
	if task == nil {
		return false, errors.New("postgres: create task: nil task")
	}
	t := *sanitize.Task(task)
	normalizeDeliveryFailures(&t)
	if t.ID == "" {
		t.ID = domain.NewID()
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = r.clock.Now()
	}
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = t.CreatedAt
	}
	if t.Status == "" {
		t.Status = domain.StatusDispatched
	}
	draft, err := marshalOptional(t.Draft)
	if err != nil {
		return false, fmt.Errorf("postgres: create task %s: encode draft: %w", t.ID, err)
	}
	result, err := marshalOptional(t.Result)
	if err != nil {
		return false, fmt.Errorf("postgres: create task %s: encode result: %w", t.ID, err)
	}
	feedback, err := marshalList(t.Feedback)
	if err != nil {
		return false, fmt.Errorf("postgres: create task %s: encode feedback: %w", t.ID, err)
	}
	transcript, err := marshalList(t.Transcript)
	if err != nil {
		return false, fmt.Errorf("postgres: create task %s: encode transcript: %w", t.ID, err)
	}

	const insert = `
		INSERT INTO tasks (id, dedup_key, title, instructions, original_request, assigner_id, assignee_id,
			source_channel, status, revision, draft, feedback, transcript, result, failure_reason, attempt,
			lease_expires_at, card_delivered_revision, report_delivered_at, closure_notified_at, delivery_failed_since,
			delivery_failures, closure_claimed_until, created_at, updated_at, closed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23,
			$24, $25, $26)
		ON CONFLICT (dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING`
	args := []any{t.ID, nullString(t.DedupKey), t.Title, t.Instructions, t.OriginalRequest, t.AssignerID, t.AssigneeID,
		string(t.SourceChannel), string(t.Status), t.Revision, draft, feedback, transcript, result, t.FailureReason, t.Attempt,
		t.LeaseExpiresAt, t.CardDeliveredRevision, t.ReportDeliveredAt, t.ClosureNotifiedAt, t.DeliveryFailedSince,
		t.DeliveryFailures, t.ClosureClaimedUntil, t.CreatedAt, t.UpdatedAt, t.ClosedAt}

	// The loop only repeats in the theoretical case that the task holding
	// the key disappears between the insert and the lookup.
	for range 3 {
		tag, err := r.pool.Exec(ctx, insert, args...)
		if err != nil {
			if pgCode(err) == codeUniqueViolation {
				return false, fmt.Errorf("postgres: create task %s: %w: id already exists", t.ID, ports.ErrConflict)
			}
			return false, fmt.Errorf("postgres: create task %s: %w", t.ID, err)
		}
		if tag.RowsAffected() == 1 {
			*task = t
			return true, nil
		}
		existing, err := scanTask(r.pool.QueryRow(ctx,
			`SELECT `+taskColumns+` FROM tasks WHERE dedup_key = $1`, t.DedupKey))
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("postgres: create task: load task with dedup key %q: %w", t.DedupKey, err)
		}
		*task = *existing
		return false, nil
	}
	return false, fmt.Errorf("postgres: create task %s: dedup key %q kept changing: %w", t.ID, t.DedupKey, ports.ErrConflict)
}

// Get implements ports.TaskRepository.
func (r *TaskRepository) Get(ctx context.Context, id string) (*domain.Task, error) {
	t, err := scanTask(r.pool.QueryRow(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("postgres: get task %s: %w", id, notFound(err))
	}
	return t, nil
}

// lockStatus locks the task row for the rest of tx and returns its status,
// or ports.ErrNotFound.
func lockStatus(ctx context.Context, tx pgx.Tx, id string) (domain.TaskStatus, error) {
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM tasks WHERE id = $1 FOR UPDATE`, id).Scan(&status); err != nil {
		return "", notFound(err)
	}
	return domain.TaskStatus(status), nil
}

// insertEvent appends ev to the audit log within q. The type, actor and
// payload are cleaned first (sanitize.TaskEvent).
func insertEvent(ctx context.Context, q execer, ev domain.TaskEvent) error {
	ev = sanitize.TaskEvent(ev)
	_, err := q.Exec(ctx, `
		INSERT INTO task_events (task_id, type, from_status, to_status, actor, payload, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		ev.TaskID, ev.Type, string(ev.From), string(ev.To), ev.Actor, nullJSON(ev.Payload), ev.CreatedAt)
	return err
}

// nullJSON passes a raw JSON document, or NULL when it is empty.
func nullJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

// Transition implements ports.TaskRepository. The row is locked, then
// updated by a single statement whose WHERE clause carries every
// precondition; the optional event is written in the same transaction.
// An empty From list never matches (ErrConflict). DeliveryFailedSince and
// DeliveryFailures are cleared only when the status changes: a failed
// delivery belongs to the state it was attempted in. User and model text of
// the patch is cleaned first (package sanitize).
func (r *TaskRepository) Transition(ctx context.Context, tr ports.TaskTransition) (*domain.Task, error) {
	p := tr.Patch
	draft, err := marshalOptional(sanitize.Draft(p.Draft))
	if err != nil {
		return nil, fmt.Errorf("postgres: transition task %s: encode draft: %w", tr.TaskID, err)
	}
	result, err := marshalOptional(sanitize.Result(p.Result))
	if err != nil {
		return nil, fmt.Errorf("postgres: transition task %s: encode result: %w", tr.TaskID, err)
	}
	var feedback []byte
	if p.AppendFeedback != nil {
		if feedback, err = json.Marshal([]domain.Feedback{sanitize.Feedback(*p.AppendFeedback)}); err != nil {
			return nil, fmt.Errorf("postgres: transition task %s: encode feedback: %w", tr.TaskID, err)
		}
	}
	var transcript []byte
	if p.SetTranscript {
		if transcript, err = marshalList(sanitize.Transcript(p.Transcript)); err != nil {
			return nil, fmt.Errorf("postgres: transition task %s: encode transcript: %w", tr.TaskID, err)
		}
	}
	var failure any
	if p.FailureReason != nil {
		failure = sanitize.Text(*p.FailureReason)
	}
	var expectRevision, expectAttempt any
	if tr.ExpectRevision != nil {
		expectRevision = *tr.ExpectRevision
	}
	if tr.ExpectAttempt != nil {
		expectAttempt = *tr.ExpectAttempt
	}

	const update = `
		UPDATE tasks SET
			status           = @to,
			draft            = COALESCE(@draft::jsonb, draft),
			revision         = revision + CASE WHEN @bump_revision THEN 1 ELSE 0 END,
			feedback         = CASE WHEN @feedback::jsonb IS NULL THEN feedback ELSE feedback || @feedback::jsonb END,
			transcript       = CASE WHEN @set_transcript THEN @transcript::jsonb ELSE transcript END,
			result           = COALESCE(@result::jsonb, result),
			failure_reason   = COALESCE(@failure_reason::text, failure_reason),
			attempt          = CASE WHEN @reset_attempt THEN 0 WHEN @bump_attempt THEN attempt + 1 ELSE attempt END,
			lease_expires_at = CASE WHEN @to = 'IN_PROGRESS' THEN lease_expires_at END,
			-- On the right-hand side, status is still the current value.
			delivery_failed_since = CASE WHEN status = @to THEN delivery_failed_since END,
			delivery_failures     = CASE WHEN status = @to THEN delivery_failures ELSE 0 END,
			updated_at       = @now,
			closed_at        = CASE WHEN @terminal THEN @now ELSE closed_at END
		WHERE id = @id
		  AND status = ANY(@from::text[])
		  AND (@expect_revision::int IS NULL OR revision = @expect_revision::int)
		  AND (@expect_attempt::int IS NULL OR attempt = @expect_attempt::int)
		RETURNING ` + taskColumns
	args := pgx.NamedArgs{
		"id": tr.TaskID, "to": string(tr.To), "from": statusStrings(tr.From),
		"draft": draft, "bump_revision": p.BumpRevision, "feedback": feedback,
		"set_transcript": p.SetTranscript, "transcript": transcript, "result": result,
		"failure_reason": failure, "reset_attempt": p.ResetAttempt, "bump_attempt": p.BumpAttempt,
		"now": tr.Now, "terminal": tr.To.Terminal(),
		"expect_revision": expectRevision, "expect_attempt": expectAttempt,
	}

	var out *domain.Task
	err = inTx(ctx, r.pool, func(tx pgx.Tx) error {
		from, err := lockStatus(ctx, tx, tr.TaskID)
		if err != nil {
			return err
		}
		out, err = scanTask(tx.QueryRow(ctx, update, args))
		if errors.Is(err, pgx.ErrNoRows) {
			return describeConflict(from, tr)
		}
		if err != nil {
			return err
		}
		if tr.Event == nil {
			return nil
		}
		ev := *tr.Event
		ev.TaskID, ev.From, ev.To, ev.CreatedAt = tr.TaskID, from, tr.To, tr.Now
		if err := insertEvent(ctx, tx, ev); err != nil {
			return fmt.Errorf("append event: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: transition task %s to %s: %w", tr.TaskID, tr.To, err)
	}
	return out, nil
}

// describeConflict explains which precondition of tr failed.
func describeConflict(current domain.TaskStatus, tr ports.TaskTransition) error {
	for _, s := range tr.From {
		if s == current {
			return fmt.Errorf("%w: revision or attempt precondition failed", ports.ErrConflict)
		}
	}
	return fmt.Errorf("%w: status %s not in %v", ports.ErrConflict, current, tr.From)
}

func statusStrings(statuses []domain.TaskStatus) []string {
	out := make([]string, len(statuses))
	for i, s := range statuses {
		out[i] = string(s)
	}
	return out
}

// claimPayload is the payload of the task.claimed event.
type claimPayload struct {
	Attempt        int       `json:"attempt"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
}

// Claim implements ports.TaskRepository. The task.claimed event is recorded
// with actor ActorAgent and the new attempt and lease as payload; the
// task's UpdatedAt becomes now.
func (r *TaskRepository) Claim(ctx context.Context, taskID string, now time.Time, lease time.Duration) (*domain.Task, error) {
	until := now.Add(lease)
	const claim = `
		UPDATE tasks SET
			status = 'IN_PROGRESS', attempt = attempt + 1, lease_expires_at = $2, updated_at = $3
		WHERE id = $1
		  AND (status IN ('DISPATCHED', 'REVISING')
		       OR (status = 'IN_PROGRESS' AND lease_expires_at IS NOT NULL AND lease_expires_at <= $3))
		RETURNING ` + taskColumns
	var out *domain.Task
	err := inTx(ctx, r.pool, func(tx pgx.Tx) error {
		from, err := lockStatus(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out, err = scanTask(tx.QueryRow(ctx, claim, taskID, until, now))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: task is %s and not claimable", ports.ErrConflict, from)
		}
		if err != nil {
			return err
		}
		payload, err := json.Marshal(claimPayload{Attempt: out.Attempt, LeaseExpiresAt: until.UTC()})
		if err != nil {
			return fmt.Errorf("encode event payload: %w", err)
		}
		ev := domain.TaskEvent{
			TaskID: taskID, Type: domain.TaskEventClaimed, From: from, To: domain.StatusInProgress,
			Actor: domain.ActorAgent, Payload: payload, CreatedAt: now,
		}
		if err := insertEvent(ctx, tx, ev); err != nil {
			return fmt.Errorf("append event: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: claim task %s: %w", taskID, err)
	}
	return out, nil
}

// LatestAwaitingFeedback implements ports.TaskRepository. Ties on UpdatedAt
// are broken by the later CreatedAt, then the greater ID.
func (r *TaskRepository) LatestAwaitingFeedback(ctx context.Context, assigneeID string) (*domain.Task, error) {
	t, err := scanTask(r.pool.QueryRow(ctx, `
		SELECT `+taskColumns+` FROM tasks
		WHERE assignee_id = $1 AND status = 'REVISION_REQUESTED'
		ORDER BY updated_at DESC, created_at DESC, id COLLATE "C" DESC
		LIMIT 1`, assigneeID))
	if err != nil {
		return nil, fmt.Errorf("postgres: latest task of %s awaiting feedback: %w", assigneeID, notFound(err))
	}
	return t, nil
}

// MarkCardDelivered implements ports.TaskRepository. It returns ErrNotFound
// for an unknown task and does not change UpdatedAt.
func (r *TaskRepository) MarkCardDelivered(ctx context.Context, taskID string, revision int) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE tasks SET card_delivered_revision = GREATEST(card_delivered_revision, $2),
			delivery_failed_since = NULL, delivery_failures = 0
		WHERE id = $1`,
		taskID, revision)
	if err != nil {
		return fmt.Errorf("postgres: mark card delivered on task %s: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: mark card delivered on task %s: %w", taskID, ports.ErrNotFound)
	}
	return nil
}

// MarkReportDelivered implements ports.TaskRepository. The first recorded
// time is kept; DeliveryFailedSince and DeliveryFailures are cleared even
// when it was already set, since a delivery just succeeded. It returns ErrNotFound for an unknown
// task and does not change UpdatedAt.
func (r *TaskRepository) MarkReportDelivered(ctx context.Context, taskID string, at time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE tasks SET report_delivered_at = COALESCE(report_delivered_at, $2),
			delivery_failed_since = NULL, delivery_failures = 0
		WHERE id = $1`,
		taskID, at)
	if err != nil {
		return fmt.Errorf("postgres: mark report delivered on task %s: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: mark report delivered on task %s: %w", taskID, ports.ErrNotFound)
	}
	return nil
}

// MarkClosureNotified implements ports.TaskRepository. The first recorded
// time is kept; DeliveryFailedSince, DeliveryFailures and the closure claim
// are cleared. It returns ErrNotFound
// for an unknown task and does not change UpdatedAt.
func (r *TaskRepository) MarkClosureNotified(ctx context.Context, taskID string, at time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE tasks SET closure_notified_at = COALESCE(closure_notified_at, $2),
			delivery_failed_since = NULL, delivery_failures = 0, closure_claimed_until = NULL
		WHERE id = $1`,
		taskID, at)
	if err != nil {
		return fmt.Errorf("postgres: mark closure notified on task %s: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: mark closure notified on task %s: %w", taskID, ports.ErrNotFound)
	}
	return nil
}

// RecordDeliveryFailure implements ports.TaskRepository in one atomic
// conditional statement, so concurrent failures on several replicas never
// overwrite the start of the failure run that was recorded first and none
// of them is lost from the count, and a failure is never counted against a
// task that has left the status and revision it belongs to (the row lock
// makes the condition re-checked against any concurrent transition). A
// failure that starts a new run (DeliveryFailedSince unset) counts as the
// first one, whatever a replica of the previous release left in
// delivery_failures. Only when nothing changed is the row looked up, to
// tell ErrNotFound from ErrConflict.
func (r *TaskRepository) RecordDeliveryFailure(ctx context.Context, taskID string, status domain.TaskStatus, revision int, at time.Time) (*domain.Task, error) {
	t, err := scanTask(r.pool.QueryRow(ctx, `
		UPDATE tasks SET
			delivery_failures     = CASE WHEN delivery_failed_since IS NULL THEN 1 ELSE delivery_failures + 1 END,
			delivery_failed_since = COALESCE(delivery_failed_since, $2),
			updated_at            = $2
		WHERE id = $1 AND status = $3 AND revision = $4
		RETURNING `+taskColumns, taskID, at, string(status), revision))
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("postgres: record delivery failure on task %s: %w", taskID, err)
	}
	var (
		cur    string
		curRev int
	)
	err = r.pool.QueryRow(ctx, `SELECT status, revision FROM tasks WHERE id = $1`, taskID).Scan(&cur, &curRev)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("postgres: record delivery failure on task %s: %w", taskID, ports.ErrNotFound)
	case err != nil:
		return nil, fmt.Errorf("postgres: record delivery failure on task %s: %w", taskID, err)
	default:
		return nil, fmt.Errorf("postgres: record delivery failure on task %s: failure of %s r%d, task is %s r%d: %w",
			taskID, status, revision, cur, curRev, ports.ErrConflict)
	}
}

// ReleaseClosure implements ports.TaskRepository with one compare-and-clear
// UPDATE. claimedUntil is compared at the microsecond precision the column
// stores (the driver truncates it the same way), so the value ClaimClosure
// returned always matches its own claim.
func (r *TaskRepository) ReleaseClosure(ctx context.Context, taskID string, claimedUntil time.Time) error {
	if _, err := r.pool.Exec(ctx, `
		UPDATE tasks SET closure_claimed_until = NULL
		WHERE id = $1 AND closure_claimed_until = $2`, taskID, claimedUntil); err != nil {
		return fmt.Errorf("postgres: release closure of task %s: %w", taskID, err)
	}
	return nil
}

// ClaimClosure implements ports.TaskRepository with one conditional UPDATE:
// of concurrent claims, the row lock lets exactly one through and the
// others re-check the condition against its result. A claim that ends at
// or before now has expired.
func (r *TaskRepository) ClaimClosure(ctx context.Context, taskID string, now time.Time, hold time.Duration) (*domain.Task, error) {
	t, err := scanTask(r.pool.QueryRow(ctx, `
		UPDATE tasks SET closure_claimed_until = $3
		WHERE id = $1
		  AND status IN ('COMPLETED', 'FAILED')
		  AND closure_notified_at IS NULL
		  AND (closure_claimed_until IS NULL OR closure_claimed_until <= $2)
		RETURNING `+taskColumns, taskID, now, now.Add(hold)))
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("postgres: claim closure of task %s: %w", taskID, err)
	}
	// Nothing was claimed; only explain why.
	var (
		status   string
		notified bool
		until    *time.Time
	)
	err = r.pool.QueryRow(ctx, `SELECT status, closure_notified_at IS NOT NULL, closure_claimed_until FROM tasks WHERE id = $1`,
		taskID).Scan(&status, &notified, &until)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("postgres: claim closure of task %s: %w", taskID, ports.ErrNotFound)
	case err != nil:
		return nil, fmt.Errorf("postgres: claim closure of task %s: %w", taskID, err)
	case !domain.TaskStatus(status).Terminal():
		return nil, fmt.Errorf("postgres: claim closure of task %s: status %s is not terminal: %w", taskID, status, ports.ErrConflict)
	case notified:
		return nil, fmt.Errorf("postgres: claim closure of task %s: already notified: %w", taskID, ports.ErrConflict)
	case until != nil:
		return nil, fmt.Errorf("postgres: claim closure of task %s: claimed until %v: %w", taskID, until.UTC(), ports.ErrConflict)
	default:
		return nil, fmt.Errorf("postgres: claim closure of task %s: %w", taskID, ports.ErrConflict)
	}
}

// normalizeDeliveryFailures makes a task about to be created satisfy the
// invariant of domain.Task: no failure count without a failure run, and a
// run of at least one failure.
func normalizeDeliveryFailures(t *domain.Task) {
	switch {
	case t.DeliveryFailedSince == nil:
		t.DeliveryFailures = 0
	case t.DeliveryFailures < 1:
		t.DeliveryFailures = 1
	}
}

// List implements ports.TaskRepository. "Newest first" means descending
// CreatedAt, ties broken by descending ID. A Limit of zero or less means no
// limit.
func (r *TaskRepository) List(ctx context.Context, filter ports.TaskFilter) ([]domain.Task, error) {
	var (
		where []string
		args  []any
	)
	add := func(cond string, arg any) {
		args = append(args, arg)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if filter.AssignerID != "" {
		add("assigner_id = ?", filter.AssignerID)
	}
	if filter.AssigneeID != "" {
		add("assignee_id = ?", filter.AssigneeID)
	}
	if len(filter.Statuses) > 0 {
		add("status = ANY(?::text[])", statusStrings(filter.Statuses))
	}
	var b strings.Builder
	b.WriteString("SELECT " + taskColumns + " FROM tasks")
	if len(where) > 0 {
		b.WriteString(" WHERE " + strings.Join(where, " AND "))
	}
	b.WriteString(` ORDER BY created_at DESC, id COLLATE "C" DESC`)
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		b.WriteString(" LIMIT $" + strconv.Itoa(len(args)))
	}

	rows, err := r.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: list tasks: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Task, error) {
		t, err := scanTask(row)
		if err != nil {
			return domain.Task{}, err
		}
		return *t, nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list tasks: %w", err)
	}
	return out, nil
}

// ListNeedingAttention implements ports.TaskRepository. "Not updated since
// now-grace" means UpdatedAt <= now-grace. "Oldest first" means ascending
// UpdatedAt, ties broken by ascending ID. A limit of zero or less means no
// limit.
func (r *TaskRepository) ListNeedingAttention(ctx context.Context, now time.Time, grace time.Duration, limit int) ([]string, error) {
	var lim any
	if limit > 0 {
		lim = limit
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id FROM tasks
		WHERE (status IN ('DISPATCHED', 'REVISING', 'APPROVED') AND updated_at <= $2)
		   OR (status = 'IN_PROGRESS' AND lease_expires_at <= $1)
		   OR (status = 'WAITING_APPROVAL' AND card_delivered_revision < revision AND updated_at <= $2)
		   OR (status IN ('COMPLETED', 'FAILED') AND closure_notified_at IS NULL AND updated_at <= $2)
		ORDER BY updated_at, id COLLATE "C"
		LIMIT $3`, now, now.Add(-grace), lim)
	if err != nil {
		return nil, fmt.Errorf("postgres: list tasks needing attention: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres: list tasks needing attention: %w", err)
	}
	return ids, nil
}

// AppendEvent implements ports.TaskRepository. The database assigns the
// event ID; it returns ErrNotFound when the task does not exist.
func (r *TaskRepository) AppendEvent(ctx context.Context, event domain.TaskEvent) error {
	if event.CreatedAt.IsZero() {
		event.CreatedAt = r.clock.Now()
	}
	if err := insertEvent(ctx, r.pool, event); err != nil {
		if pgCode(err) == codeForeignKeyViolation {
			err = ports.ErrNotFound
		}
		return fmt.Errorf("postgres: append %s event to task %s: %w", event.Type, event.TaskID, err)
	}
	return nil
}

// ListEvents implements ports.TaskRepository. Events are ordered by
// CreatedAt, ties broken by insertion order. An unknown task has no events.
func (r *TaskRepository) ListEvents(ctx context.Context, taskID string) ([]domain.TaskEvent, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, task_id, type, from_status, to_status, actor, payload, created_at
		FROM task_events WHERE task_id = $1
		ORDER BY created_at, id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list events of task %s: %w", taskID, err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.TaskEvent, error) {
		var (
			ev       domain.TaskEvent
			from, to string
			payload  []byte
		)
		if err := row.Scan(&ev.ID, &ev.TaskID, &ev.Type, &from, &to, &ev.Actor, &payload, &ev.CreatedAt); err != nil {
			return ev, err
		}
		ev.From, ev.To = domain.TaskStatus(from), domain.TaskStatus(to)
		if payload != nil {
			ev.Payload = json.RawMessage(payload)
		}
		ev.CreatedAt = utc(ev.CreatedAt)
		return ev, nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list events of task %s: %w", taskID, err)
	}
	return events, nil
}
