package ports

import (
	"context"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// CRMGateway is read access to the customer-relationship system. The shipped
// implementation is a mock backed by the mock_quotes table; a real CRM
// adapter implements the same interface.
type CRMGateway interface {
	// SearchQuotes returns quotations matching q, newest QuoteDate first.
	SearchQuotes(ctx context.Context, q domain.QuoteQuery) ([]domain.Quote, error)
}

// CalendarGateway is access to employees' calendars. The shipped
// implementation is a mock backed by the mock_meetings table.
type CalendarGateway interface {
	// ListMeetings returns ownerID's meetings that overlap [from, to),
	// ordered by start time.
	ListMeetings(ctx context.Context, ownerID string, from, to time.Time) ([]domain.Meeting, error)

	// CreateMeeting stores m (assigning ID and CreatedAt when empty) and
	// returns it with created=true. When m.IdempotencyKey is non-empty and a
	// meeting with that key exists, that meeting is returned with
	// created=false and nothing is written.
	CreateMeeting(ctx context.Context, m domain.Meeting) (meeting domain.Meeting, created bool, err error)
}
