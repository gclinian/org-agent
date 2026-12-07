// Package demodata is the authoritative demo dataset of org-agent: the
// organisation chart, the mock-channel identities, the CRM quotations and
// the calendar seed. Every function is pure; dates are computed relative to a
// reference "today" so the demo works on any day of the year.
//
// The SQL seed of the PostgreSQL backend must produce exactly the same data,
// which the storagetest conformance suite verifies on both backends.
package demodata

import (
	"fmt"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// Timezone is the organisation's time zone. All relative dates of the demo
// dataset are meant to be evaluated in it.
const Timezone = "Asia/Taipei"

// Employee IDs.
const (
	EmpBoss     = "emp-boss"
	EmpXiaoming = "emp-xiaoming"
	EmpXiaohua  = "emp-xiaohua"
	EmpMeiling  = "emp-meiling"
	EmpAjie     = "emp-ajie"
)

// External user IDs of the employees on the mock channel (domain.ChannelMock).
const (
	MockBoss     = "mock-boss"
	MockXiaoming = "mock-xiaoming"
	MockXiaohua  = "mock-xiaohua"
	MockMeiling  = "mock-meiling"
	MockAjie     = "mock-ajie"
)

// Quote IDs.
const (
	QuoteDaan01     = "quote-daan-01"
	QuoteDaan02     = "quote-daan-02"
	QuoteHongyuan01 = "quote-hongyuan-01"
	QuoteLianhe01   = "quote-lianhe-01"
	QuoteBeichen01  = "quote-beichen-01"
)

// Customer names used by the quotations.
const (
	CustomerDaan     = "大安科技股份有限公司"
	CustomerHongyuan = "宏遠電子股份有限公司"
	CustomerLianhe   = "聯合精密工業股份有限公司"
	CustomerBeichen  = "北辰生醫科技股份有限公司"
)

// Currency is the currency of every demo quotation.
const Currency = "TWD"

// TaxRatePercent is the business tax applied to every quotation subtotal.
const TaxRatePercent = 5

// QuoteValidityDays is how long a quotation stays valid after its date.
const QuoteValidityDays = 90

// Location returns the organisation time zone. When the tz database is not
// available it falls back to a fixed UTC+8 zone, which is exact for Taiwan
// (no daylight saving time).
func Location() *time.Location {
	loc, err := time.LoadLocation(Timezone)
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// Day returns midnight of t's calendar day in t's own location.
func Day(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// WeekStart returns Monday 00:00 of the week containing today (W0), in
// today's location.
func WeekStart(today time.Time) time.Time {
	day := Day(today)
	back := (int(day.Weekday()) + 6) % 7 // Monday -> 0, Sunday -> 6
	return day.AddDate(0, 0, -back)
}

// NextWeekStart returns Monday 00:00 of the week after today's (W1).
func NextWeekStart(today time.Time) time.Time {
	return WeekStart(today).AddDate(0, 0, 7)
}

// QuarterStart returns 00:00 of the first day of today's calendar quarter (Q).
func QuarterStart(today time.Time) time.Time {
	y, m, _ := today.Date()
	first := time.Month((int(m)-1)/3*3 + 1)
	return time.Date(y, first, 1, 0, 0, 0, 0, today.Location())
}

// LastQuarterStart returns 00:00 of the first day of the previous calendar
// quarter (LQ = Q minus 3 months).
func LastQuarterStart(today time.Time) time.Time {
	return QuarterStart(today).AddDate(0, -3, 0)
}

// LastQuarterEnd returns the last instant of the previous calendar quarter,
// i.e. one nanosecond before Q. Use it as an inclusive upper bound.
func LastQuarterEnd(today time.Time) time.Time {
	return QuarterStart(today).Add(-time.Nanosecond)
}

// Employees returns the organisation chart: one boss, one manager and three
// staff members, all active.
func Employees() []domain.Employee {
	return []domain.Employee{
		{
			ID: EmpBoss, Name: "林志豪", Aliases: []string{"老闆", "林總", "總經理"},
			Role: domain.RoleBoss, Title: "總經理", Department: "總經理室",
			Email: "boss@example.com", Active: true,
		},
		{
			ID: EmpXiaoming, Name: "王小明", Aliases: []string{"小明", "Ming"},
			Role: domain.RoleStaff, Title: "資深業務專員", Department: "業務部",
			Email: "xiaoming@example.com", ManagerID: EmpBoss, Active: true,
		},
		{
			ID: EmpXiaohua, Name: "陳小華", Aliases: []string{"小華"},
			Role: domain.RoleStaff, Title: "業務助理", Department: "業務部",
			Email: "xiaohua@example.com", ManagerID: EmpBoss, Active: true,
		},
		{
			ID: EmpMeiling, Name: "張美玲", Aliases: []string{"美玲", "小美"},
			Role: domain.RoleManager, Title: "財務經理", Department: "財務部",
			Email: "meiling@example.com", ManagerID: EmpBoss, Active: true,
		},
		{
			ID: EmpAjie, Name: "李志傑", Aliases: []string{"阿傑"},
			Role: domain.RoleStaff, Title: "財務專員", Department: "財務部",
			Email: "ajie@example.com", ManagerID: EmpMeiling, Active: true,
		},
	}
}

// MockIdentities returns one mock-channel identity per employee, in the
// order of Employees.
func MockIdentities() []domain.Identity {
	return []domain.Identity{
		{EmployeeID: EmpBoss, Channel: domain.ChannelMock, ExternalUserID: MockBoss},
		{EmployeeID: EmpXiaoming, Channel: domain.ChannelMock, ExternalUserID: MockXiaoming},
		{EmployeeID: EmpXiaohua, Channel: domain.ChannelMock, ExternalUserID: MockXiaohua},
		{EmployeeID: EmpMeiling, Channel: domain.ChannelMock, ExternalUserID: MockMeiling},
		{EmployeeID: EmpAjie, Channel: domain.ChannelMock, ExternalUserID: MockAjie},
	}
}

// quoteSpec is the date-independent part of a demo quotation.
type quoteSpec struct {
	id, customer, contact, ownerID, owner string
	date                                  time.Time
	suffix                                string
	status                                domain.QuoteStatus
	items                                 []domain.QuoteItem
	payment, delivery, notes              string
}

func item(name string, qty int, unit string, price int64) domain.QuoteItem {
	return domain.QuoteItem{Name: name, Quantity: qty, Unit: unit, UnitPrice: price, Amount: int64(qty) * price}
}

// Quotes returns the five demo quotations. today is interpreted in its own
// location and every quote date is midnight of a day in that location.
// The result is in dataset order (not sorted by date).
func Quotes(today time.Time) []domain.Quote {
	q := QuarterStart(today)
	lq := LastQuarterStart(today)
	lianheDate := q.AddDate(0, 0, 5)
	if d := Day(today); d.Before(lianheDate) {
		lianheDate = d
	}

	specs := []quoteSpec{
		{
			id: QuoteDaan01, customer: CustomerDaan, contact: "陳建宏 經理",
			ownerID: EmpXiaoming, owner: "王小明", date: lq.AddDate(0, 0, 47), suffix: "017",
			status: domain.QuoteNegotiating,
			items: []domain.QuoteItem{
				item("工業級邊緣運算閘道器 EG-500", 40, "台", 18500),
				item("設備監控雲平台授權（一年）", 1, "套", 360000),
				item("導入與教育訓練服務", 1, "式", 100000),
			},
			payment: "月結 60 天", delivery: "下單後 6 週交貨",
			notes: "客戶希望總價再降 3%，並將交期由 6 週縮短為 4 週；競爭對手提出相近規格方案。",
		},
		{
			id: QuoteDaan02, customer: CustomerDaan, contact: "陳建宏 經理",
			ownerID: EmpXiaoming, owner: "王小明", date: lq.AddDate(0, 0, 75), suffix: "031",
			status: domain.QuoteSent,
			items: []domain.QuoteItem{
				item("年度維護合約續約（含到場服務）", 1, "式", 180000),
			},
			payment: "簽約後 30 天", delivery: "合約起始日生效",
			notes: "現行維護合約將於下季到期，客戶詢問兩年期方案的折扣。",
		},
		{
			id: QuoteHongyuan01, customer: CustomerHongyuan, contact: "黃淑芬 副理",
			ownerID: EmpXiaoming, owner: "王小明", date: lq.AddDate(0, 0, 20), suffix: "008",
			status: domain.QuoteWon,
			items: []domain.QuoteItem{
				item("智慧製造資料採集模組 DAQ-200", 25, "組", 32000),
				item("系統整合服務", 1, "式", 150000),
			},
			payment: "月結 30 天", delivery: "下單後 4 週交貨",
			notes: "已於上季簽約，第一批已出貨。",
		},
		{
			id: QuoteLianhe01, customer: CustomerLianhe, contact: "吳志明 課長",
			ownerID: EmpXiaohua, owner: "陳小華", date: lianheDate, suffix: "042",
			status: domain.QuoteSent,
			items: []domain.QuoteItem{
				item("機聯網閘道器 EG-300", 60, "台", 12800),
				item("遠端維運授權（一年）", 1, "套", 120000),
			},
			payment: "月結 45 天", delivery: "下單後 5 週交貨",
			notes: "客戶評估中，預計月底前回覆。",
		},
		{
			id: QuoteBeichen01, customer: CustomerBeichen, contact: "林雅婷 經理",
			ownerID: EmpXiaoming, owner: "王小明", date: lq.AddDate(0, 0, -40), suffix: "003",
			status: domain.QuoteLost,
			items: []domain.QuoteItem{
				item("冷鏈溫控監測系統", 1, "套", 560000),
				item("無線感測器節點 TS-10", 80, "個", 2500),
			},
			payment: "月結 30 天", delivery: "下單後 6 週交貨",
			notes: "客戶最終選擇競品，主因為價格與既有系統相容性。",
		},
	}

	quotes := make([]domain.Quote, 0, len(specs))
	for _, s := range specs {
		var subtotal int64
		for _, it := range s.items {
			subtotal += it.Amount
		}
		tax := subtotal * TaxRatePercent / 100
		quotes = append(quotes, domain.Quote{
			ID:            s.id,
			QuoteNo:       fmt.Sprintf("Q-%04d%02d-%s", s.date.Year(), int(s.date.Month()), s.suffix),
			CustomerName:  s.customer,
			ContactName:   s.contact,
			SalesOwnerID:  s.ownerID,
			SalesOwner:    s.owner,
			QuoteDate:     s.date,
			ValidUntil:    s.date.AddDate(0, 0, QuoteValidityDays),
			Status:        s.status,
			Currency:      Currency,
			Subtotal:      subtotal,
			Tax:           tax,
			Total:         subtotal + tax,
			PaymentTerms:  s.payment,
			DeliveryTerms: s.delivery,
			Items:         s.items,
			Notes:         s.notes,
		})
	}
	return quotes
}

// meetingSpec is the date-independent part of a seed meeting.
type meetingSpec struct {
	id, ownerID     string
	week, weekday   int // week 0 = W0, 1 = W1; weekday 0 = Monday
	start, end      string
	title, location string
}

// meetingSpecs lists the calendar seed in dataset order.
func meetingSpecs() []meetingSpec {
	return []meetingSpec{
		{"seed-mtg-w0-mon", EmpXiaoming, 0, 0, "09:30", "10:30", "業務部週會", "3F 大會議室"},
		{"seed-mtg-w0-tue", EmpXiaoming, 0, 1, "14:00", "15:30", "客戶拜訪：宏遠電子", "宏遠電子新竹廠"},
		{"seed-mtg-w0-wed", EmpXiaoming, 0, 2, "10:00", "11:00", "報價審查會議", "3F 小會議室"},
		{"seed-mtg-w0-thu", EmpXiaoming, 0, 3, "15:00", "16:00", "產品教育訓練", "線上會議"},
		{"seed-mtg-w0-fri", EmpXiaoming, 0, 4, "13:30", "14:30", "一對一面談（林總）", "總經理室"},
		{"seed-mtg-w1-mon", EmpXiaoming, 1, 0, "09:30", "10:30", "業務部週會", "3F 大會議室"},
		{"seed-mtg-w1-tue", EmpXiaoming, 1, 1, "10:00", "12:00", "客戶拜訪：聯合精密", "聯合精密台中廠"},
		{"seed-mtg-w1-wed1", EmpXiaoming, 1, 2, "10:00", "11:30", "新產品說明會", "2F 訓練教室"},
		{"seed-mtg-w1-wed2", EmpXiaoming, 1, 2, "13:00", "14:00", "供應商午餐會報", "1F 交誼廳"},
		{"seed-mtg-w1-wed3", EmpXiaoming, 1, 2, "16:00", "17:00", "內部專案同步", "線上會議"},
		{"seed-mtg-w1-thu1", EmpXiaoming, 1, 3, "09:00", "10:00", "業務部晨會", "3F 大會議室"},
		{"seed-mtg-w1-thu2", EmpXiaoming, 1, 3, "14:00", "15:00", "報價審查會議", "3F 小會議室"},
		{"seed-mtg-w1-fri", EmpXiaoming, 1, 4, "15:00", "16:00", "月度業績檢討", "3F 大會議室"},
		{"seed-mtg-hua-w1", EmpXiaohua, 1, 2, "14:00", "15:00", "訂單對帳", "線上會議"},
	}
}

// At returns the given wall-clock time ("15:04") on day, in day's location.
// It panics on a malformed clock string, which can only be a programming
// error in a fixture.
func At(day time.Time, clock string) time.Time {
	var h, m int
	if _, err := fmt.Sscanf(clock, "%d:%d", &h, &m); err != nil {
		panic(fmt.Sprintf("demodata: bad clock %q: %v", clock, err))
	}
	y, mo, d := day.Date()
	return time.Date(y, mo, d, h, m, 0, 0, day.Location())
}

// Meetings returns the calendar seed: the meetings of today's week (W0) and
// the following week (W1), all with Source seed, ordered as listed in the
// dataset. Times are in today's location. CreatedAt is left zero; the
// calendar that stores them assigns it.
func Meetings(today time.Time) []domain.Meeting {
	w0 := WeekStart(today)
	specs := meetingSpecs()
	out := make([]domain.Meeting, 0, len(specs))
	for _, s := range specs {
		day := w0.AddDate(0, 0, 7*s.week+s.weekday)
		out = append(out, domain.Meeting{
			ID:       s.id,
			OwnerID:  s.ownerID,
			Title:    s.title,
			Start:    At(day, s.start),
			End:      At(day, s.end),
			Location: s.location,
			Source:   domain.MeetingSourceSeed,
		})
	}
	return out
}
