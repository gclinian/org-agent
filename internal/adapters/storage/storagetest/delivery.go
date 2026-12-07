package storagetest

import (
	"slices"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// runDelivery specifies the per-recipient delivery tracking of tasks:
// ReportDeliveredAt, DeliveryFailedSince and the methods that maintain them.
func runDelivery(t *testing.T, factory Factory) {
	created := Today.Add(-time.Hour)
	now := Today

	t.Run("RecordDeliveryFailure", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, created)
		task.Revision, task.Attempt, task.CardDeliveredRevision = 2, 1, 1
		task.Draft = sampleDraft("草稿")
		mustCreate(t, b, task)

		got, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now)
		if err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		want := *task
		want.DeliveryFailedSince = ptr(now)
		want.UpdatedAt = now
		assertTask(t, &want, got)
		assertTask(t, &want, mustGet(t, b, task.ID))

		// A later failure keeps the start of the run but moves UpdatedAt.
		later := now.Add(5 * time.Minute)
		got, err = b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, later)
		if err != nil {
			t.Fatalf("second RecordDeliveryFailure: %v", err)
		}
		want.UpdatedAt = later
		assertTask(t, &want, got)
		assertTask(t, &want, mustGet(t, b, task.ID))

		_, err = b.Tasks.RecordDeliveryFailure(t.Context(), domain.NewID(), now)
		expectErr(t, "RecordDeliveryFailure(missing)", err, ports.ErrNotFound)
	})

	t.Run("RecordDeliveryFailureKeepsLease", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusInProgress, created)
		task.Attempt = 2
		task.LeaseExpiresAt = ptr(now.Add(time.Minute))
		mustCreate(t, b, task)
		got, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now)
		if err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		want := *task
		want.DeliveryFailedSince = ptr(now)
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
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now); err != nil {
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
		want.ReportDeliveredAt = ptr(first)
		want.DeliveryFailedSince = nil
		assertTask(t, &want, mustGet(t, b, task.ID))

		// Already set: the first time stays, a new failure run is cleared.
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now.Add(time.Minute)); err != nil {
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
				if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now); err != nil {
					t.Fatal(err)
				}
				if err := mark(b, task.ID); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				got := mustGet(t, b, task.ID)
				if got.DeliveryFailedSince != nil {
					t.Fatalf("%s left DeliveryFailedSince = %v", name, got.DeliveryFailedSince)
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
		if _, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now); err != nil {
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
		if !sameTimePtr(got.DeliveryFailedSince, ptr(now)) {
			t.Fatalf("self transition changed DeliveryFailedSince to %v", got.DeliveryFailedSince)
		}

		// A real status change ends it.
		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusFailed,
			Now: now.Add(2 * time.Minute), Patch: ports.TaskPatch{FailureReason: ptr("無法送達承辦人")},
		})
		if err != nil {
			t.Fatalf("fail transition: %v", err)
		}
		if got.DeliveryFailedSince != nil {
			t.Fatalf("status change kept DeliveryFailedSince = %v", got.DeliveryFailedSince)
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
			_, errs[i] = b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now.Add(time.Duration(i)*time.Second))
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
		// Every later failure leaves the start of the run alone.
		since := *got.DeliveryFailedSince
		again, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, now.Add(time.Hour))
		if err != nil || !sameTimePtr(again.DeliveryFailedSince, &since) {
			t.Fatalf("RecordDeliveryFailure after the race = %v, %v; want since %v", again, err, since)
		}
	})
}
