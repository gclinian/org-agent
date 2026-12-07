package domain

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// QuoteStatus is the lifecycle of a customer quotation in the CRM.
type QuoteStatus string

const (
	QuoteDraft       QuoteStatus = "draft"
	QuoteSent        QuoteStatus = "sent"
	QuoteNegotiating QuoteStatus = "negotiating"
	QuoteWon         QuoteStatus = "won"
	QuoteLost        QuoteStatus = "lost"
)

// QuoteItem is one line of a quotation. Money is whole New Taiwan dollars.
type QuoteItem struct {
	Name      string `json:"name"`
	Quantity  int    `json:"quantity"`
	Unit      string `json:"unit,omitempty"`
	UnitPrice int64  `json:"unit_price"`
	Amount    int64  `json:"amount"`
}

// Quote is a customer quotation as the CRM reports it.
type Quote struct {
	ID            string      `json:"id"`
	QuoteNo       string      `json:"quote_no"`
	CustomerName  string      `json:"customer_name"`
	ContactName   string      `json:"contact_name,omitempty"`
	SalesOwnerID  string      `json:"sales_owner_id,omitempty"`
	SalesOwner    string      `json:"sales_owner,omitempty"`
	QuoteDate     time.Time   `json:"quote_date"`
	ValidUntil    time.Time   `json:"valid_until"`
	Status        QuoteStatus `json:"status"`
	Currency      string      `json:"currency"`
	Subtotal      int64       `json:"subtotal"`
	Tax           int64       `json:"tax"`
	Total         int64       `json:"total_amount"`
	PaymentTerms  string      `json:"payment_terms,omitempty"`
	DeliveryTerms string      `json:"delivery_terms,omitempty"`
	Items         []QuoteItem `json:"items"`
	Notes         string      `json:"notes,omitempty"`
}

// QuoteQuery filters quotations. Customer is matched as a case-insensitive
// substring of the customer name; From/To bound QuoteDate inclusively and are
// ignored when zero.
type QuoteQuery struct {
	Customer string
	From     time.Time
	To       time.Time
	Limit    int
}

// MeetingSource says who put a meeting on the calendar.
type MeetingSource string

const (
	MeetingSourceSeed  MeetingSource = "seed"
	MeetingSourceAgent MeetingSource = "agent"
)

// Meeting is a calendar entry owned by one employee.
type Meeting struct {
	ID        string        `json:"id"`
	OwnerID   string        `json:"owner_id"`
	Title     string        `json:"title"`
	Start     time.Time     `json:"start"`
	End       time.Time     `json:"end"`
	Attendees []string      `json:"attendees,omitempty"`
	Location  string        `json:"location,omitempty"`
	Agenda    string        `json:"agenda,omitempty"`
	Source    MeetingSource `json:"source"`
	TaskID    string        `json:"task_id,omitempty"`
	// IdempotencyKey makes CreateMeeting safe to retry: a second create with
	// the same non-empty key returns the first meeting instead of a new one.
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// TimeSlot is a half-open interval [Start, End).
type TimeSlot struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// Overlaps reports whether two half-open intervals intersect.
func (s TimeSlot) Overlaps(o TimeSlot) bool {
	return s.Start.Before(o.End) && o.Start.Before(s.End)
}

var weekdayZH = [...]string{"日", "一", "二", "三", "四", "五", "六"}

// WeekdayZH returns the single-character Chinese weekday name (日一二三四五六).
func WeekdayZH(t time.Time) string { return weekdayZH[t.Weekday()] }

// FormatTimeRange renders an interval for humans in the interval's own
// location, e.g. "12/16（三）14:00–15:00". Callers convert to the display
// time zone first.
func FormatTimeRange(start, end time.Time) string {
	end = end.In(start.Location())
	day := fmt.Sprintf("%d/%d（%s）", int(start.Month()), start.Day(), WeekdayZH(start))
	if start.Year() == end.Year() && start.YearDay() == end.YearDay() {
		return fmt.Sprintf("%s%s–%s", day, start.Format("15:04"), end.Format("15:04"))
	}
	return fmt.Sprintf("%s%s – %d/%d（%s）%s", day, start.Format("15:04"),
		int(end.Month()), end.Day(), WeekdayZH(end), end.Format("15:04"))
}

// FormatTWD renders whole New Taiwan dollars with thousands separators,
// e.g. 1260000 -> "NT$1,260,000".
func FormatTWD(amount int64) string {
	neg := amount < 0
	if neg {
		amount = -amount
	}
	digits := strconv.FormatInt(amount, 10)
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	if neg {
		return "-NT$" + b.String()
	}
	return "NT$" + b.String()
}
