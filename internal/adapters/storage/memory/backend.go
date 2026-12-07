// Package memory provides in-memory implementations of every storage port:
// tasks, employees, the event inbox, the supervisor conversation log, the
// mock CRM and the mock calendar.
// They are semantically identical to the PostgreSQL adapter (both pass the
// storagetest conformance suite) and back the demo mode, unit tests and
// local development. Nothing survives a restart.
package memory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/ports"
)

// Pinger is a ports.Pinger for in-memory storage, which is always reachable.
type Pinger struct{}

var _ ports.Pinger = Pinger{}

// Ping implements ports.Pinger. It only fails when ctx is already done.
func (Pinger) Ping(ctx context.Context) error {
	return ctx.Err()
}

// Backend bundles one in-memory implementation of each storage port.
type Backend struct {
	Tasks         *TaskRepository
	Employees     *EmployeeRepository
	Inbox         *EventInbox
	Conversations *ConversationRepository
	CRM           *CRM
	Calendar      *Calendar
}

// NewBackend returns empty in-memory stores. The calendar stamps CreatedAt,
// and the conversation log the time of an undated turn, from clock (the
// system clock when nil). The conversation log only accepts turns of
// employees in Employees.
func NewBackend(clock ports.Clock) *Backend {
	employees := NewEmployeeRepository()
	return &Backend{
		Tasks:         NewTaskRepository(),
		Employees:     employees,
		Inbox:         NewEventInbox(),
		Conversations: NewConversationRepository(employees, clock),
		CRM:           NewCRM(),
		Calendar:      NewCalendar(clock),
	}
}

// NewDemoBackend returns in-memory stores loaded with the demo dataset
// (employees, mock-channel identities, quotations and calendar seed)
// computed for today, which is interpreted in its own location; pass a time
// in the application time zone (APP_TIMEZONE).
func NewDemoBackend(today time.Time, clock ports.Clock) *Backend {
	b := NewBackend(clock)
	if err := b.LoadDemo(today); err != nil {
		// The demo dataset is static and validated by tests, so failing to
		// load it into empty stores is a programming error.
		panic(fmt.Sprintf("memory: load demo dataset: %v", err))
	}
	return b
}

// LoadDemo loads the demo dataset for today into the stores, replacing
// employees, quotations and seed meetings with the same IDs and rebinding
// the mock-channel identities. Tasks, events and agent-created meetings are
// left untouched.
func (b *Backend) LoadDemo(today time.Time) error {
	for _, e := range demodata.Employees() {
		if err := b.Employees.Upsert(e); err != nil {
			return fmt.Errorf("seed employee %s: %w", e.ID, err)
		}
	}
	for _, id := range demodata.MockIdentities() {
		if err := b.Employees.BindIdentity(context.Background(), id); err != nil {
			return fmt.Errorf("seed identity %s/%s: %w", id.Channel, id.ExternalUserID, err)
		}
	}
	return b.RefreshDemoData(today)
}

// RefreshDemoData moves the demo quotations and the calendar seed to the
// reference day today (interpreted in its own location; pass a time in the
// application time zone), like postgres.SeedDemoData. Employees, identities,
// tasks, events and agent-created meetings are left untouched, so it is the
// one to call when the local date changes while the service keeps running.
// It is safe while requests are served: each store swaps its seed under its
// own lock, so a reader sees the old or the new quotations, and the old or
// the new seed meetings, never a partial set.
func (b *Backend) RefreshDemoData(today time.Time) error {
	if today.IsZero() {
		return errors.New("memory: refresh demo data: zero reference day")
	}
	if err := b.Calendar.ReplaceSeed(demodata.Meetings(today)); err != nil {
		return fmt.Errorf("seed calendar: %w", err)
	}
	b.CRM.ReplaceQuotes(demodata.Quotes(today))
	return nil
}
