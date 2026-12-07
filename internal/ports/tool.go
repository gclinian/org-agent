package ports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gclinian/org-agent/internal/domain"
)

// ToolInput is one tool invocation.
type ToolInput struct {
	// Arguments is the JSON object the model (or a PlannedAction) supplied.
	Arguments json.RawMessage
	// Actor is the employee on whose behalf the tool runs; tools scope data
	// access to it (e.g. whose calendar to read).
	Actor domain.Employee
	// TaskID is the task being worked on, when there is one.
	TaskID string
	// IdempotencyKey is set for mutating tools: running the tool again with
	// the same key must not repeat the side effect.
	IdempotencyKey string
}

// ToolResult is what a tool returns.
type ToolResult struct {
	// Content is a JSON document handed back to the model verbatim.
	Content json.RawMessage
	// Summary is a one-line human-readable outcome in Traditional Chinese,
	// used in audit logs and reports ("已建立會議「…」12/16（三）14:00–15:00").
	Summary string
}

// Tool is a capability an agent can call. Built-in tools wrap the CRM and
// calendar gateways; an MCP client would expose remote tools through the
// same interface (see ToolProvider).
type Tool interface {
	Spec() ToolSpec
	Execute(ctx context.Context, in ToolInput) (ToolResult, error)
}

// ErrToolNotFound is returned when a tool name is not registered.
var ErrToolNotFound = errors.New("tool not found")

// ToolArgumentError means the caller supplied arguments the tool cannot use.
// Agents feed its message back to the model so it can correct itself; any
// other error from Execute is an infrastructure failure.
type ToolArgumentError struct {
	Tool    string
	Message string
}

func (e *ToolArgumentError) Error() string {
	return fmt.Sprintf("invalid arguments for tool %s: %s", e.Tool, e.Message)
}

// NewToolArgumentError builds a *ToolArgumentError.
func NewToolArgumentError(tool, format string, args ...any) error {
	return &ToolArgumentError{Tool: tool, Message: fmt.Sprintf(format, args...)}
}

// IsToolArgumentError reports whether err is (or wraps) a ToolArgumentError.
func IsToolArgumentError(err error) bool {
	var e *ToolArgumentError
	return errors.As(err, &e)
}

// ToolRegistry is the set of tools available to agents and the orchestrator.
type ToolRegistry interface {
	// Register adds tools; a duplicate name is an error.
	Register(tools ...Tool) error
	Get(name string) (Tool, bool)
	// Specs lists tool specs sorted by name. Mutating tools are included
	// only when includeMutating is true.
	Specs(includeMutating bool) []ToolSpec
	// Execute runs the named tool, or returns ErrToolNotFound.
	Execute(ctx context.Context, name string, in ToolInput) (ToolResult, error)
}

// ToolProvider is the extension point for external tool sources. An MCP
// (Model Context Protocol) client adapter implements it by listing a server's
// tools and wrapping each one as a Tool; the composition root registers the
// result in the ToolRegistry. Nothing in the core changes.
type ToolProvider interface {
	Name() string
	Tools(ctx context.Context) ([]Tool, error)
}

// Names of the built-in tools.
const (
	ToolCRMSearchQuotes       = "crm_search_quotes"
	ToolCalendarFindFreeSlots = "calendar_find_free_slots"
	ToolCalendarCreateMeeting = "calendar_create_meeting"
)

// ---- Wire contracts of the built-in tools ---------------------------------
// These structs are the JSON the tools accept and return. They live here so
// tools, agents and the mock LLM agree on one definition.

// QuoteSearchArgs are the arguments of crm_search_quotes.
type QuoteSearchArgs struct {
	// CustomerName is a full or partial customer name, e.g. "大安科技".
	CustomerName string `json:"customer_name"`
	// Period is one of: last_quarter, this_quarter, last_month, this_month,
	// this_year, all, or an explicit quarter such as "2026Q3".
	// Empty means all. DateFrom/DateTo (YYYY-MM-DD) override it when set.
	Period   string `json:"period,omitempty"`
	DateFrom string `json:"date_from,omitempty"`
	DateTo   string `json:"date_to,omitempty"`
}

// Period values accepted by QuoteSearchArgs.Period.
const (
	PeriodLastQuarter = "last_quarter"
	PeriodThisQuarter = "this_quarter"
	PeriodLastMonth   = "last_month"
	PeriodThisMonth   = "this_month"
	PeriodThisYear    = "this_year"
	PeriodAll         = "all"
)

// PeriodInfo echoes the resolved date range of a query (dates are YYYY-MM-DD;
// both empty for "all").
type PeriodInfo struct {
	Label string `json:"label"`
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
}

// QuoteSearchResult is the result of crm_search_quotes.
type QuoteSearchResult struct {
	CustomerQuery string         `json:"customer_query"`
	Period        PeriodInfo     `json:"period"`
	Count         int            `json:"count"`
	TotalAmount   int64          `json:"total_amount"`
	Quotes        []domain.Quote `json:"quotes"`
}

// Values accepted by FreeSlotsArgs.PartOfDay.
const (
	PartOfDayMorning   = "morning"   // 09:00–12:00
	PartOfDayAfternoon = "afternoon" // 13:00–18:00
	PartOfDayAny       = "any"       // 09:00–12:00 and 13:00–18:00
)

// FreeSlotsArgs are the arguments of calendar_find_free_slots. The calendar
// searched is always the acting employee's own.
type FreeSlotsArgs struct {
	// DateFrom and DateTo are inclusive local dates (YYYY-MM-DD). DateTo
	// defaults to DateFrom.
	DateFrom string `json:"date_from"`
	DateTo   string `json:"date_to,omitempty"`
	// PartOfDay defaults to "any".
	PartOfDay string `json:"part_of_day,omitempty"`
	// DurationMinutes defaults to 60.
	DurationMinutes int `json:"duration_minutes,omitempty"`
}

// BusySlot is an existing meeting inside the searched range.
type BusySlot struct {
	Title string          `json:"title"`
	Slot  domain.TimeSlot `json:"slot"`
}

// FreeSlotsResult is the result of calendar_find_free_slots. Times carry the
// organisation's UTC offset. FreeSlots is chronological; candidate start
// times are aligned to 30 minutes, on weekdays, inside working hours.
type FreeSlotsResult struct {
	Owner           string            `json:"owner"`
	Timezone        string            `json:"timezone"`
	DateFrom        string            `json:"date_from"`
	DateTo          string            `json:"date_to"`
	PartOfDay       string            `json:"part_of_day"`
	DurationMinutes int               `json:"duration_minutes"`
	Busy            []BusySlot        `json:"busy"`
	FreeSlots       []domain.TimeSlot `json:"free_slots"`
}

// CreateMeetingResult is the result of calendar_create_meeting, whose
// arguments are a domain.MeetingProposal. Created is false when the
// idempotency key matched a meeting that already existed.
type CreateMeetingResult struct {
	Meeting domain.Meeting `json:"meeting"`
	Created bool           `json:"created"`
}
