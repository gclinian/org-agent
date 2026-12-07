package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// QuoteSearchLimit is the maximum number of quotations crm_search_quotes
// returns per call.
const QuoteSearchLimit = 20

// LabelAllPeriods is the label of the unbounded period.
const LabelAllPeriods = "全部期間"

// ErrUnknownPeriod is returned by ResolvePeriod for unsupported period values.
var ErrUnknownPeriod = errors.New("unknown period")

var quarterPattern = regexp.MustCompile(`^(\d{4})-?q([1-4])$`)

// ResolvePeriod turns a QuoteSearchArgs.Period value into a date range
// relative to now, in now's location. from is 00:00 of the first day and to
// is 00:00 of the last day; the range is inclusive, so callers treat to as
// the end of that day. label names the range: "2026Q3" for quarters,
// "2026-11" for months, "2026" for years and LabelAllPeriods for "all".
//
// Supported values (case-insensitive, surrounding blanks ignored):
// last_quarter, this_quarter, last_month, this_month, this_year, all, the
// empty string (same as all), and explicit quarters such as "2026Q3" or
// "2026-Q3". For all, from and to are zero. Anything else returns an error
// wrapping ErrUnknownPeriod.
func ResolvePeriod(period string, now time.Time) (from, to time.Time, label string, err error) {
	loc := now.Location()
	year, month, _ := now.Date()
	quarter := (int(month)-1)/3 + 1

	quarterRange := func(y, q int) (time.Time, time.Time, string) {
		start := time.Date(y, time.Month((q-1)*3+1), 1, 0, 0, 0, 0, loc)
		last := time.Date(y, time.Month(q*3+1), 0, 0, 0, 0, 0, loc)
		return start, last, fmt.Sprintf("%dQ%d", start.Year(), (int(start.Month())-1)/3+1)
	}
	monthRange := func(y int, m time.Month) (time.Time, time.Time, string) {
		start := time.Date(y, m, 1, 0, 0, 0, 0, loc)
		last := time.Date(start.Year(), start.Month()+1, 0, 0, 0, 0, 0, loc)
		return start, last, start.Format("2006-01")
	}

	p := strings.ToLower(strings.TrimSpace(period))
	switch p {
	case "", ports.PeriodAll:
		return time.Time{}, time.Time{}, LabelAllPeriods, nil
	case ports.PeriodThisQuarter:
		from, to, label = quarterRange(year, quarter)
	case ports.PeriodLastQuarter:
		if quarter == 1 {
			from, to, label = quarterRange(year-1, 4)
		} else {
			from, to, label = quarterRange(year, quarter-1)
		}
	case ports.PeriodThisMonth:
		from, to, label = monthRange(year, month)
	case ports.PeriodLastMonth:
		// time.Date normalises month 0 to December of the previous year.
		from, to, label = monthRange(year, month-1)
	case ports.PeriodThisYear:
		from = time.Date(year, time.January, 1, 0, 0, 0, 0, loc)
		to = time.Date(year, time.December, 31, 0, 0, 0, 0, loc)
		label = strconv.Itoa(year)
	default:
		m := quarterPattern.FindStringSubmatch(p)
		if m == nil {
			return time.Time{}, time.Time{}, "", fmt.Errorf("%w: %q", ErrUnknownPeriod, period)
		}
		y, _ := strconv.Atoi(m[1]) // the pattern guarantees four digits
		q, _ := strconv.Atoi(m[2])
		from, to, label = quarterRange(y, q)
	}
	return from, to, label, nil
}

const crmArgHint = `正確範例：{"customer_name":"大安科技","period":"last_quarter"}。`

const crmDescription = `查詢 CRM 系統中某客戶的報價單（報價單號、日期、狀態、品項、金額、付款與交貨條件）。` +
	`當任務需要了解客戶過去或近期的報價內容、金額、談判狀態時使用；只能讀取，不會修改任何資料。` +
	`customer_name 為必填的客戶名稱（可為部分名稱，例如「大安」）。` +
	`期間可用 period 指定相對期間：last_quarter（上一季）、this_quarter（本季）、last_month（上個月）、this_month（本月）、this_year（今年）、all（全部，預設），` +
	`或指定季度如 2026Q3；若需精確日期，改用 date_from / date_to（YYYY-MM-DD，含當日，可只給其中一個），兩者一旦給定即優先於 period。` +
	`每次最多回傳 20 筆，依報價日期由新到舊排序；total_amount 為回傳報價的含稅總額合計（新台幣元）。`

var crmParameters = json.RawMessage(`{
  "type": "object",
  "properties": {
    "customer_name": {
      "type": "string",
      "description": "客戶名稱，可為全名或部分名稱，例如「大安科技」或「大安」。"
    },
    "period": {
      "type": "string",
      "description": "相對期間：last_quarter=上一季、this_quarter=本季、last_month=上個月、this_month=本月、this_year=今年、all=全部期間（預設）；也可指定季度，例如 2026Q3。使用者說「上一季」「上季」時填 last_quarter。"
    },
    "date_from": {
      "type": "string",
      "description": "起始日期 YYYY-MM-DD（含當日）。設定後會取代 period。"
    },
    "date_to": {
      "type": "string",
      "description": "結束日期 YYYY-MM-DD（含當日）。設定後會取代 period。"
    }
  },
  "required": ["customer_name"]
}`)

type crmSearchQuotes struct {
	crm   ports.CRMGateway
	clock ports.Clock
	loc   *time.Location
}

// NewCRMSearchQuotes returns the crm_search_quotes tool. Relative periods are
// resolved against clock.Now() in loc (UTC when nil), and every time in the
// result carries loc's offset. crm and clock must not be nil.
func NewCRMSearchQuotes(crm ports.CRMGateway, clock ports.Clock, loc *time.Location) ports.Tool {
	requireNonNil(ports.ToolCRMSearchQuotes, "CRMGateway", crm == nil)
	requireNonNil(ports.ToolCRMSearchQuotes, "Clock", clock == nil)
	return &crmSearchQuotes{crm: crm, clock: clock, loc: mustLocation(loc)}
}

// Spec implements ports.Tool.
func (t *crmSearchQuotes) Spec() ports.ToolSpec {
	return ports.ToolSpec{
		Name:        ports.ToolCRMSearchQuotes,
		Description: crmDescription,
		Parameters:  crmParameters,
	}
}

// Execute implements ports.Tool.
func (t *crmSearchQuotes) Execute(ctx context.Context, in ports.ToolInput) (ports.ToolResult, error) {
	const name = ports.ToolCRMSearchQuotes
	var args ports.QuoteSearchArgs
	if err := decodeArgs(name, in.Arguments, &args, crmArgHint); err != nil {
		return ports.ToolResult{}, err
	}
	customer := strings.TrimSpace(args.CustomerName)
	if customer == "" {
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "缺少必填參數 customer_name（客戶名稱）。%s", crmArgHint)
	}

	info, from, to, err := t.resolveRange(args)
	if err != nil {
		return ports.ToolResult{}, err
	}

	q := domain.QuoteQuery{Customer: customer, From: from, Limit: QuoteSearchLimit}
	if !to.IsZero() {
		q.To = endOfDay(to)
	}
	quotes, err := t.crm.SearchQuotes(ctx, q)
	if err != nil {
		return ports.ToolResult{}, fmt.Errorf("%s: search quotes: %w", name, err)
	}

	res := ports.QuoteSearchResult{
		CustomerQuery: customer,
		Period:        info,
		Count:         len(quotes),
		Quotes:        make([]domain.Quote, 0, len(quotes)),
	}
	for _, qt := range quotes {
		res.TotalAmount += qt.Total
		qt.QuoteDate = inLoc(qt.QuoteDate, t.loc)
		qt.ValidUntil = inLoc(qt.ValidUntil, t.loc)
		if qt.Items == nil {
			qt.Items = []domain.QuoteItem{}
		}
		res.Quotes = append(res.Quotes, qt)
	}

	content, err := marshalResult(name, res)
	if err != nil {
		return ports.ToolResult{}, err
	}
	return ports.ToolResult{Content: content, Summary: quoteSummary(res)}, nil
}

// resolveRange turns the period arguments into a PeriodInfo plus the first
// and last day of the range (zero when unbounded on that side).
func (t *crmSearchQuotes) resolveRange(args ports.QuoteSearchArgs) (ports.PeriodInfo, time.Time, time.Time, error) {
	const name = ports.ToolCRMSearchQuotes
	dateFrom, dateTo := strings.TrimSpace(args.DateFrom), strings.TrimSpace(args.DateTo)

	if dateFrom == "" && dateTo == "" {
		from, to, label, err := ResolvePeriod(args.Period, t.clock.Now().In(t.loc))
		if err != nil {
			return ports.PeriodInfo{}, time.Time{}, time.Time{}, ports.NewToolArgumentError(name,
				"無法辨識的 period「%s」。請改用 last_quarter、this_quarter、last_month、this_month、this_year、all，或季度如 2026Q3；也可改用 date_from / date_to（YYYY-MM-DD）。",
				args.Period)
		}
		info := ports.PeriodInfo{Label: label}
		if !from.IsZero() {
			info.From, info.To = from.Format(dateLayout), to.Format(dateLayout)
		}
		return info, from, to, nil
	}

	var from, to time.Time
	var err error
	if dateFrom != "" {
		if from, err = parseDate(dateFrom, t.loc); err != nil {
			return ports.PeriodInfo{}, time.Time{}, time.Time{}, ports.NewToolArgumentError(name,
				"date_from「%s」不是有效日期，請使用 YYYY-MM-DD 格式，例如 2026-07-01。", args.DateFrom)
		}
	}
	if dateTo != "" {
		if to, err = parseDate(dateTo, t.loc); err != nil {
			return ports.PeriodInfo{}, time.Time{}, time.Time{}, ports.NewToolArgumentError(name,
				"date_to「%s」不是有效日期，請使用 YYYY-MM-DD 格式，例如 2026-09-30。", args.DateTo)
		}
	}
	if !from.IsZero() && !to.IsZero() && to.Before(from) {
		return ports.PeriodInfo{}, time.Time{}, time.Time{}, ports.NewToolArgumentError(name,
			"date_to（%s）不可早於 date_from（%s），請交換或修正日期。", dateTo, dateFrom)
	}

	info := ports.PeriodInfo{}
	switch {
	case !from.IsZero() && !to.IsZero():
		info.From, info.To = from.Format(dateLayout), to.Format(dateLayout)
		info.Label = info.From + " 至 " + info.To
	case !from.IsZero():
		info.From = from.Format(dateLayout)
		info.Label = info.From + " 起"
	default:
		info.To = to.Format(dateLayout)
		info.Label = "至 " + info.To
	}
	return info, from, to, nil
}

// quoteSummary renders the one-line outcome of a quotation search.
func quoteSummary(res ports.QuoteSearchResult) string {
	if res.Count == 0 {
		return fmt.Sprintf("查無「%s」於%s的報價紀錄", res.CustomerQuery, spaced(res.Period.Label))
	}
	s := fmt.Sprintf("查到「%s」%d 筆報價（%s），合計 %s",
		res.CustomerQuery, res.Count, res.Period.Label, domain.FormatTWD(res.TotalAmount))
	if res.Count >= QuoteSearchLimit {
		s += fmt.Sprintf("（僅列出最新 %d 筆）", QuoteSearchLimit)
	}
	return s
}
