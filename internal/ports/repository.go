package ports

import (
	"context"
	"errors"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// Errors shared by all repositories.
var (
	// ErrNotFound: the requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict: a compare-and-swap precondition did not hold — somebody
	// else already moved the task on. Callers treat it as "nothing to do".
	ErrConflict = errors.New("state conflict")
)

// TaskPatch is the set of field changes applied together with a transition.
// Zero values mean "leave unchanged".
type TaskPatch struct {
	// Draft replaces the stored draft.
	Draft *domain.Draft
	// BumpRevision increments Revision by one.
	BumpRevision bool
	// AppendFeedback appends one feedback entry.
	AppendFeedback *domain.Feedback
	// Transcript replaces the stored agent conversation when SetTranscript is true.
	Transcript    []domain.ChatMessage
	SetTranscript bool
	// Result replaces the stored result.
	Result *domain.TaskResult
	// FailureReason replaces the stored failure reason.
	FailureReason *string
	// ResetAttempt sets Attempt to 0; BumpAttempt increments it. ResetAttempt wins.
	ResetAttempt bool
	BumpAttempt  bool
}

// TaskTransition is an atomic compare-and-swap on a task: the update happens
// only if every precondition holds at the moment of the write.
type TaskTransition struct {
	TaskID string
	// From lists the statuses the task may currently be in (required).
	From []domain.TaskStatus
	// To is the status to move to. It may equal the current status, which
	// applies Patch without changing state.
	To domain.TaskStatus
	// ExpectRevision, when non-nil, also requires Task.Revision to equal it.
	// This is what rejects clicks on an outdated approval card.
	ExpectRevision *int
	// ExpectAttempt, when non-nil, also requires Task.Attempt to equal it.
	// This fences off a worker whose lease expired and was taken over.
	ExpectAttempt *int
	Patch         TaskPatch
	// Event, when non-nil, is appended to the audit log in the same
	// transaction. The repository fills TaskID, From, To and CreatedAt.
	Event *domain.TaskEvent
	// Now becomes UpdatedAt, and ClosedAt when To is terminal.
	Now time.Time
}

// TaskFilter selects tasks for List. Zero fields are ignored. Results are
// ordered newest first.
type TaskFilter struct {
	AssignerID string
	AssigneeID string
	Statuses   []domain.TaskStatus
	Limit      int
}

// TaskRepository persists tasks and their audit log. Implementations must
// make every method safe for concurrent use by many service replicas.
type TaskRepository interface {
	// Create inserts task. When task.DedupKey is non-empty and a task with
	// that key already exists, nothing is inserted: *task is overwritten with
	// the existing task and created is false.
	Create(ctx context.Context, task *domain.Task) (created bool, err error)

	// Get returns the task or ErrNotFound.
	Get(ctx context.Context, id string) (*domain.Task, error)

	// Transition applies tr atomically and returns the updated task.
	// It returns ErrNotFound when the task does not exist and ErrConflict
	// when a precondition fails. The lease is cleared whenever the resulting
	// status is not IN_PROGRESS. Transition does not validate the state
	// machine; callers check domain.CanTransition.
	Transition(ctx context.Context, tr TaskTransition) (*domain.Task, error)

	// Claim atomically takes the work lease: a task that is queued
	// (DISPATCHED or REVISING), or IN_PROGRESS with a lease that expired at
	// or before now, becomes IN_PROGRESS with Attempt+1 and a lease until
	// now+lease. A task.claimed event is recorded. It returns ErrConflict
	// when the task is not claimable and ErrNotFound when it does not exist.
	Claim(ctx context.Context, taskID string, now time.Time, lease time.Duration) (*domain.Task, error)

	// LatestAwaitingFeedback returns the assignee's most recently updated
	// task in REVISION_REQUESTED, or ErrNotFound.
	LatestAwaitingFeedback(ctx context.Context, assigneeID string) (*domain.Task, error)

	// MarkCardDelivered records that the approval card of revision reached
	// the assignee. It never lowers the stored value.
	MarkCardDelivered(ctx context.Context, taskID string, revision int) error

	// MarkClosureNotified records that closing notifications were delivered.
	// It is a no-op when already set.
	MarkClosureNotified(ctx context.Context, taskID string, at time.Time) error

	// List returns tasks matching filter, newest first.
	List(ctx context.Context, filter TaskFilter) ([]domain.Task, error)

	// ListNeedingAttention returns IDs of tasks a reconciler should advance,
	// oldest first:
	//   - DISPATCHED, REVISING or APPROVED and not updated since now-grace;
	//   - IN_PROGRESS with a lease that expired at or before now;
	//   - WAITING_APPROVAL with CardDeliveredRevision < Revision and not
	//     updated since now-grace;
	//   - COMPLETED or FAILED with no ClosureNotifiedAt and not updated since
	//     now-grace.
	ListNeedingAttention(ctx context.Context, now time.Time, grace time.Duration, limit int) ([]string, error)

	// AppendEvent adds an audit entry (CreatedAt defaults to the current time).
	AppendEvent(ctx context.Context, event domain.TaskEvent) error

	// ListEvents returns a task's audit log, oldest first.
	ListEvents(ctx context.Context, taskID string) ([]domain.TaskEvent, error)
}

// EmployeeRepository is the organisation directory plus the mapping between
// employees and their messaging-platform accounts.
type EmployeeRepository interface {
	// Get returns the employee or ErrNotFound.
	Get(ctx context.Context, id string) (*domain.Employee, error)

	// FindByIdentity resolves a platform account to an active employee, or
	// returns ErrNotFound.
	FindByIdentity(ctx context.Context, channel domain.ChannelType, externalUserID string) (*domain.Employee, error)

	// ListSubordinates returns every active employee below managerID in the
	// reporting tree (direct and indirect reports), ordered by name.
	ListSubordinates(ctx context.Context, managerID string) ([]domain.Employee, error)

	// ListIdentities returns the employee's platform accounts, oldest binding first.
	ListIdentities(ctx context.Context, employeeID string) ([]domain.Identity, error)

	// BindIdentity makes (Channel, ExternalUserID) resolve to EmployeeID. It
	// replaces the employee's previous identity on that channel and takes the
	// account over from any other employee it was bound to. It returns
	// ErrNotFound when the employee does not exist.
	BindIdentity(ctx context.Context, identity domain.Identity) error
}

// EventInbox de-duplicates inbound events so a webhook redelivered by the
// platform (or received by two replicas) is processed once.
type EventInbox interface {
	// MarkSeen records the event and reports whether this is the first time
	// it was seen. Events with an empty eventID are always first-time.
	MarkSeen(ctx context.Context, channel domain.ChannelType, eventID string) (first bool, err error)
	// Forget removes the record, so the event is accepted again. It is used
	// when an event was marked but could not be queued.
	Forget(ctx context.Context, channel domain.ChannelType, eventID string) error
}

// Pinger reports whether a backing service is reachable; GET /readyz uses it.
type Pinger interface {
	Ping(ctx context.Context) error
}
