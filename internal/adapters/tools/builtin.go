package tools

import (
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// Builtin returns the three built-in tools, ready to pass to NewRegistry:
// crm_search_quotes, calendar_find_free_slots and calendar_create_meeting
// (the only mutating one). loc is the organisation's time zone.
func Builtin(crm ports.CRMGateway, cal ports.CalendarGateway, clock ports.Clock, loc *time.Location) []ports.Tool {
	return []ports.Tool{
		NewCRMSearchQuotes(crm, clock, loc),
		NewCalendarFindFreeSlots(cal, clock, loc),
		NewCalendarCreateMeeting(cal, clock, loc),
	}
}
