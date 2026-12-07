// Package storagetest is the conformance suite every storage backend of
// org-agent must pass. It is written purely against the ports, as black-box
// behaviour, so the in-memory adapter and the PostgreSQL adapter are held
// to exactly the same semantics.
//
// A backend's test calls Run with a Factory that returns a fresh, isolated
// backend loaded with the demo dataset (package demodata) computed for
// Today.
package storagetest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Backend is the set of ports under test.
type Backend struct {
	Tasks         ports.TaskRepository
	Employees     ports.EmployeeRepository
	Inbox         ports.EventInbox
	Conversations ports.ConversationRepository
	CRM           ports.CRMGateway
	Calendar      ports.CalendarGateway

	// SetEmployeeActive, when non-nil, changes an employee's Active flag.
	// The ports offer no way to do that, so the subtests that need an
	// inactive employee are skipped when it is nil.
	SetEmployeeActive func(ctx context.Context, employeeID string, active bool) error
	// AddQuotes, when non-nil, stores extra quotations next to the demo
	// ones. Subtests that need quotations outside the demo dataset are
	// skipped when it is nil.
	AddQuotes func(ctx context.Context, quotes ...domain.Quote) error
	// Reseed, when non-nil, moves the demo quotations and calendar seed to
	// the reference day today while the backend is in use (what the
	// application does when the local date changes). The Reseed subtests
	// are skipped when it is nil.
	Reseed func(ctx context.Context, today time.Time) error
}

// Factory returns a fresh, isolated backend that already holds the demo
// dataset for Today and nothing else (no tasks, events, inbox records or
// conversation turns). Repositories that default a missing time must take
// it from a clock fixed at Today. It registers its own cleanup with t.
type Factory func(t *testing.T) Backend

// Today is the reference day the demo dataset is loaded for: Tuesday
// 2026-12-08 10:00 in Asia/Taipei.
var Today = time.Date(2026, time.December, 8, 10, 0, 0, 0, taipei())

func taipei() *time.Location {
	loc, err := time.LoadLocation(demodata.Timezone)
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// raceWorkers is the number of goroutines used by the concurrency tests.
const raceWorkers = 16

// Run runs the whole conformance suite as subtests of t. Every leaf subtest
// calls factory for its own backend.
func Run(t *testing.T, factory Factory) {
	t.Run("Tasks", func(t *testing.T) { runTasks(t, factory) })
	t.Run("Transition", func(t *testing.T) { runTransition(t, factory) })
	t.Run("Claim", func(t *testing.T) { runClaim(t, factory) })
	t.Run("TaskQueries", func(t *testing.T) { runTaskQueries(t, factory) })
	t.Run("Events", func(t *testing.T) { runEvents(t, factory) })
	t.Run("Employees", func(t *testing.T) { runEmployees(t, factory) })
	t.Run("Delivery", func(t *testing.T) { runDelivery(t, factory) })
	t.Run("ClaimClosure", func(t *testing.T) { runClaimClosure(t, factory) })
	t.Run("Inbox", func(t *testing.T) { runInbox(t, factory) })
	t.Run("Conversations", func(t *testing.T) { runConversations(t, factory) })
	t.Run("UnstorableText", func(t *testing.T) { runUnstorableText(t, factory) })
	t.Run("Reseed", func(t *testing.T) { runReseed(t, factory) })
	t.Run("CRM", func(t *testing.T) { runCRM(t, factory) })
	t.Run("Calendar", func(t *testing.T) { runCalendar(t, factory) })
}

// race starts n goroutines that call fn(i) as simultaneously as possible
// and waits for all of them.
func race(n int, fn func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn(i)
		}()
	}
	close(start)
	wg.Wait()
}

// sameTime reports whether two instants are equal at the microsecond
// precision PostgreSQL stores.
func sameTime(a, b time.Time) bool {
	d := a.Sub(b)
	return d > -time.Microsecond && d < time.Microsecond
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameTime(*a, *b)
}

func ptr[T any](v T) *T { return &v }

// jsonEqual compares two JSON documents semantically (key order and
// whitespace do not matter); empty and "null" are equal.
func jsonEqual(a, b json.RawMessage) bool {
	var va, vb any
	if len(a) > 0 {
		if err := json.Unmarshal(a, &va); err != nil {
			return false
		}
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &vb); err != nil {
			return false
		}
	}
	return reflect.DeepEqual(va, vb)
}

// sliceEqual compares slices element-wise, treating nil and empty as equal.
func sliceEqual[T any](a, b []T, eq func(x, y T) bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !eq(a[i], b[i]) {
			return false
		}
	}
	return true
}

func equal[T comparable](x, y T) bool { return x == y }

func stringsEqual(a, b []string) bool { return sliceEqual(a, b, equal[string]) }

func sectionsEqual(a, b []domain.CardSection) bool {
	return sliceEqual(a, b, func(x, y domain.CardSection) bool {
		return x.Title == y.Title && stringsEqual(x.Items, y.Items)
	})
}

func proposalEqual(a, b *domain.MeetingProposal) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Title == b.Title && sameTime(a.Start, b.Start) && sameTime(a.End, b.End) &&
		stringsEqual(a.Attendees, b.Attendees) && a.Location == b.Location && a.Agenda == b.Agenda
}

func slotsEqual(a, b []domain.TimeSlot) bool {
	return sliceEqual(a, b, func(x, y domain.TimeSlot) bool {
		return sameTime(x.Start, y.Start) && sameTime(x.End, y.End)
	})
}

func draftEqual(a, b *domain.Draft) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Summary == b.Summary && a.Notes == b.Notes && sectionsEqual(a.Sections, b.Sections) &&
		proposalEqual(a.Meeting, b.Meeting) && slotsEqual(a.AlternativeSlots, b.AlternativeSlots) &&
		sliceEqual(a.PlannedActions, b.PlannedActions, func(x, y domain.PlannedAction) bool {
			return x.Tool == y.Tool && x.Description == y.Description && jsonEqual(x.Arguments, y.Arguments)
		})
}

func feedbackEqual(a, b []domain.Feedback) bool {
	return sliceEqual(a, b, func(x, y domain.Feedback) bool {
		return x.Revision == y.Revision && x.Text == y.Text && sameTime(x.At, y.At)
	})
}

func transcriptEqual(a, b []domain.ChatMessage) bool {
	return sliceEqual(a, b, func(x, y domain.ChatMessage) bool {
		return x.Role == y.Role && x.Content == y.Content && x.ToolCallID == y.ToolCallID &&
			x.Name == y.Name && sliceEqual(x.ToolCalls, y.ToolCalls, toolCallEqual)
	})
}

// toolCallEqual compares tool calls; Extra is opaque provider JSON and only
// has to keep its meaning (PostgreSQL normalises whitespace and key order).
func toolCallEqual(x, y domain.ToolCall) bool {
	return x.ID == y.ID && x.Name == y.Name && x.Arguments == y.Arguments && jsonEqual(x.Extra, y.Extra)
}

func resultEqual(a, b *domain.TaskResult) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sliceEqual(a.Actions, b.Actions, func(x, y domain.ActionResult) bool {
		return x.Tool == y.Tool && x.Summary == y.Summary && jsonEqual(x.Output, y.Output) &&
			sameTime(x.ExecutedAt, y.ExecutedAt)
	})
}

// taskDiff lists the fields in which got differs from want.
func taskDiff(want, got *domain.Task) []string {
	var diff []string
	check := func(field string, ok bool) {
		if !ok {
			diff = append(diff, field)
		}
	}
	check("ID", want.ID == got.ID)
	check("DedupKey", want.DedupKey == got.DedupKey)
	check("Title", want.Title == got.Title)
	check("Instructions", want.Instructions == got.Instructions)
	check("OriginalRequest", want.OriginalRequest == got.OriginalRequest)
	check("AssignerID", want.AssignerID == got.AssignerID)
	check("AssigneeID", want.AssigneeID == got.AssigneeID)
	check("SourceChannel", want.SourceChannel == got.SourceChannel)
	check("Status", want.Status == got.Status)
	check("Revision", want.Revision == got.Revision)
	check("Draft", draftEqual(want.Draft, got.Draft))
	check("Feedback", feedbackEqual(want.Feedback, got.Feedback))
	check("Transcript", transcriptEqual(want.Transcript, got.Transcript))
	check("Result", resultEqual(want.Result, got.Result))
	check("FailureReason", want.FailureReason == got.FailureReason)
	check("Attempt", want.Attempt == got.Attempt)
	check("LeaseExpiresAt", sameTimePtr(want.LeaseExpiresAt, got.LeaseExpiresAt))
	check("CardDeliveredRevision", want.CardDeliveredRevision == got.CardDeliveredRevision)
	check("ReportDeliveredAt", sameTimePtr(want.ReportDeliveredAt, got.ReportDeliveredAt))
	check("ClosureNotifiedAt", sameTimePtr(want.ClosureNotifiedAt, got.ClosureNotifiedAt))
	check("DeliveryFailedSince", sameTimePtr(want.DeliveryFailedSince, got.DeliveryFailedSince))
	check("DeliveryFailures", want.DeliveryFailures == got.DeliveryFailures)
	check("ClosureClaimedUntil", sameTimePtr(want.ClosureClaimedUntil, got.ClosureClaimedUntil))
	check("CreatedAt", sameTime(want.CreatedAt, got.CreatedAt))
	check("UpdatedAt", sameTime(want.UpdatedAt, got.UpdatedAt))
	check("ClosedAt", sameTimePtr(want.ClosedAt, got.ClosedAt))
	return diff
}

// assertTask fails t when got differs from want in any field.
func assertTask(t *testing.T, want, got *domain.Task) {
	t.Helper()
	if got == nil {
		t.Fatalf("task %s: got nil", want.ID)
	}
	if diff := taskDiff(want, got); len(diff) > 0 {
		t.Errorf("task %s differs in %v\nwant: %s\n got: %s", want.ID, diff, dump(want), dump(got))
	}
}

func dump(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	return string(b)
}
