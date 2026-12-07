package storagetest

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// runClaimClosure specifies TaskRepository.ClaimClosure: the right to send
// the closing messages of a terminal task, held by one worker at a time.
func runClaimClosure(t *testing.T, factory Factory) {
	created := Today.Add(-time.Hour)
	now := Today
	const hold = 2 * time.Minute

	terminal := func(t *testing.T, b Backend, status domain.TaskStatus) *domain.Task {
		t.Helper()
		task := newTask(status, created)
		task.ClosedAt = ptr(created)
		task.Revision, task.CardDeliveredRevision = 1, 1
		mustCreate(t, b, task)
		return task
	}
	claim := func(t *testing.T, b Backend, id string, at time.Time) *domain.Task {
		t.Helper()
		got, err := b.Tasks.ClaimClosure(t.Context(), id, at, hold)
		if err != nil {
			t.Fatalf("ClaimClosure(%v): %v", at, err)
		}
		return got
	}

	t.Run("Claim", func(t *testing.T) {
		for _, status := range []domain.TaskStatus{domain.StatusCompleted, domain.StatusFailed} {
			t.Run(string(status), func(t *testing.T) {
				b := factory(t)
				task := terminal(t, b, status)
				got := claim(t, b, task.ID, now)
				want := *task
				want.ClosureClaimedUntil = ptr(now.Add(hold))
				// UpdatedAt is untouched: the reconciler's grace period is not
				// reset by a claim.
				assertTask(t, &want, got)
				assertTask(t, &want, mustGet(t, b, task.ID))
			})
		}
	})

	t.Run("HeldClaimConflicts", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusCompleted)
		claim(t, b, task.ID, now)
		_, err := b.Tasks.ClaimClosure(t.Context(), task.ID, now.Add(hold-time.Second), hold)
		expectErr(t, "ClaimClosure(held)", err, ports.ErrConflict)
		if got := mustGet(t, b, task.ID).ClosureClaimedUntil; !sameTimePtr(got, ptr(now.Add(hold))) {
			t.Fatalf("a refused claim changed ClosureClaimedUntil to %v", got)
		}
	})

	t.Run("ExpiredClaimCanBeTakenAgain", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusFailed)
		claim(t, b, task.ID, now)
		// A claim ending exactly now has expired.
		later := now.Add(hold)
		got := claim(t, b, task.ID, later)
		if !sameTimePtr(got.ClosureClaimedUntil, ptr(later.Add(hold))) {
			t.Fatalf("ClosureClaimedUntil = %v, want %v", got.ClosureClaimedUntil, later.Add(hold))
		}
	})

	t.Run("NotClaimable", func(t *testing.T) {
		b := factory(t)
		notified := terminal(t, b, domain.StatusCompleted)
		if err := b.Tasks.MarkClosureNotified(t.Context(), notified.ID, created); err != nil {
			t.Fatal(err)
		}
		_, err := b.Tasks.ClaimClosure(t.Context(), notified.ID, now, hold)
		expectErr(t, "ClaimClosure(notified)", err, ports.ErrConflict)

		for _, status := range []domain.TaskStatus{domain.StatusDispatched, domain.StatusInProgress,
			domain.StatusWaitingApproval, domain.StatusRevisionRequested, domain.StatusRevising, domain.StatusApproved} {
			task := newTask(status, created)
			mustCreate(t, b, task)
			_, err := b.Tasks.ClaimClosure(t.Context(), task.ID, now, hold)
			expectErr(t, "ClaimClosure("+string(status)+")", err, ports.ErrConflict)
			if got := mustGet(t, b, task.ID).ClosureClaimedUntil; got != nil {
				t.Fatalf("a refused claim on a %s task set ClosureClaimedUntil = %v", status, got)
			}
		}

		_, err = b.Tasks.ClaimClosure(t.Context(), domain.NewID(), now, hold)
		expectErr(t, "ClaimClosure(missing)", err, ports.ErrNotFound)
	})

	// A recorded failure no longer gives the claim back: a late failure of
	// some other delivery (a card worker whose snapshot is out of date) must
	// not release the claim of the worker that is sending the closure.
	t.Run("ClaimSurvivesARecordedFailure", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusCompleted)
		claimed := claim(t, b, task.ID, now)
		failedAt := now.Add(10 * time.Second)
		got, err := b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, domain.StatusCompleted, task.Revision, failedAt)
		if err != nil {
			t.Fatalf("RecordDeliveryFailure: %v", err)
		}
		if !sameTimePtr(got.ClosureClaimedUntil, claimed.ClosureClaimedUntil) ||
			!sameTimePtr(mustGet(t, b, task.ID).ClosureClaimedUntil, claimed.ClosureClaimedUntil) {
			t.Fatalf("RecordDeliveryFailure changed the claim to %v, want %v", got.ClosureClaimedUntil, claimed.ClosureClaimedUntil)
		}
		_, err = b.Tasks.ClaimClosure(t.Context(), task.ID, failedAt, hold)
		expectErr(t, "ClaimClosure(after a recorded failure)", err, ports.ErrConflict)
		// A failure of a state the task has left changes nothing either.
		_, err = b.Tasks.RecordDeliveryFailure(t.Context(), task.ID, domain.StatusWaitingApproval, task.Revision, failedAt)
		expectErr(t, "RecordDeliveryFailure(stale card)", err, ports.ErrConflict)
		if got := mustGet(t, b, task.ID).ClosureClaimedUntil; !sameTimePtr(got, claimed.ClosureClaimedUntil) {
			t.Fatalf("a refused RecordDeliveryFailure changed the claim to %v", got)
		}
	})

	t.Run("ReleaseClosure", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusFailed)
		// A claim at an instant with nanoseconds: what ClaimClosure returned
		// must match the stored claim on every backend.
		at := now.Add(123456789 * time.Nanosecond)
		claimed := claim(t, b, task.ID, at)
		release := func(until time.Time) {
			t.Helper()
			if err := b.Tasks.ReleaseClosure(t.Context(), task.ID, until); err != nil {
				t.Fatalf("ReleaseClosure(%v): %v", until, err)
			}
		}
		// Another claim's expiry is ignored.
		release(claimed.ClosureClaimedUntil.Add(-time.Millisecond))
		release(claimed.ClosureClaimedUntil.Add(time.Second))
		if got := mustGet(t, b, task.ID).ClosureClaimedUntil; !sameTimePtr(got, claimed.ClosureClaimedUntil) {
			t.Fatalf("releasing another claim changed it to %v", got)
		}
		// The matching claim is released and ClaimClosure succeeds at once.
		release(*claimed.ClosureClaimedUntil)
		got := mustGet(t, b, task.ID)
		if got.ClosureClaimedUntil != nil {
			t.Fatalf("after ReleaseClosure: claimed until %v", got.ClosureClaimedUntil)
		}
		assertTask(t, task, got)
		next := claim(t, b, task.ID, at.Add(time.Second))
		// The first worker's late release cannot free its successor's claim.
		release(*claimed.ClosureClaimedUntil)
		if got := mustGet(t, b, task.ID).ClosureClaimedUntil; !sameTimePtr(got, next.ClosureClaimedUntil) {
			t.Fatalf("a stale release changed the successor's claim to %v, want %v", got, next.ClosureClaimedUntil)
		}
		// A claim that expired and was taken over, likewise.
		third := claim(t, b, task.ID, next.ClosureClaimedUntil.Add(time.Second))
		release(*next.ClosureClaimedUntil)
		if got := mustGet(t, b, task.ID).ClosureClaimedUntil; !sameTimePtr(got, third.ClosureClaimedUntil) {
			t.Fatalf("an expired claim's release changed the successor's claim to %v, want %v", got, third.ClosureClaimedUntil)
		}
		// After MarkClosureNotified there is nothing to release, and the
		// closure stays notified.
		if err := b.Tasks.MarkClosureNotified(t.Context(), task.ID, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		release(*third.ClosureClaimedUntil)
		_, err := b.Tasks.ClaimClosure(t.Context(), task.ID, now.Add(2*time.Hour), hold)
		expectErr(t, "ClaimClosure(after notified and released)", err, ports.ErrConflict)
		// Unknown tasks and tasks without a claim are ignored.
		if err := b.Tasks.ReleaseClosure(t.Context(), domain.NewID(), now); err != nil {
			t.Fatalf("ReleaseClosure(unknown): %v", err)
		}
		other := terminal(t, b, domain.StatusCompleted)
		release2 := b.Tasks.ReleaseClosure(t.Context(), other.ID, now)
		if release2 != nil || mustGet(t, b, other.ID).ClosureClaimedUntil != nil {
			t.Fatalf("ReleaseClosure(no claim) = %v", release2)
		}
	})

	t.Run("MarkClosureNotifiedEndsTheClaim", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusCompleted)
		claim(t, b, task.ID, now)
		if err := b.Tasks.MarkClosureNotified(t.Context(), task.ID, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		got := mustGet(t, b, task.ID)
		if got.ClosureClaimedUntil != nil || got.ClosureNotifiedAt == nil {
			t.Fatalf("after MarkClosureNotified: claimed until %v, notified %v", got.ClosureClaimedUntil, got.ClosureNotifiedAt)
		}
		_, err := b.Tasks.ClaimClosure(t.Context(), task.ID, now.Add(time.Hour), hold)
		expectErr(t, "ClaimClosure(after notified)", err, ports.ErrConflict)
	})

	t.Run("ReturnsTheCurrentTask", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusCompleted)
		// Worker A claims, delivers the report, and dies before the notice.
		claim(t, b, task.ID, now)
		reported := now.Add(5 * time.Second)
		if err := b.Tasks.MarkReportDelivered(t.Context(), task.ID, reported); err != nil {
			t.Fatal(err)
		}
		// Worker B takes over after the claim expired and must see that the
		// report is already out.
		got := claim(t, b, task.ID, now.Add(hold))
		if !sameTimePtr(got.ReportDeliveredAt, &reported) {
			t.Fatalf("claimed task has ReportDeliveredAt %v, want %v", got.ReportDeliveredAt, reported)
		}
		assertTask(t, mustGet(t, b, task.ID), got)
	})

	t.Run("ClaimDoesNotHideFromTheReconciler", func(t *testing.T) {
		// ListNeedingAttention does not look at the claim: a claimed closure
		// is still listed, and the reconciler's ClaimClosure then conflicts.
		b := factory(t)
		task := terminal(t, b, domain.StatusCompleted)
		claim(t, b, task.ID, now)
		ids, err := b.Tasks.ListNeedingAttention(t.Context(), now, time.Minute, 0)
		if err != nil || !slices.Contains(ids, task.ID) {
			t.Fatalf("ListNeedingAttention = %v, %v; want the claimed task listed", ids, err)
		}
	})

	t.Run("ClaimRace", func(t *testing.T) {
		b := factory(t)
		task := terminal(t, b, domain.StatusFailed)
		var (
			got  [raceWorkers]*domain.Task
			errs [raceWorkers]error
		)
		race(raceWorkers, func(i int) {
			got[i], errs[i] = b.Tasks.ClaimClosure(t.Context(), task.ID, now.Add(time.Duration(i)*time.Millisecond), hold)
		})
		winner := -1
		for i := range raceWorkers {
			switch {
			case errs[i] == nil:
				if winner >= 0 {
					t.Fatalf("workers %d and %d both claimed the closure", winner, i)
				}
				winner = i
			case !errors.Is(errs[i], ports.ErrConflict):
				t.Fatalf("worker %d: %v, want ErrConflict", i, errs[i])
			}
		}
		if winner < 0 {
			t.Fatal("no worker claimed the closure")
		}
		want := now.Add(time.Duration(winner)*time.Millisecond + hold)
		if !sameTimePtr(got[winner].ClosureClaimedUntil, &want) || !sameTimePtr(mustGet(t, b, task.ID).ClosureClaimedUntil, &want) {
			t.Fatalf("winner %d: claimed until %v, stored %v; want %v",
				winner, got[winner].ClosureClaimedUntil, mustGet(t, b, task.ID).ClosureClaimedUntil, want)
		}
	})
}
