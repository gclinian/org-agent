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
//
// Every repository in this file stores text that people or a model wrote
// cleaned by domain.CleanText (no NUL, valid UTF-8), and matches event IDs
// and de-duplication keys after the same cleaning. Callers need not clean
// text before a write, and all backends return the same text.
type TaskRepository interface {
	// Create inserts task. When task.DedupKey is non-empty and a task with
	// that key already exists, nothing is inserted: *task is overwritten with
	// the existing task and created is false.
	//
	// The stored task is written back into *task: text is stored cleaned
	// (domain.CleanText), and the delivery-failure fields are made
	// consistent (DeliveryFailures is 0 without DeliveryFailedSince and at
	// least 1 with it).
	Create(ctx context.Context, task *domain.Task) (created bool, err error)

	// Get returns the task or ErrNotFound.
	Get(ctx context.Context, id string) (*domain.Task, error)

	// Transition applies tr atomically and returns the updated task.
	// It returns ErrNotFound when the task does not exist and ErrConflict
	// when a precondition fails. The lease is cleared whenever the resulting
	// status is not IN_PROGRESS, and DeliveryFailedSince is cleared whenever
	// the status actually changes. Transition does not validate the state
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
	// the assignee. It never lowers the stored value, and clears
	// DeliveryFailedSince and DeliveryFailures.
	MarkCardDelivered(ctx context.Context, taskID string, revision int) error

	// MarkReportDelivered records that the closing report reached the
	// assigner. It is a no-op when already set, and clears
	// DeliveryFailedSince and DeliveryFailures.
	MarkReportDelivered(ctx context.Context, taskID string, at time.Time) error

	// MarkClosureNotified records that nothing more will be sent about a
	// terminal task. It is a no-op when already set, and clears
	// DeliveryFailedSince, DeliveryFailures and ClosureClaimedUntil.
	MarkClosureNotified(ctx context.Context, taskID string, at time.Time) error

	// RecordDeliveryFailure notes that a delivery made for the task in the
	// given status and revision just failed. It applies only while the task
	// still has that status and revision: DeliveryFailedSince becomes at
	// unless it is already set, DeliveryFailures increases by one, and
	// UpdatedAt becomes at, so the reconciler waits a full grace period
	// before the next try and other stuck tasks get their turn. It returns
	// the updated task.
	//
	// When the task has moved on (another status or revision), the failed
	// delivery belongs to a state the task has left: nothing changes and
	// ErrConflict is returned. ErrNotFound when the task does not exist.
	// Status, revision, attempt, the work lease and a closure claim are
	// never touched.
	//
	// Wherever DeliveryFailedSince is cleared (a successful delivery, a
	// status change), DeliveryFailures is reset to zero with it.
	RecordDeliveryFailure(ctx context.Context, taskID string, status domain.TaskStatus, revision int, at time.Time) (*domain.Task, error)

	// ClaimClosure atomically takes the right to send the closing messages of
	// a terminal task (COMPLETED or FAILED) whose ClosureNotifiedAt is unset:
	// ClosureClaimedUntil becomes now+hold and the current task is returned.
	// It returns ErrConflict when another worker holds an unexpired claim
	// (ClosureClaimedUntil after now), when the closure was already notified,
	// or when the task is not terminal; ErrNotFound when the task does not
	// exist. UpdatedAt is untouched. The claim ends with MarkClosureNotified
	// or ReleaseClosure, or by expiring.
	ClaimClosure(ctx context.Context, taskID string, now time.Time, hold time.Duration) (*domain.Task, error)

	// ReleaseClosure gives back a closure claim so another attempt need not
	// wait for it to expire. claimedUntil is the ClosureClaimedUntil of the
	// task ClaimClosure returned; the claim is released only while it is
	// still that one, so a worker whose claim expired and was taken over
	// cannot release its successor's. Anything else (no claim, another
	// claim, an unknown task) is ignored.
	ReleaseClosure(ctx context.Context, taskID string, claimedUntil time.Time) error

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

// InboxEntry is a stored inbound event that still has to be processed.
type InboxEntry struct {
	Event domain.IncomingEvent
	// Deliveries counts how often the event has been handed out for
	// processing: 1 after Record, plus one for every ClaimStale that returned
	// it. It also numbers the copies of the event: the copy queued for a
	// hand-out carries that hand-out's number (IncomingEventPayload.Delivery),
	// which is how StartProcessing tells one queued copy from another.
	Deliveries int
}

// EventInbox is the durable intake of inbound events. An event is stored
// before the webhook is acknowledged, so it survives a crash, a shutdown or a
// lost bus message, and it is de-duplicated, so a webhook redelivered by the
// platform (or received by two replicas) is processed once.
//
// Events are identified by (Event.Channel, Event.ID); the ID must not be
// empty. Implementations must be safe for concurrent use by many replicas.
type EventInbox interface {
	// Record stores ev as unprocessed, handed out once at now, and reports
	// whether this is the first time the event was seen. When it was seen
	// before, nothing changes and first is false.
	Record(ctx context.Context, ev domain.IncomingEvent, now time.Time) (first bool, err error)

	// MarkProcessed records that the event needs no further processing.
	// Unknown and already processed events are ignored.
	MarkProcessed(ctx context.Context, channel domain.ChannelType, eventID string, now time.Time) error

	// StartProcessing is called by a worker right before it handles a queued
	// copy of the event. delivery identifies the copy: 1 for the copy queued
	// after Record, InboxEntry.Deliveries for a copy handed out by ClaimStale
	// (0 is a copy of unknown origin and is treated as one more copy).
	//
	// It reports proceed=false, and changes nothing, when the event is
	// recorded and
	//   - is already processed (it was handled, or abandoned, by another
	//     copy), or
	//   - another copy (one with a different delivery number) started on it
	//     less than busyFor before now and has not stopped (StopProcessing):
	//     that copy is handling the event.
	// A refused copy must be dropped. Nothing is lost by that: should the
	// copy that is handling the event fail for good, ClaimStale hands the
	// event out again.
	//
	// Otherwise the event is marked as started by this copy at now and
	// stamped as handed out at now (so ClaimStale leaves it alone for
	// staleAfter), and proceed is true. Which copy comes first does not
	// matter: an old copy that waited in a queue while newer copies were
	// handed out may start, and the newer ones are then refused while it is
	// busy. The copy that started may start again at any time (a retry).
	//
	// An event that was never recorded also yields true (and stores
	// nothing). Deliveries is never changed. Check and mark are one atomic
	// step with respect to every other method.
	StartProcessing(ctx context.Context, channel domain.ChannelType, eventID string, delivery int, now time.Time, busyFor time.Duration) (proceed bool, err error)

	// StopProcessing is called when the copy that started gives the event up
	// without having processed it and will not try again by itself (its
	// worker is shutting down). When delivery is the copy that started last,
	// the start mark is cleared and the event is claimable by ClaimStale at
	// once, whatever staleAfter, ahead of events that are merely stale;
	// otherwise nothing changes. Deliveries is not changed. Unknown and
	// processed events are ignored.
	StopProcessing(ctx context.Context, channel domain.ChannelType, eventID string, delivery int) error

	// ClaimStale hands out unprocessed events that were last handed out at
	// or before now-staleAfter, oldest first and at most limit: each returned
	// event is stamped as handed out at now and its Deliveries is increased,
	// atomically, so concurrent replicas never claim the same event in the
	// same pass.
	ClaimStale(ctx context.Context, now time.Time, staleAfter time.Duration, limit int) ([]InboxEntry, error)

	// Release hands back a claim that never reached a worker (the re-publish
	// failed): Deliveries decreases by one (never below 1) and the event is
	// claimable again at once, as if ClaimStale had not returned it. Unknown
	// and processed events are ignored.
	Release(ctx context.Context, channel domain.ChannelType, eventID string) error

	// Purge deletes processed events that were recorded before cutoff and
	// returns how many were removed. Unprocessed events are never purged.
	Purge(ctx context.Context, cutoff time.Time) (int64, error)
}

// ConversationRepository stores the dialogue between supervisors and their
// agents (domain.ConversationTurn), so the service itself keeps no
// conversation state.
type ConversationRepository interface {
	// AppendTurns stores turns in the given order. A zero At defaults to the
	// current time; ID is assigned by the repository.
	AppendTurns(ctx context.Context, turns ...domain.ConversationTurn) error

	// RecentTurns returns the employee's turns at or after since, oldest
	// first, keeping only the latest limit of them.
	RecentTurns(ctx context.Context, employeeID string, since time.Time, limit int) ([]domain.ConversationTurn, error)

	// Purge deletes turns older than cutoff and returns how many were
	// removed. Turns are only ever read for a short window, so keeping them
	// longer has no use and they hold what people typed.
	Purge(ctx context.Context, cutoff time.Time) (int64, error)
}

// Pinger reports whether a backing service is reachable; GET /readyz uses it.
type Pinger interface {
	Ping(ctx context.Context) error
}
