package memory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// TaskRepository is an in-memory ports.TaskRepository. It is safe for
// concurrent use; every task and event is deep-copied on the way in and out.
type TaskRepository struct {
	mu          sync.Mutex
	tasks       map[string]*domain.Task
	byDedupKey  map[string]string
	events      map[string][]domain.TaskEvent
	nextEventID int64
}

var _ ports.TaskRepository = (*TaskRepository)(nil)

// NewTaskRepository returns an empty task repository.
func NewTaskRepository() *TaskRepository {
	return &TaskRepository{
		tasks:      make(map[string]*domain.Task),
		byDedupKey: make(map[string]string),
		events:     make(map[string][]domain.TaskEvent),
	}
}

// errEmptyFrom is returned (wrapped in ErrConflict) for a transition that
// lists no acceptable current status: no task can satisfy it.
var errEmptyFrom = errors.New("transition lists no from status")

// Create implements ports.TaskRepository. An empty ID is replaced by a new
// UUID, a zero CreatedAt by the current time, a zero UpdatedAt by CreatedAt
// and an empty Status by DISPATCHED; the assigned values are written back
// into *task. Creating a second task with an existing ID is an ErrConflict.
func (r *TaskRepository) Create(ctx context.Context, task *domain.Task) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if task == nil {
		return false, errors.New("memory: create task: nil task")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if task.DedupKey != "" {
		if id, ok := r.byDedupKey[task.DedupKey]; ok {
			*task = *cloneTask(r.tasks[id])
			return false, nil
		}
	}
	if task.ID == "" {
		task.ID = domain.NewID()
	}
	if _, ok := r.tasks[task.ID]; ok {
		return false, fmt.Errorf("memory: create task %s: id already exists: %w", task.ID, ports.ErrConflict)
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now()
	}
	if task.UpdatedAt.IsZero() {
		task.UpdatedAt = task.CreatedAt
	}
	if task.Status == "" {
		task.Status = domain.StatusDispatched
	}

	r.tasks[task.ID] = cloneTask(task)
	if task.DedupKey != "" {
		r.byDedupKey[task.DedupKey] = task.ID
	}
	return true, nil
}

// Get implements ports.TaskRepository.
func (r *TaskRepository) Get(ctx context.Context, id string) (*domain.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[id]
	if !ok {
		return nil, fmt.Errorf("memory: task %s: %w", id, ports.ErrNotFound)
	}
	return cloneTask(t), nil
}

// Transition implements ports.TaskRepository.
func (r *TaskRepository) Transition(ctx context.Context, tr ports.TaskTransition) (*domain.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.tasks[tr.TaskID]
	if !ok {
		return nil, fmt.Errorf("memory: transition task %s: %w", tr.TaskID, ports.ErrNotFound)
	}
	if len(tr.From) == 0 {
		return nil, fmt.Errorf("memory: transition task %s: %w: %w", tr.TaskID, ports.ErrConflict, errEmptyFrom)
	}
	if !slices.Contains(tr.From, cur.Status) {
		return nil, fmt.Errorf("memory: transition task %s: status %s not in %v: %w", tr.TaskID, cur.Status, tr.From, ports.ErrConflict)
	}
	if tr.ExpectRevision != nil && cur.Revision != *tr.ExpectRevision {
		return nil, fmt.Errorf("memory: transition task %s: revision %d, want %d: %w", tr.TaskID, cur.Revision, *tr.ExpectRevision, ports.ErrConflict)
	}
	if tr.ExpectAttempt != nil && cur.Attempt != *tr.ExpectAttempt {
		return nil, fmt.Errorf("memory: transition task %s: attempt %d, want %d: %w", tr.TaskID, cur.Attempt, *tr.ExpectAttempt, ports.ErrConflict)
	}

	next := cloneTask(cur)
	applyPatch(next, tr.Patch)
	from := next.Status
	next.Status = tr.To
	if next.Status != domain.StatusInProgress {
		next.LeaseExpiresAt = nil
	}
	if from != tr.To {
		// A failed delivery belongs to the state it was attempted in.
		next.DeliveryFailedSince = nil
	}
	next.UpdatedAt = tr.Now
	if tr.To.Terminal() {
		closed := tr.Now
		next.ClosedAt = &closed
	}

	if tr.Event != nil {
		ev := cloneEvent(*tr.Event)
		ev.TaskID = tr.TaskID
		ev.From = from
		ev.To = tr.To
		ev.CreatedAt = tr.Now
		r.appendEventLocked(ev)
	}
	r.tasks[tr.TaskID] = next
	return cloneTask(next), nil
}

func applyPatch(t *domain.Task, p ports.TaskPatch) {
	if p.Draft != nil {
		t.Draft = cloneDraft(p.Draft)
	}
	if p.BumpRevision {
		t.Revision++
	}
	if p.AppendFeedback != nil {
		t.Feedback = append(t.Feedback, *p.AppendFeedback)
	}
	if p.SetTranscript {
		t.Transcript = cloneTranscript(p.Transcript)
	}
	if p.Result != nil {
		t.Result = cloneResult(p.Result)
	}
	if p.FailureReason != nil {
		t.FailureReason = *p.FailureReason
	}
	switch {
	case p.ResetAttempt:
		t.Attempt = 0
	case p.BumpAttempt:
		t.Attempt++
	}
}

// claimPayload is the payload of the task.claimed event.
type claimPayload struct {
	Attempt        int       `json:"attempt"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
}

// Claim implements ports.TaskRepository. The task.claimed event is recorded
// with actor ActorAgent and the new attempt and lease as payload; the task's
// UpdatedAt becomes now.
func (r *TaskRepository) Claim(ctx context.Context, taskID string, now time.Time, lease time.Duration) (*domain.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, ok := r.tasks[taskID]
	if !ok {
		return nil, fmt.Errorf("memory: claim task %s: %w", taskID, ports.ErrNotFound)
	}
	expired := cur.Status == domain.StatusInProgress && cur.LeaseExpiresAt != nil && !cur.LeaseExpiresAt.After(now)
	if !cur.Status.Queued() && !expired {
		return nil, fmt.Errorf("memory: claim task %s in status %s: %w", taskID, cur.Status, ports.ErrConflict)
	}

	next := cloneTask(cur)
	from := next.Status
	until := now.Add(lease)
	next.Status = domain.StatusInProgress
	next.Attempt++
	next.LeaseExpiresAt = &until
	next.UpdatedAt = now

	payload, err := json.Marshal(claimPayload{Attempt: next.Attempt, LeaseExpiresAt: until})
	if err != nil {
		return nil, fmt.Errorf("memory: claim task %s: encode event payload: %w", taskID, err)
	}
	r.appendEventLocked(domain.TaskEvent{
		TaskID:    taskID,
		Type:      domain.TaskEventClaimed,
		From:      from,
		To:        domain.StatusInProgress,
		Actor:     domain.ActorAgent,
		Payload:   payload,
		CreatedAt: now,
	})
	r.tasks[taskID] = next
	return cloneTask(next), nil
}

// LatestAwaitingFeedback implements ports.TaskRepository. Ties on UpdatedAt
// are broken by the later CreatedAt, then the greater ID.
func (r *TaskRepository) LatestAwaitingFeedback(ctx context.Context, assigneeID string) (*domain.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	var best *domain.Task
	for _, t := range r.tasks {
		if t.AssigneeID != assigneeID || t.Status != domain.StatusRevisionRequested {
			continue
		}
		if best == nil || compareRecency(t, best) > 0 {
			best = t
		}
	}
	if best == nil {
		return nil, fmt.Errorf("memory: no task of %s awaits feedback: %w", assigneeID, ports.ErrNotFound)
	}
	return cloneTask(best), nil
}

// compareRecency orders tasks by UpdatedAt, then CreatedAt, then ID.
func compareRecency(a, b *domain.Task) int {
	return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
}

// MarkCardDelivered implements ports.TaskRepository. It returns ErrNotFound
// for an unknown task and does not change UpdatedAt.
func (r *TaskRepository) MarkCardDelivered(ctx context.Context, taskID string, revision int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[taskID]
	if !ok {
		return fmt.Errorf("memory: mark card delivered on task %s: %w", taskID, ports.ErrNotFound)
	}
	if revision > t.CardDeliveredRevision {
		t.CardDeliveredRevision = revision
	}
	t.DeliveryFailedSince = nil
	return nil
}

// MarkReportDelivered implements ports.TaskRepository. The first recorded
// time is kept; DeliveryFailedSince is cleared even when it was already set,
// since a delivery just succeeded. It returns ErrNotFound for an unknown
// task and does not change UpdatedAt.
func (r *TaskRepository) MarkReportDelivered(ctx context.Context, taskID string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[taskID]
	if !ok {
		return fmt.Errorf("memory: mark report delivered on task %s: %w", taskID, ports.ErrNotFound)
	}
	if t.ReportDeliveredAt == nil {
		t.ReportDeliveredAt = &at
	}
	t.DeliveryFailedSince = nil
	return nil
}

// RecordDeliveryFailure implements ports.TaskRepository.
func (r *TaskRepository) RecordDeliveryFailure(ctx context.Context, taskID string, at time.Time) (*domain.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[taskID]
	if !ok {
		return nil, fmt.Errorf("memory: record delivery failure on task %s: %w", taskID, ports.ErrNotFound)
	}
	if t.DeliveryFailedSince == nil {
		since := at
		t.DeliveryFailedSince = &since
	}
	t.UpdatedAt = at
	return cloneTask(t), nil
}

// MarkClosureNotified implements ports.TaskRepository. The first recorded
// time is kept and DeliveryFailedSince is cleared. It returns ErrNotFound
// for an unknown task and does not change UpdatedAt.
func (r *TaskRepository) MarkClosureNotified(ctx context.Context, taskID string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[taskID]
	if !ok {
		return fmt.Errorf("memory: mark closure notified on task %s: %w", taskID, ports.ErrNotFound)
	}
	if t.ClosureNotifiedAt == nil {
		t.ClosureNotifiedAt = &at
	}
	t.DeliveryFailedSince = nil
	return nil
}

// List implements ports.TaskRepository. "Newest first" means descending
// CreatedAt, ties broken by descending ID. A Limit of zero or less means no
// limit.
func (r *TaskRepository) List(ctx context.Context, filter ports.TaskFilter) ([]domain.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	matched := make([]*domain.Task, 0, len(r.tasks))
	for _, t := range r.tasks {
		if filter.AssignerID != "" && t.AssignerID != filter.AssignerID {
			continue
		}
		if filter.AssigneeID != "" && t.AssigneeID != filter.AssigneeID {
			continue
		}
		if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, t.Status) {
			continue
		}
		matched = append(matched, t)
	}
	slices.SortFunc(matched, func(a, b *domain.Task) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	out := make([]domain.Task, len(matched))
	for i, t := range matched {
		out[i] = *cloneTask(t)
	}
	return out, nil
}

// ListNeedingAttention implements ports.TaskRepository. "Not updated since
// now-grace" means UpdatedAt <= now-grace. "Oldest first" means ascending
// UpdatedAt, ties broken by ascending ID. A limit of zero or less means no
// limit.
func (r *TaskRepository) ListNeedingAttention(ctx context.Context, now time.Time, grace time.Duration, limit int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	cutoff := now.Add(-grace)
	matched := make([]*domain.Task, 0)
	for _, t := range r.tasks {
		if needsAttention(t, now, cutoff) {
			matched = append(matched, t)
		}
	}
	slices.SortFunc(matched, func(a, b *domain.Task) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	ids := make([]string, len(matched))
	for i, t := range matched {
		ids[i] = t.ID
	}
	return ids, nil
}

func needsAttention(t *domain.Task, now, cutoff time.Time) bool {
	stale := !t.UpdatedAt.After(cutoff)
	switch t.Status {
	case domain.StatusDispatched, domain.StatusRevising, domain.StatusApproved:
		return stale
	case domain.StatusInProgress:
		return t.LeaseExpiresAt != nil && !t.LeaseExpiresAt.After(now)
	case domain.StatusWaitingApproval:
		return stale && t.CardDeliveredRevision < t.Revision
	case domain.StatusCompleted, domain.StatusFailed:
		return stale && t.ClosureNotifiedAt == nil
	default:
		return false
	}
}

// AppendEvent implements ports.TaskRepository. The repository assigns the
// event ID; it returns ErrNotFound when the task does not exist.
func (r *TaskRepository) AppendEvent(ctx context.Context, event domain.TaskEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tasks[event.TaskID]; !ok {
		return fmt.Errorf("memory: append event to task %s: %w", event.TaskID, ports.ErrNotFound)
	}
	r.appendEventLocked(cloneEvent(event))
	return nil
}

// appendEventLocked assigns the next event ID and stores ev. r.mu must be
// held and ev must already be owned by the repository.
func (r *TaskRepository) appendEventLocked(ev domain.TaskEvent) {
	r.nextEventID++
	ev.ID = r.nextEventID
	r.events[ev.TaskID] = append(r.events[ev.TaskID], ev)
}

// ListEvents implements ports.TaskRepository. Events are ordered by
// CreatedAt, ties broken by insertion order. An unknown task has no events.
func (r *TaskRepository) ListEvents(ctx context.Context, taskID string) ([]domain.TaskEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stored := r.events[taskID]
	out := make([]domain.TaskEvent, len(stored))
	for i, e := range stored {
		out[i] = cloneEvent(e)
	}
	slices.SortStableFunc(out, func(a, b domain.TaskEvent) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}
