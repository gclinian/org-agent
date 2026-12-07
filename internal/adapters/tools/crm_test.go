package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func TestResolvePeriod(t *testing.T) {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, taipei) }
	jan := at(2027, 1, 15, 9, 30)
	dec := at(2026, 12, 8, 23, 59)
	mar31 := at(2026, 3, 31, 12, 0)

	tests := []struct {
		name     string
		period   string
		now      time.Time
		from, to time.Time
		label    string
	}{
		{"last quarter in January", "last_quarter", jan, date(2026, 10, 1), date(2026, 12, 31), "2026Q4"},
		{"this quarter in January", "this_quarter", jan, date(2027, 1, 1), date(2027, 3, 31), "2027Q1"},
		{"last month in January", "last_month", jan, date(2026, 12, 1), date(2026, 12, 31), "2026-12"},
		{"this month in January", "this_month", jan, date(2027, 1, 1), date(2027, 1, 31), "2027-01"},
		{"this year", "this_year", jan, date(2027, 1, 1), date(2027, 12, 31), "2027"},
		{"last quarter in December", "last_quarter", dec, date(2026, 7, 1), date(2026, 9, 30), "2026Q3"},
		{"this quarter in December", "this_quarter", dec, date(2026, 10, 1), date(2026, 12, 31), "2026Q4"},
		{"last month in December", "last_month", dec, date(2026, 11, 1), date(2026, 11, 30), "2026-11"},
		{"last month into February", "last_month", at(2028, 3, 31, 8, 0), date(2028, 2, 1), date(2028, 2, 29), "2028-02"},
		{"last quarter at quarter end", "last_quarter", mar31, date(2025, 10, 1), date(2025, 12, 31), "2025Q4"},
		{"explicit quarter", "2026Q3", dec, date(2026, 7, 1), date(2026, 9, 30), "2026Q3"},
		{"explicit quarter lower case", "2025q1", dec, date(2025, 1, 1), date(2025, 3, 31), "2025Q1"},
		{"explicit quarter with dash", " 2026-Q2 ", dec, date(2026, 4, 1), date(2026, 6, 30), "2026Q2"},
		{"case-insensitive keyword", "LAST_QUARTER", dec, date(2026, 7, 1), date(2026, 9, 30), "2026Q3"},
		{"all", "all", dec, time.Time{}, time.Time{}, LabelAllPeriods},
		{"empty means all", "", dec, time.Time{}, time.Time{}, LabelAllPeriods},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			from, to, label, err := ResolvePeriod(tc.period, tc.now)
			if err != nil {
				t.Fatalf("ResolvePeriod(%q): %v", tc.period, err)
			}
			if !from.Equal(tc.from) || !to.Equal(tc.to) || label != tc.label {
				t.Fatalf("ResolvePeriod(%q) = %v, %v, %q; want %v, %v, %q", tc.period, from, to, label, tc.from, tc.to, tc.label)
			}
			if !from.IsZero() && (from.Location() != taipei || to.Location() != taipei) {
				t.Fatalf("range not in now's location: %v / %v", from.Location(), to.Location())
			}
		})
	}
}

func TestResolvePeriodRejectsBadInput(t *testing.T) {
	for _, p := range []string{"next_year", "2026Q5", "2026Q0", "Q3", "26Q3", "2026 Q3", "上一季", "2026-13"} {
		if _, _, _, err := ResolvePeriod(p, at(2026, 12, 8, 10, 0)); !errors.Is(err, ErrUnknownPeriod) {
			t.Errorf("ResolvePeriod(%q) err = %v, want ErrUnknownPeriod", p, err)
		}
	}
}

func sampleQuotes() []domain.Quote {
	return []domain.Quote{
		{
			ID: "q2", QuoteNo: "Q-2026-0915", CustomerName: "大安科技股份有限公司",
			QuoteDate:  time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC),
			ValidUntil: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
			Status:     domain.QuoteNegotiating, Currency: "TWD", Total: 819000,
			Items: []domain.QuoteItem{{Name: "伺服器", Quantity: 1, UnitPrice: 780000, Amount: 780000}},
		},
		{
			ID: "q1", QuoteNo: "Q-2026-0710", CustomerName: "大安科技股份有限公司",
			QuoteDate: time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC),
			Status:    domain.QuoteSent, Currency: "TWD", Total: 630000,
		},
	}
}

func newCRMTool(crm *fakeCRM) ports.Tool {
	return NewCRMSearchQuotes(crm, fixedClock{at(2026, 12, 8, 10, 0)}, taipei)
}

func TestCRMSearchQuotesLastQuarter(t *testing.T) {
	crm := &fakeCRM{quotes: sampleQuotes()}
	tool := newCRMTool(crm)

	res, err := tool.Execute(context.Background(), ports.ToolInput{
		Arguments: json.RawMessage(`{"customer_name":"  大安科技 ","period":"last_quarter"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	q := crm.lastQuery(t)
	wantFrom := at(2026, 7, 1, 0, 0)
	wantTo := time.Date(2026, 9, 30, 23, 59, 59, 999999999, taipei)
	if q.Customer != "大安科技" || !q.From.Equal(wantFrom) || !q.To.Equal(wantTo) || q.Limit != QuoteSearchLimit {
		t.Fatalf("query = %+v", q)
	}

	if want := "查到「大安科技」2 筆報價（2026Q3），合計 NT$1,449,000"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
	got := decodeContent[ports.QuoteSearchResult](t, res)
	if got.CustomerQuery != "大安科技" || got.Count != 2 || got.TotalAmount != 1449000 {
		t.Fatalf("result = %+v", got)
	}
	if got.Period != (ports.PeriodInfo{Label: "2026Q3", From: "2026-07-01", To: "2026-09-30"}) {
		t.Fatalf("period = %+v", got.Period)
	}
	if got.Quotes[0].QuoteNo != "Q-2026-0915" || len(got.Quotes[0].Items) != 1 {
		t.Fatalf("quotes = %+v", got.Quotes)
	}

	// Times carry the organisation's offset; the zero time stays zero.
	raw := string(res.Content)
	if !strings.Contains(raw, `"quote_date":"2026-09-15T08:00:00+08:00"`) {
		t.Fatalf("quote_date not converted to +08:00: %s", raw)
	}
	if !got.Quotes[1].ValidUntil.IsZero() {
		t.Fatalf("zero valid_until changed: %v", got.Quotes[1].ValidUntil)
	}
	if !strings.Contains(raw, `"items":[]`) || strings.Contains(raw, "null") {
		t.Fatalf("nil items must be []: %s", raw)
	}
}

func TestCRMSearchQuotesEmptyResult(t *testing.T) {
	crm := &fakeCRM{}
	res, err := newCRMTool(crm).Execute(context.Background(), ports.ToolInput{
		Arguments: json.RawMessage(`{"customer_name":"大安科技","period":"2026Q3"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "查無「大安科技」於 2026Q3 的報價紀錄"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
	if !strings.Contains(string(res.Content), `"quotes":[]`) {
		t.Fatalf("empty quotes must be []: %s", res.Content)
	}
	got := decodeContent[ports.QuoteSearchResult](t, res)
	if got.Count != 0 || got.TotalAmount != 0 || got.Quotes == nil {
		t.Fatalf("result = %+v", got)
	}
}

func TestCRMSearchQuotesAllPeriods(t *testing.T) {
	crm := &fakeCRM{}
	res, err := newCRMTool(crm).Execute(context.Background(), ports.ToolInput{
		Arguments: json.RawMessage(`{"customer_name":"大安"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	q := crm.lastQuery(t)
	if !q.From.IsZero() || !q.To.IsZero() {
		t.Fatalf("all must be unbounded: %+v", q)
	}
	if want := "查無「大安」於全部期間的報價紀錄"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
	got := decodeContent[ports.QuoteSearchResult](t, res)
	if got.Period != (ports.PeriodInfo{Label: LabelAllPeriods}) {
		t.Fatalf("period = %+v", got.Period)
	}
}

func TestCRMSearchQuotesExplicitDates(t *testing.T) {
	tests := []struct {
		name     string
		args     string
		from, to time.Time
		period   ports.PeriodInfo
	}{
		{
			"both dates override period",
			`{"customer_name":"大安","period":"this_month","date_from":"2026-08-01","date_to":"2026-08-31"}`,
			at(2026, 8, 1, 0, 0), time.Date(2026, 8, 31, 23, 59, 59, 999999999, taipei),
			ports.PeriodInfo{Label: "2026-08-01 至 2026-08-31", From: "2026-08-01", To: "2026-08-31"},
		},
		{
			"from only",
			`{"customer_name":"大安","period":"garbage","date_from":"2026-08-01"}`,
			at(2026, 8, 1, 0, 0), time.Time{},
			ports.PeriodInfo{Label: "2026-08-01 起", From: "2026-08-01"},
		},
		{
			"to only",
			`{"customer_name":"大安","date_to":"2026-08-31"}`,
			time.Time{}, time.Date(2026, 8, 31, 23, 59, 59, 999999999, taipei),
			ports.PeriodInfo{Label: "至 2026-08-31", To: "2026-08-31"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			crm := &fakeCRM{}
			res, err := newCRMTool(crm).Execute(context.Background(), ports.ToolInput{Arguments: json.RawMessage(tc.args)})
			if err != nil {
				t.Fatal(err)
			}
			q := crm.lastQuery(t)
			if !q.From.Equal(tc.from) || !q.To.Equal(tc.to) {
				t.Fatalf("query range = %v .. %v, want %v .. %v", q.From, q.To, tc.from, tc.to)
			}
			if got := decodeContent[ports.QuoteSearchResult](t, res).Period; got != tc.period {
				t.Fatalf("period = %+v, want %+v", got, tc.period)
			}
		})
	}
}

func TestCRMSearchQuotesArgumentErrors(t *testing.T) {
	tests := []struct {
		name, args, wantInMsg string
	}{
		{"missing customer", `{"period":"last_quarter"}`, "customer_name"},
		{"blank customer", `{"customer_name":"   "}`, "customer_name"},
		{"bad period", `{"customer_name":"大安","period":"next_decade"}`, "last_quarter"},
		{"bad date_from", `{"customer_name":"大安","date_from":"2026/07/01"}`, "YYYY-MM-DD"},
		{"bad date_to", `{"customer_name":"大安","date_to":"2026-02-30"}`, "YYYY-MM-DD"},
		{"reversed dates", `{"customer_name":"大安","date_from":"2026-09-01","date_to":"2026-08-01"}`, "不可早於"},
		{"wrong type", `{"customer_name":123}`, "customer_name"},
		{"not an object", `["大安"]`, "JSON 物件"},
		{"malformed JSON", `{"customer_name":`, "JSON 物件"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			crm := &fakeCRM{}
			_, err := newCRMTool(crm).Execute(context.Background(), ports.ToolInput{Arguments: json.RawMessage(tc.args)})
			requireArgErr(t, err)
			if !strings.Contains(err.Error(), tc.wantInMsg) {
				t.Fatalf("message %q does not mention %q", err, tc.wantInMsg)
			}
			if len(crm.queries) != 0 {
				t.Fatal("gateway must not be called with invalid arguments")
			}
		})
	}
}

func TestCRMSearchQuotesGatewayError(t *testing.T) {
	dbDown := errors.New("connection refused")
	_, err := newCRMTool(&fakeCRM{err: dbDown}).Execute(context.Background(), ports.ToolInput{
		Arguments: json.RawMessage(`{"customer_name":"大安"}`),
	})
	if !errors.Is(err, dbDown) {
		t.Fatalf("err = %v, want wrapped gateway error", err)
	}
	if ports.IsToolArgumentError(err) {
		t.Fatal("gateway failure must not be an argument error")
	}
}

func TestCRMSearchQuotesLimitNotice(t *testing.T) {
	quotes := make([]domain.Quote, QuoteSearchLimit)
	for i := range quotes {
		quotes[i] = domain.Quote{ID: "q", Total: 100}
	}
	res, err := newCRMTool(&fakeCRM{quotes: quotes}).Execute(context.Background(), ports.ToolInput{
		Arguments: json.RawMessage(`{"customer_name":"大安","period":"this_year"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "查到「大安」20 筆報價（2026），合計 NT$2,000（僅列出最新 20 筆）"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
}

func TestCRMSearchQuotesSpec(t *testing.T) {
	s := newCRMTool(&fakeCRM{}).Spec()
	if s.Name != ports.ToolCRMSearchQuotes || s.Mutating {
		t.Fatalf("spec = %+v", s)
	}
}
