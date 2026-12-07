package storagetest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// runDelivery specifies the per-recipient delivery tracking of tasks:
// ReportDeliveredAt, DeliveryFailedSince, DeliveryFailures and the methods
// that maintain them.
func runDelivery(t *testing.T, factory Factory) {
	created := Today.Add(-time.Hour)
	now := Today

	t.Run("RecordDeliveryFailure", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision, task.Attempt, task.CardDeliveredRevision = 2, 1, 1
		task.Draft = sampleDraft("草稿")
		mustCreate(t, b, task)

		got, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now)
		if err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		want := *task
		want.DeliveryFailedSince = ptr(now)
		want.DeliveryFailures = 1
		want.UpdatedAt = now
		assertTask(t, &want, got)
		assertTask(t, &want, mustGet(t, b, task.ID))

		// A later failure keeps the start of the run, counts one more and
		// moves UpdatedAt.
		later := now.Add(5 * time.Minute)
		got, err = b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, later)
		if err != nil {
			t.Fatalf("second RecordDeliveryFailure: %v", err)
		}
		want.DeliveryFailures = 2
		want.UpdatedAt = later
		assertTask(t, &want, got)
		assertTask(t, &want, mustGet(t, b, task.ID))

		_, err = b.Tasks.RecordDeliveryFailure(t.Context(), domain.NewID(), domain.StatusWaitingApproval, 0, now)
		expectErr(t, "RecordDeliveryFailure(missing)", err, ports.ErrNotFound)
	})

	// A failure of a delivery made for a state the task has since left (a
	// card worker whose snapshot is out of date) is not counted.
	t.Run("RecordDeliveryFailureOfAnotherState", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusCompleted, created)
		task.ClosedAt = ptr(created)
		task.Revision, task.CardDeliveredRevision = 2, 1
		mustCreate(t, b, task)
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, domain.StatusCompleted, 2, now); err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		want := mustGet(t, b, task.ID)
		for _, c := range []struct {
			status   domain.TaskStatus
			revision int
		}{
			{domain.StatusWaitingApproval, 2}, // the card of the current revision, but the task closed
			{domain.StatusCompleted, 1},       // the right status, an older revision
			{domain.StatusWaitingApproval, 1},
			{domain.StatusCompleted, 3},
		} {
			_, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, c.status, c.revision, now.Add(time.Minute))
			expectErr(t, fmt.Sprintf("RecordDeliveryFailure(%s, r%d)", c.status, c.revision), err, ports.ErrConflict)
			assertTask(t, want, mustGet(t, b, task.ID))
		}
	})

	t.Run("RecordDeliveryFailureKeepsLease", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusInProgress, created)
		task.Attempt = 2
		task.LeaseExpiresAt = ptr(now.Add(time.Minute))
		mustCreate(t, b, task)
		got, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now)
		if err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		want := *task
		want.DeliveryFailedSince = ptr(now)
		want.DeliveryFailures = 1
		want.UpdatedAt = now
		assertTask(t, &want, got)
	})

	t.Run("FailureDefersTheReconciler", func(t *testing.T) {
		b := factory(t)
		grace := time.Minute
		task := newTask(domain.StatusCompleted, created)
		task.ClosedAt = ptr(created)
		mustCreate(t, b, task)
		attention := func(at time.Time) bool {
			t.Helper()
			ids, err := b.Tasks.ListNeedingAttention(t.Context(), at, grace, 0)
			if err != nil {
				t.Fatalf("ListNeedingAttention: %v", err)
			}
			return slices.Contains(ids, task.ID)
		}
		if !attention(now) {
			t.Fatal("a closed task without closure notification must need attention")
		}
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now); err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		if attention(now.Add(grace - time.Second)) {
			t.Fatal("a task whose delivery just failed must wait a full grace period")
		}
		if !attention(now.Add(grace)) {
			t.Fatal("the task must need attention again after the grace period")
		}
	})

	t.Run("MarkReportDelivered", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusCompleted, created)
		task.ClosedAt = ptr(created)
		task.DeliveryFailedSince = ptr(created.Add(time.Minute))
		mustCreate(t, b, task)

		first := now
		if err := b.Tasks.MarkReportDelivered(t.Context(), task.ID, first); err != nil {
			t.Fatalf("MarkReportDelivered: %v", err)
		}
		want := *task
		if want.DeliveryFailures != 1 {
			t.Fatalf("Create stored DeliveryFailures %d for a failure run, want it counted as 1", want.DeliveryFailures)
		}
		want.ReportDeliveredAt = ptr(first)
		want.DeliveryFailedSince = nil
		want.DeliveryFailures = 0
		assertTask(t, &want, mustGet(t, b, task.ID))

		// Already set: the first time stays, a new failure run is cleared.
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := b.Tasks.MarkReportDelivered(t.Context(), task.ID, now.Add(2*time.Minute)); err != nil {
			t.Fatalf("second MarkReportDelivered: %v", err)
		}
		want.UpdatedAt = now.Add(time.Minute)
		assertTask(t, &want, mustGet(t, b, task.ID))
		if got := mustGet(t, b, task.ID); got.ClosureNotifiedAt != nil {
			t.Fatal("MarkReportDelivered must not mark the closure notified")
		}

		expectErr(t, "MarkReportDelivered(missing)",
			b.Tasks.MarkReportDelivered(t.Context(), domain.NewID(), now), ports.ErrNotFound)
	})

	t.Run("ReportDeliveredDoesNotEndAttention", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusFailed, created)
		task.ClosedAt = ptr(created)
		mustCreate(t, b, task)
		if err := b.Tasks.MarkReportDelivered(t.Context(), task.ID, created); err != nil {
			t.Fatal(err)
		}
		ids, err := b.Tasks.ListNeedingAttention(t.Context(), now, time.Minute, 0)
		if err != nil || !slices.Contains(ids, task.ID) {
			t.Fatalf("a task whose assignee notice is still due must need attention: %v, %v", ids, err)
		}
	})

	t.Run("SuccessfulDeliveriesClearTheFailure", func(t *testing.T) {
		for name, mark := range map[string]func(b Backend, id string) error{
			"MarkCardDelivered": func(b Backend, id string) error {
				return b.Tasks.MarkCardDelivered(t.Context(), id, 1)
			},
			"MarkCardDeliveredOlderRevision": func(b Backend, id string) error {
				return b.Tasks.MarkCardDelivered(t.Context(), id, 0)
			},
			"MarkReportDelivered": func(b Backend, id string) error {
				return b.Tasks.MarkReportDelivered(t.Context(), id, now)
			},
			"MarkClosureNotified": func(b Backend, id string) error {
				return b.Tasks.MarkClosureNotified(t.Context(), id, now)
			},
		} {
			t.Run(name, func(t *testing.T) {
				b := factory(t)
				task := newTask(domain.StatusWaitingApproval, created)
				task.Revision = 1
				mustCreate(t, b, task)
				for _, at := range []time.Time{now.Add(-time.Minute), now} {
					if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, at); err != nil {
						t.Fatal(err)
					}
				}
				if err := mark(b, task.ID); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				got := mustGet(t, b, task.ID)
				if got.DeliveryFailedSince != nil || got.DeliveryFailures != 0 {
					t.Fatalf("%s left DeliveryFailedSince = %v, DeliveryFailures = %d", name, got.DeliveryFailedSince, got.DeliveryFailures)
				}
				if !sameTime(got.UpdatedAt, now) {
					t.Fatalf("%s changed UpdatedAt to %v", name, got.UpdatedAt)
				}
			})
		}
	})

	t.Run("TransitionClearsTheFailureOnlyOnStatusChange", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision = 1
		task.Attempt = 1
		mustCreate(t, b, task)
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now); err != nil {
			t.Fatal(err)
		}

		// Same status (a patch only): the failure run goes on.
		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusWaitingApproval,
			Now: now.Add(time.Minute), Patch: ports.TaskPatch{Draft: sampleDraft("補充")},
		})
		if err != nil {
			t.Fatalf("self transition: %v", err)
		}
		if !sameTimePtr(got.DeliveryFailedSince, ptr(now)) || got.DeliveryFailures != 1 {
			t.Fatalf("self transition changed the failure run to %v / %d", got.DeliveryFailedSince, got.DeliveryFailures)
		}

		// A real status change ends it.
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusFailed,
			Now: now.Add(2 * time.Minute), Patch: ports.TaskPatch{FailureReason: ptr("無法送達承辦人")},
		})
		if err != nil {
			t.Fatalf("fail transition: %v", err)
		}
		if got.DeliveryFailedSince != nil || got.DeliveryFailures != 0 {
			t.Fatalf("status change kept the failure run %v / %d", got.DeliveryFailedSince, got.DeliveryFailures)
		}
		assertTask(t, got, mustGet(t, b, task.ID))
	})

	t.Run("RecordDeliveryFailureRace", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusCompleted, created)
		task.ClosedAt = ptr(created)
		mustCreate(t, b, task)
		var errs [raceWorkers]error
		race(raceWorkers, func(i int) {
			_, errs[i] = b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now.Add(time.Duration(i)*time.Second))
		})
		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d: %v", i, err)
			}
		}
		got := mustGet(t, b, task.ID)
		if got.DeliveryFailedSince == nil || got.DeliveryFailedSince.Before(now) ||
			got.DeliveryFailedSince.After(now.Add(raceWorkers*time.Second)) {
			t.Fatalf("DeliveryFailedSince = %v, want one of the recorded times", got.DeliveryFailedSince)
		}
		if got.DeliveryFailures != raceWorkers {
			t.Fatalf("DeliveryFailures = %d after %d concurrent failures; a failure was lost", got.DeliveryFailures, raceWorkers)
		}
		// Every later failure leaves the start of the run alone.
		since := *got.DeliveryFailedSince
		again, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, task.Status, task.Revision, now.Add(time.Hour))
		if err != nil || !sameTimePtr(again.DeliveryFailedSince, &since) || again.DeliveryFailures != raceWorkers+1 {
			t.Fatalf("RecordDeliveryFailure after the race = %v, %v; want since %v and %d failures", again, err, since, raceWorkers+1)
		}
	})

	t.Run("CreateKeepsTheFailureCountConsistent", func(t *testing.T) {
		b := factory(t)
		running := newTask(domain.StatusWaitingApproval, created)
		running.DeliveryFailedSince = ptr(created)
		mustCreate(t, b, running)
		if running.DeliveryFailures != 1 || mustGet(t, b, running.ID).DeliveryFailures != 1 {
			t.Fatalf("a failure run without a count must be stored with one failure, got %d / %d",
				running.DeliveryFailures, mustGet(t, b, running.ID).DeliveryFailures)
		}
		counted := newTask(domain.StatusWaitingApproval, created)
		counted.DeliveryFailures = 4
		mustCreate(t, b, counted)
		if counted.DeliveryFailures != 0 || mustGet(t, b, counted.ID).DeliveryFailures != 0 {
			t.Fatalf("a count without a failure run must be stored as 0, got %d / %d",
				counted.DeliveryFailures, mustGet(t, b, counted.ID).DeliveryFailures)
		}
	})

	// FailureCountInvariant walks a task through every operation that
	// touches the failure run and checks after each one that DeliveryFailures
	// is zero exactly when DeliveryFailedSince is nil.
	t.Run("FailureCountInvariant", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision, task.Attempt = 1, 1
		mustCreate(t, b, task)
		at := now
		step := 0
		check := func(what string, wantFailures int) {
			t.Helper()
			step++
			got := mustGet(t, b, task.ID)
			if (got.DeliveryFailures == 0) != (got.DeliveryFailedSince == nil) || got.DeliveryFailures != wantFailures {
				t.Fatalf("step %d (%s): DeliveryFailures = %d, DeliveryFailedSince = %v; want %d failures",
					step, what, got.DeliveryFailures, got.DeliveryFailedSince, wantFailures)
			}
		}
		fail := func() {
			t.Helper()
			at = at.Add(time.Minute)
			cur := mustGet(t, b, task.ID)
			if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, cur.Status, cur.Revision, at); err != nil {
				t.Fatalf("RecordDeliveryFailure: %v", err)
			}
		}
		move := func(from, to domain.TaskStatus) {
			t.Helper()
			at = at.Add(time.Minute)
			if _, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
				TaskID: task.ID, From: []domain.TaskStatus{from}, To: to, Now: at,
			}); err != nil {
				t.Fatalf("Transition %s -> %s: %v", from, to, err)
			}
		}
		check("created", 0)
		fail()
		fail()
		check("two failures", 2)
		move(domain.StatusWaitingApproval, domain.StatusWaitingApproval)
		check("self transition", 2)
		if err := b.Tasks.MarkCardDelivered(t.Context(), task.ID, 1); err != nil {
			t.Fatal(err)
		}
		check("card delivered", 0)
		fail()
		check("new run", 1)
		move(domain.StatusWaitingApproval, domain.StatusApproved)
		check("approved", 0)
		fail()
		fail()
		move(domain.StatusApproved, domain.StatusCompleted)
		check("completed", 0)
		fail()
		fail()
		fail()
		check("closing failures", 3)
		if err := b.Tasks.MarkReportDelivered(t.Context(), task.ID, at); err != nil {
			t.Fatal(err)
		}
		check("report delivered", 0)
		fail()
		check("notice failure", 1)
		if err := b.Tasks.MarkClosureNotified(t.Context(), task.ID, at); err != nil {
			t.Fatal(err)
		}
		check("closure notified", 0)
	})
}
