package demodata

import (
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

func taipei(t *testing.T) *time.Location {
	t.Helper()
	loc := Location()
	if _, off := time.Date(2026, 12, 8, 0, 0, 0, 0, loc).Zone(); off != 8*3600 {
		t.Fatalf("Location offset = %d, want +8h", off)
	}
	return loc
}

// referenceDays covers mid-quarter, early quarter, a Sunday and a year
// boundary.
func referenceDays(t *testing.T) []time.Time {
	loc := taipei(t)
	return []time.Time{
		time.Date(2026, 12, 8, 10, 0, 0, 0, loc),  // Tuesday, Q4
		time.Date(2026, 10, 2, 23, 59, 0, 0, loc), // Friday, two days into Q4
		time.Date(2026, 6, 14, 8, 0, 0, 0, loc),   // Sunday, Q2
		time.Date(2027, 1, 3, 12, 0, 0, 0, loc),   // Sunday, Q1, week starts in 2026
	}
}

func date(loc *time.Location, y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

func TestCalendarHelpers(t *testing.T) {
	loc := taipei(t)
	cases := []struct {
		today     time.Time
		w0, q, lq time.Time
	}{
		{time.Date(2026, 12, 8, 10, 0, 0, 0, loc), date(loc, 2026, 12, 7), date(loc, 2026, 10, 1), date(loc, 2026, 7, 1)},
		{time.Date(2026, 12, 7, 0, 0, 0, 0, loc), date(loc, 2026, 12, 7), date(loc, 2026, 10, 1), date(loc, 2026, 7, 1)},
		{time.Date(2026, 12, 13, 23, 59, 59, 0, loc), date(loc, 2026, 12, 7), date(loc, 2026, 10, 1), date(loc, 2026, 7, 1)},
		{time.Date(2027, 1, 3, 12, 0, 0, 0, loc), date(loc, 2026, 12, 28), date(loc, 2027, 1, 1), date(loc, 2026, 10, 1)},
		{time.Date(2026, 3, 31, 9, 0, 0, 0, loc), date(loc, 2026, 3, 30), date(loc, 2026, 1, 1), date(loc, 2025, 10, 1)},
	}
	for _, c := range cases {
		if got := WeekStart(c.today); !got.Equal(c.w0) {
			t.Errorf("WeekStart(%v) = %v, want %v", c.today, got, c.w0)
		}
		if got := NextWeekStart(c.today); !got.Equal(c.w0.AddDate(0, 0, 7)) {
			t.Errorf("NextWeekStart(%v) = %v", c.today, got)
		}
		if got := QuarterStart(c.today); !got.Equal(c.q) {
			t.Errorf("QuarterStart(%v) = %v, want %v", c.today, got, c.q)
		}
		if got := LastQuarterStart(c.today); !got.Equal(c.lq) {
			t.Errorf("LastQuarterStart(%v) = %v, want %v", c.today, got, c.lq)
		}
		if got := LastQuarterEnd(c.today); !got.Equal(c.q.Add(-time.Nanosecond)) {
			t.Errorf("LastQuarterEnd(%v) = %v", c.today, got)
		}
	}
}

func TestEmployees(t *testing.T) {
	emps := Employees()
	want := map[string]struct {
		name, manager string
		role          domain.Role
	}{
		EmpBoss:     {"林志豪", "", domain.RoleBoss},
		EmpXiaoming: {"王小明", EmpBoss, domain.RoleStaff},
		EmpXiaohua:  {"陳小華", EmpBoss, domain.RoleStaff},
		EmpMeiling:  {"張美玲", EmpBoss, domain.RoleManager},
		EmpAjie:     {"李志傑", EmpMeiling, domain.RoleStaff},
	}
	if len(emps) != len(want) {
		t.Fatalf("got %d employees, want %d", len(emps), len(want))
	}
	for _, e := range emps {
		w, ok := want[e.ID]
		if !ok {
			t.Fatalf("unexpected employee %q", e.ID)
		}
		if e.Name != w.name || e.ManagerID != w.manager || e.Role != w.role || !e.Active {
			t.Errorf("employee %s = %+v", e.ID, e)
		}
		if e.Email == "" || e.Title == "" || e.Department == "" || len(e.Aliases) == 0 {
			t.Errorf("employee %s has empty fields: %+v", e.ID, e)
		}
	}
	byID := map[string]domain.Employee{}
	for _, e := range emps {
		byID[e.ID] = e
	}
	if !byID[EmpXiaoming].MatchesName("小明") || !byID[EmpXiaoming].MatchesName("ming") {
		t.Error("王小明 must match 小明 and Ming")
	}
	if !byID[EmpMeiling].MatchesName("小美") || !byID[EmpBoss].MatchesName("林總") {
		t.Error("aliases not matched")
	}
}

func TestMockIdentities(t *testing.T) {
	ids := MockIdentities()
	emps := Employees()
	if len(ids) != len(emps) {
		t.Fatalf("got %d identities", len(ids))
	}
	seen := map[string]bool{}
	for i, id := range ids {
		if id.Channel != domain.ChannelMock || id.EmployeeID != emps[i].ID {
			t.Errorf("identity %d = %+v", i, id)
		}
		if !strings.HasPrefix(id.ExternalUserID, "mock-") || seen[id.ExternalUserID] {
			t.Errorf("bad external id %q", id.ExternalUserID)
		}
		seen[id.ExternalUserID] = true
	}
	if ids[1].ExternalUserID != MockXiaoming {
		t.Errorf("xiaoming identity = %q", ids[1].ExternalUserID)
	}
}

func TestQuotesArithmetic(t *testing.T) {
	for _, today := range referenceDays(t) {
		for _, q := range Quotes(today) {
			var sum int64
			for _, it := range q.Items {
				if it.Amount != int64(it.Quantity)*it.UnitPrice {
					t.Errorf("%s item %q amount %d != %d x %d", q.ID, it.Name, it.Amount, it.Quantity, it.UnitPrice)
				}
				if it.Unit == "" {
					t.Errorf("%s item %q has no unit", q.ID, it.Name)
				}
				sum += it.Amount
			}
			if q.Subtotal != sum {
				t.Errorf("%s subtotal %d != items %d", q.ID, q.Subtotal, sum)
			}
			if q.Tax*100 != q.Subtotal*TaxRatePercent {
				t.Errorf("%s tax %d is not 5%% of %d", q.ID, q.Tax, q.Subtotal)
			}
			if q.Total != q.Subtotal+q.Tax {
				t.Errorf("%s total %d != %d + %d", q.ID, q.Total, q.Subtotal, q.Tax)
			}
			if q.Currency != "TWD" {
				t.Errorf("%s currency %q", q.ID, q.Currency)
			}
			if !q.ValidUntil.Equal(q.QuoteDate.AddDate(0, 0, 90)) {
				t.Errorf("%s valid until %v", q.ID, q.ValidUntil)
			}
			if !q.QuoteDate.Equal(Day(q.QuoteDate)) || q.QuoteDate.Location() != today.Location() {
				t.Errorf("%s quote date %v is not midnight in today's location", q.ID, q.QuoteDate)
			}
			if wantPrefix := "Q-" + q.QuoteDate.Format("200601") + "-"; !strings.HasPrefix(q.QuoteNo, wantPrefix) || len(q.QuoteNo) != len(wantPrefix)+3 {
				t.Errorf("%s quote no %q, want prefix %q", q.ID, q.QuoteNo, wantPrefix)
			}
			if q.QuoteDate.After(Day(today)) {
				t.Errorf("%s quote date %v is in the future", q.ID, q.QuoteDate)
			}
		}
	}
}

func TestQuotesFixedValues(t *testing.T) {
	loc := taipei(t)
	today := time.Date(2026, 12, 8, 10, 0, 0, 0, loc)
	want := []struct {
		id, no, customer, owner string
		date                    time.Time
		status                  domain.QuoteStatus
		subtotal, tax, total    int64
		items                   int
	}{
		{QuoteDaan01, "Q-202608-017", CustomerDaan, EmpXiaoming, date(loc, 2026, 8, 17), domain.QuoteNegotiating, 1200000, 60000, 1260000, 3},
		{QuoteDaan02, "Q-202609-031", CustomerDaan, EmpXiaoming, date(loc, 2026, 9, 14), domain.QuoteSent, 180000, 9000, 189000, 1},
		{QuoteHongyuan01, "Q-202607-008", CustomerHongyuan, EmpXiaoming, date(loc, 2026, 7, 21), domain.QuoteWon, 950000, 47500, 997500, 2},
		{QuoteLianhe01, "Q-202610-042", CustomerLianhe, EmpXiaohua, date(loc, 2026, 10, 6), domain.QuoteSent, 888000, 44400, 932400, 2},
		{QuoteBeichen01, "Q-202605-003", CustomerBeichen, EmpXiaoming, date(loc, 2026, 5, 22), domain.QuoteLost, 760000, 38000, 798000, 2},
	}
	got := Quotes(today)
	if len(got) != len(want) {
		t.Fatalf("got %d quotes", len(got))
	}
	for i, w := range want {
		q := got[i]
		if q.ID != w.id || q.QuoteNo != w.no || q.CustomerName != w.customer || q.SalesOwnerID != w.owner ||
			!q.QuoteDate.Equal(w.date) || q.Status != w.status || q.Subtotal != w.subtotal ||
			q.Tax != w.tax || q.Total != w.total || len(q.Items) != w.items {
			t.Errorf("quote %d = %+v, want %+v", i, q, w)
		}
		if q.ContactName == "" || q.SalesOwner == "" || q.PaymentTerms == "" || q.DeliveryTerms == "" || q.Notes == "" {
			t.Errorf("quote %s has empty descriptive fields", q.ID)
		}
	}
}

func TestLianheQuoteNeverInTheFuture(t *testing.T) {
	loc := taipei(t)
	today := time.Date(2026, 10, 2, 23, 59, 0, 0, loc)
	for _, q := range Quotes(today) {
		if q.ID == QuoteLianhe01 {
			if !q.QuoteDate.Equal(date(loc, 2026, 10, 2)) || q.QuoteNo != "Q-202610-042" {
				t.Fatalf("lianhe quote = %v %s, want today", q.QuoteDate, q.QuoteNo)
			}
			return
		}
	}
	t.Fatal("lianhe quote missing")
}

func TestDaanLastQuarterConsequence(t *testing.T) {
	for _, today := range referenceDays(t) {
		from, to := LastQuarterStart(today), LastQuarterEnd(today)
		var ids []string
		var total int64
		for _, q := range Quotes(today) {
			if strings.Contains(q.CustomerName, "大安科技") && !q.QuoteDate.Before(from) && !q.QuoteDate.After(to) {
				ids = append(ids, q.ID)
				total += q.Total
			}
		}
		if len(ids) != 2 || total != 1449000 {
			t.Errorf("today %v: 大安科技 last quarter = %v total %d, want 2 quotes totalling 1449000", today, ids, total)
		}
	}
}

func TestQuotesAreFreshCopies(t *testing.T) {
	today := referenceDays(t)[0]
	a := Quotes(today)
	a[0].Items[0].Name = "changed"
	if b := Quotes(today); b[0].Items[0].Name == "changed" {
		t.Fatal("Quotes shares item slices between calls")
	}
	e := Employees()
	e[0].Aliases[0] = "changed"
	if Employees()[0].Aliases[0] == "changed" {
		t.Fatal("Employees shares alias slices between calls")
	}
}

// firstFree returns the first free slot of length d inside [from, to),
// scanning in 30-minute steps.
func firstFree(meetings []domain.Meeting, owner string, from, to time.Time, d time.Duration) (domain.TimeSlot, bool) {
	for s := from; !s.Add(d).After(to); s = s.Add(30 * time.Minute) {
		slot := domain.TimeSlot{Start: s, End: s.Add(d)}
		free := true
		for _, m := range meetings {
			if m.OwnerID == owner && slot.Overlaps(domain.TimeSlot{Start: m.Start, End: m.End}) {
				free = false
				break
			}
		}
		if free {
			return slot, true
		}
	}
	return domain.TimeSlot{}, false
}

func TestMeetings(t *testing.T) {
	for _, today := range referenceDays(t) {
		ms := Meetings(today)
		if len(ms) != 14 {
			t.Fatalf("got %d meetings", len(ms))
		}
		w0, w1 := WeekStart(today), NextWeekStart(today)
		ids := map[string]bool{}
		for _, m := range ms {
			if ids[m.ID] {
				t.Errorf("duplicate id %s", m.ID)
			}
			ids[m.ID] = true
			if m.Source != domain.MeetingSourceSeed || m.Title == "" || m.Location == "" {
				t.Errorf("meeting %+v", m)
			}
			if !m.End.After(m.Start) || m.Start.Before(w0) || !m.End.Before(w1.AddDate(0, 0, 5)) {
				t.Errorf("meeting %s out of range: %v–%v", m.ID, m.Start, m.End)
			}
			if wd := m.Start.Weekday(); wd == time.Saturday || wd == time.Sunday {
				t.Errorf("meeting %s on a weekend", m.ID)
			}
			if m.Start.Location() != today.Location() {
				t.Errorf("meeting %s not in today's location", m.ID)
			}
			if m.OwnerID != EmpXiaoming && !(m.ID == "seed-mtg-hua-w1" && m.OwnerID == EmpXiaohua) {
				t.Errorf("meeting %s owner %s", m.ID, m.OwnerID)
			}
		}

		wed := w1.AddDate(0, 0, 2)
		slot, ok := firstFree(ms, EmpXiaoming, At(wed, "13:00"), At(wed, "18:00"), time.Hour)
		if !ok || !slot.Start.Equal(At(wed, "14:00")) || !slot.End.Equal(At(wed, "15:00")) {
			t.Errorf("today %v: W1 Wed afternoon slot = %v %v, want 14:00–15:00", today, slot, ok)
		}
		thu := w1.AddDate(0, 0, 3)
		slot, ok = firstFree(ms, EmpXiaoming, At(thu, "09:00"), At(thu, "12:00"), time.Hour)
		if !ok || !slot.Start.Equal(At(thu, "10:00")) || !slot.End.Equal(At(thu, "11:00")) {
			t.Errorf("today %v: W1 Thu morning slot = %v %v, want 10:00–11:00", today, slot, ok)
		}
		// 陳小華's 14:00 meeting is hers alone.
		slot, ok = firstFree(ms, EmpXiaohua, At(wed, "13:00"), At(wed, "18:00"), time.Hour)
		if !ok || !slot.Start.Equal(At(wed, "13:00")) {
			t.Errorf("xiaohua W1 Wed slot = %v %v, want 13:00", slot, ok)
		}
	}
}

func TestMeetingTimesExact(t *testing.T) {
	loc := taipei(t)
	ms := Meetings(time.Date(2026, 12, 8, 10, 0, 0, 0, loc))
	byID := map[string]domain.Meeting{}
	for _, m := range ms {
		byID[m.ID] = m
	}
	check := func(id string, start, end time.Time) {
		t.Helper()
		m := byID[id]
		if !m.Start.Equal(start) || !m.End.Equal(end) {
			t.Errorf("%s = %v–%v, want %v–%v", id, m.Start, m.End, start, end)
		}
	}
	check("seed-mtg-w0-mon", time.Date(2026, 12, 7, 9, 30, 0, 0, loc), time.Date(2026, 12, 7, 10, 30, 0, 0, loc))
	check("seed-mtg-w0-fri", time.Date(2026, 12, 11, 13, 30, 0, 0, loc), time.Date(2026, 12, 11, 14, 30, 0, 0, loc))
	check("seed-mtg-w1-wed2", time.Date(2026, 12, 16, 13, 0, 0, 0, loc), time.Date(2026, 12, 16, 14, 0, 0, 0, loc))
	check("seed-mtg-w1-fri", time.Date(2026, 12, 18, 15, 0, 0, 0, loc), time.Date(2026, 12, 18, 16, 0, 0, 0, loc))
	check("seed-mtg-hua-w1", time.Date(2026, 12, 16, 14, 0, 0, 0, loc), time.Date(2026, 12, 16, 15, 0, 0, 0, loc))
}

func TestAtPanicsOnBadClock(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("At did not panic")
		}
	}()
	At(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), "noon")
}
