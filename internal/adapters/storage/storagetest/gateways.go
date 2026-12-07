package storagetest

import (
	"fmt"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
)

func quoteEqual(a, b domain.Quote) bool {
	return a.ID == b.ID && a.QuoteNo == b.QuoteNo && a.CustomerName == b.CustomerName &&
		a.ContactName == b.ContactName && a.SalesOwnerID == b.SalesOwnerID && a.SalesOwner == b.SalesOwner &&
		a.QuoteDate.Equal(b.QuoteDate) && a.ValidUntil.Equal(b.ValidUntil) && a.Status == b.Status &&
		a.Currency == b.Currency && a.Subtotal == b.Subtotal && a.Tax == b.Tax && a.Total == b.Total &&
		a.PaymentTerms == b.PaymentTerms && a.DeliveryTerms == b.DeliveryTerms && a.Notes == b.Notes &&
		sliceEqual(a.Items, b.Items, equal[domain.QuoteItem])
}

func quoteIDs(qs []domain.Quote) []string {
	ids := make([]string, len(qs))
	for i, q := range qs {
		ids[i] = q.ID
	}
	return ids
}

func runCRM(t *testing.T, factory Factory) {
	search := func(t *testing.T, b Backend, q domain.QuoteQuery) []domain.Quote {
		t.Helper()
		got, err := b.CRM.SearchQuotes(t.Context(), q)
		if err != nil {
			t.Fatalf("SearchQuotes(%+v): %v", q, err)
		}
		return got
	}
	byID := map[string]domain.Quote{}
	for _, q := range demodata.Quotes(Today) {
		byID[q.ID] = q
	}
	newestFirst := []string{demodata.QuoteLianhe01, demodata.QuoteDaan02, demodata.QuoteDaan01, demodata.QuoteHongyuan01, demodata.QuoteBeichen01}

	t.Run("AllFieldsNewestFirst", func(t *testing.T) {
		b := factory(t)
		got := search(t, b, domain.QuoteQuery{})
		if ids := quoteIDs(got); !stringsEqual(ids, newestFirst) {
			t.Fatalf("SearchQuotes(all) = %v, want %v", ids, newestFirst)
		}
		for _, q := range got {
			if want := byID[q.ID]; !quoteEqual(want, q) {
				t.Errorf("quote %s = %s\nwant %s", q.ID, dump(q), dump(want))
			}
		}
	})

	t.Run("PartialName", func(t *testing.T) {
		b := factory(t)
		cases := []struct {
			customer string
			want     []string
		}{
			{"大安", []string{demodata.QuoteDaan02, demodata.QuoteDaan01}},
			{"大安科技股份有限公司", []string{demodata.QuoteDaan02, demodata.QuoteDaan01}},
			{"精密", []string{demodata.QuoteLianhe01}},
			{"股份有限公司", newestFirst},
			{"宏遠", []string{demodata.QuoteHongyuan01}},
			{"不存在的客戶", nil},
		}
		for _, c := range cases {
			if ids := quoteIDs(search(t, b, domain.QuoteQuery{Customer: c.customer})); !stringsEqual(ids, c.want) {
				t.Errorf("SearchQuotes(%q) = %v, want %v", c.customer, ids, c.want)
			}
		}
	})

	t.Run("CaseInsensitive", func(t *testing.T) {
		b := factory(t)
		if b.AddQuotes == nil {
			t.Skip("backend cannot add quotations")
		}
		extra := domain.Quote{
			ID: "quote-acme-01", QuoteNo: "Q-202611-050", CustomerName: "Acme Robotics Taiwan Ltd.",
			ContactName: "Alice Wu", SalesOwnerID: demodata.EmpXiaohua, SalesOwner: "陳小華",
			QuoteDate: time.Date(2026, 11, 2, 0, 0, 0, 0, Today.Location()), ValidUntil: time.Date(2027, 1, 31, 0, 0, 0, 0, Today.Location()),
			Status: domain.QuoteDraft, Currency: "TWD", Subtotal: 100000, Tax: 5000, Total: 105000,
			Items: []domain.QuoteItem{{Name: "顧問服務", Quantity: 1, Unit: "式", UnitPrice: 100000, Amount: 100000}},
		}
		if err := b.AddQuotes(t.Context(), extra); err != nil {
			t.Fatalf("AddQuotes: %v", err)
		}
		for _, s := range []string{"acme", "ACME ROBOTICS", "robotics taiwan", "Ltd."} {
			got := search(t, b, domain.QuoteQuery{Customer: s})
			if len(got) != 1 || !quoteEqual(got[0], extra) {
				t.Errorf("SearchQuotes(%q) = %v, want [%s]", s, quoteIDs(got), extra.ID)
			}
		}
	})

	t.Run("DateBoundsInclusive", func(t *testing.T) {
		b := factory(t)
		d1, d2 := byID[demodata.QuoteDaan01].QuoteDate, byID[demodata.QuoteDaan02].QuoteDate
		cases := []struct {
			name     string
			from, to time.Time
			want     []string
		}{
			{"ExactBounds", d1, d2, []string{demodata.QuoteDaan02, demodata.QuoteDaan01}},
			{"FromExcludes", d1.AddDate(0, 0, 1), d2, []string{demodata.QuoteDaan02}},
			{"ToExcludes", d1, d2.AddDate(0, 0, -1), []string{demodata.QuoteDaan01}},
			{"FromOnly", d2, time.Time{}, []string{demodata.QuoteDaan02}},
			{"ToOnly", time.Time{}, d1, []string{demodata.QuoteDaan01}},
			{"Empty", d1.AddDate(0, 0, 1), d2.AddDate(0, 0, -1), nil},
		}
		for _, c := range cases {
			got := search(t, b, domain.QuoteQuery{Customer: "大安", From: c.from, To: c.to})
			if ids := quoteIDs(got); !stringsEqual(ids, c.want) {
				t.Errorf("%s: %v, want %v", c.name, ids, c.want)
			}
		}
	})

	t.Run("Limit", func(t *testing.T) {
		b := factory(t)
		if ids := quoteIDs(search(t, b, domain.QuoteQuery{Limit: 2})); !stringsEqual(ids, newestFirst[:2]) {
			t.Errorf("Limit 2 = %v, want %v", ids, newestFirst[:2])
		}
		if ids := quoteIDs(search(t, b, domain.QuoteQuery{Customer: "大安", Limit: 1})); !stringsEqual(ids, []string{demodata.QuoteDaan02}) {
			t.Errorf("大安 limit 1 = %v", ids)
		}
	})

	t.Run("DaanLastQuarter", func(t *testing.T) {
		b := factory(t)
		got := search(t, b, domain.QuoteQuery{
			Customer: "大安科技",
			From:     demodata.LastQuarterStart(Today),
			To:       demodata.LastQuarterEnd(Today),
		})
		want := []string{demodata.QuoteDaan02, demodata.QuoteDaan01}
		if ids := quoteIDs(got); !stringsEqual(ids, want) {
			t.Fatalf("大安科技 last quarter = %v, want %v", ids, want)
		}
		var total int64
		for _, q := range got {
			total += q.Total
		}
		if total != 1449000 {
			t.Fatalf("total = %d, want 1449000", total)
		}
	})
}

func meetingEqual(a, b domain.Meeting) bool {
	return a.ID == b.ID && a.OwnerID == b.OwnerID && a.Title == b.Title && sameTime(a.Start, b.Start) &&
		sameTime(a.End, b.End) && stringsEqual(a.Attendees, b.Attendees) && a.Location == b.Location &&
		a.Agenda == b.Agenda && a.Source == b.Source && a.TaskID == b.TaskID && a.IdempotencyKey == b.IdempotencyKey
}

func meetingIDs(ms []domain.Meeting) []string {
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	return ids
}

// firstFreeSlot scans [from, to) in 30-minute steps for the first slot of
// length d that overlaps none of meetings.
func firstFreeSlot(meetings []domain.Meeting, from, to time.Time, d time.Duration) (domain.TimeSlot, bool) {
	for s := from; !s.Add(d).After(to); s = s.Add(30 * time.Minute) {
		slot := domain.TimeSlot{Start: s, End: s.Add(d)}
		free := true
		for _, m := range meetings {
			if slot.Overlaps(domain.TimeSlot{Start: m.Start, End: m.End}) {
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

func runCalendar(t *testing.T, factory Factory) {
	w0 := demodata.WeekStart(Today)
	w1 := demodata.NextWeekStart(Today)
	wed := w1.AddDate(0, 0, 2)
	thu := w1.AddDate(0, 0, 3)
	list := func(t *testing.T, b Backend, owner string, from, to time.Time) []domain.Meeting {
		t.Helper()
		got, err := b.Calendar.ListMeetings(t.Context(), owner, from, to)
		if err != nil {
			t.Fatalf("ListMeetings(%s): %v", owner, err)
		}
		return got
	}
	seed := map[string]domain.Meeting{}
	for _, m := range demodata.Meetings(Today) {
		seed[m.ID] = m
	}

	t.Run("SeedWeeks", func(t *testing.T) {
		b := factory(t)
		got := list(t, b, demodata.EmpXiaoming, w0, w1)
		want0 := []string{"seed-mtg-w0-mon", "seed-mtg-w0-tue", "seed-mtg-w0-wed", "seed-mtg-w0-thu", "seed-mtg-w0-fri"}
		if ids := meetingIDs(got); !stringsEqual(ids, want0) {
			t.Fatalf("W0 = %v, want %v", ids, want0)
		}
		got = list(t, b, demodata.EmpXiaoming, w1, w1.AddDate(0, 0, 7))
		want1 := []string{"seed-mtg-w1-mon", "seed-mtg-w1-tue", "seed-mtg-w1-wed1", "seed-mtg-w1-wed2",
			"seed-mtg-w1-wed3", "seed-mtg-w1-thu1", "seed-mtg-w1-thu2", "seed-mtg-w1-fri"}
		if ids := meetingIDs(got); !stringsEqual(ids, want1) {
			t.Fatalf("W1 = %v, want %v", ids, want1)
		}
		for _, m := range got {
			if !meetingEqual(seed[m.ID], m) || m.CreatedAt.IsZero() {
				t.Errorf("meeting %s = %s\nwant %s", m.ID, dump(m), dump(seed[m.ID]))
			}
		}
	})

	t.Run("OwnerIsolation", func(t *testing.T) {
		b := factory(t)
		got := list(t, b, demodata.EmpXiaohua, w0, w1.AddDate(0, 0, 7))
		if ids := meetingIDs(got); !stringsEqual(ids, []string{"seed-mtg-hua-w1"}) {
			t.Fatalf("xiaohua meetings = %v", ids)
		}
		if got := list(t, b, demodata.EmpBoss, w0, w1.AddDate(0, 0, 7)); len(got) != 0 {
			t.Fatalf("boss meetings = %v, want none", meetingIDs(got))
		}
	})

	t.Run("HalfOpenOverlap", func(t *testing.T) {
		b := factory(t)
		cases := []struct {
			name, from, to string
			want           []string
		}{
			{"TouchingBothEnds", "14:00", "16:00", nil},
			{"OverlapByAMinute", "13:59", "16:01", []string{"seed-mtg-w1-wed2", "seed-mtg-w1-wed3"}},
			{"InsideAMeeting", "13:15", "13:30", []string{"seed-mtg-w1-wed2"}},
			{"CoveringMeetings", "09:00", "18:00", []string{"seed-mtg-w1-wed1", "seed-mtg-w1-wed2", "seed-mtg-w1-wed3"}},
			{"EndsAtStart", "12:00", "13:00", nil},
			{"StartsAtEnd", "17:00", "18:00", nil},
		}
		for _, c := range cases {
			got := list(t, b, demodata.EmpXiaoming, demodata.At(wed, c.from), demodata.At(wed, c.to))
			if ids := meetingIDs(got); !stringsEqual(ids, c.want) {
				t.Errorf("%s [%s, %s) = %v, want %v", c.name, c.from, c.to, ids, c.want)
			}
		}
	})

	t.Run("FreeSlotConsequences", func(t *testing.T) {
		b := factory(t)
		cases := []struct {
			name          string
			day           time.Time
			from, to      string
			wantFrom, end string
		}{
			{"W1WednesdayAfternoon", wed, "13:00", "18:00", "14:00", "15:00"},
			{"W1ThursdayMorning", thu, "09:00", "12:00", "10:00", "11:00"},
		}
		for _, c := range cases {
			from, to := demodata.At(c.day, c.from), demodata.At(c.day, c.to)
			slot, ok := firstFreeSlot(list(t, b, demodata.EmpXiaoming, from, to), from, to, time.Hour)
			if !ok || !slot.Start.Equal(demodata.At(c.day, c.wantFrom)) || !slot.End.Equal(demodata.At(c.day, c.end)) {
				t.Errorf("%s: first free hour = %v (%v), want %s–%s", c.name, slot, ok, c.wantFrom, c.end)
			}
		}
	})

	t.Run("CreateMeeting", func(t *testing.T) {
		b := factory(t)
		in := domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: "大安科技報價討論",
			Start: demodata.At(wed, "14:00"), End: demodata.At(wed, "15:00"),
			Attendees: []string{"王小明", "陳建宏 經理"}, Location: "3F 小會議室", Agenda: "確認折扣與交期",
			Source: domain.MeetingSourceAgent, TaskID: domain.NewID(), IdempotencyKey: "task:abc:meeting",
		}
		got, created, err := b.Calendar.CreateMeeting(t.Context(), in)
		if err != nil || !created {
			t.Fatalf("CreateMeeting = %v, %v", created, err)
		}
		if got.ID == "" || got.CreatedAt.IsZero() {
			t.Fatalf("CreateMeeting did not assign ID/CreatedAt: %s", dump(got))
		}
		want := in
		want.ID = got.ID
		if !meetingEqual(want, got) {
			t.Fatalf("created = %s\nwant %s", dump(got), dump(want))
		}
		listed := list(t, b, demodata.EmpXiaoming, demodata.At(wed, "13:00"), demodata.At(wed, "18:00"))
		if ids := meetingIDs(listed); !stringsEqual(ids, []string{"seed-mtg-w1-wed2", got.ID, "seed-mtg-w1-wed3"}) {
			t.Fatalf("after create = %v", ids)
		}
		if !meetingEqual(want, listed[1]) || !sameTime(listed[1].CreatedAt, got.CreatedAt) {
			t.Fatalf("listed = %s", dump(listed[1]))
		}
		// The demo's next free hour that afternoon moves on.
		from, to := demodata.At(wed, "13:00"), demodata.At(wed, "18:00")
		if slot, ok := firstFreeSlot(listed, from, to, time.Hour); !ok || !slot.Start.Equal(demodata.At(wed, "15:00")) {
			t.Fatalf("next free hour = %v, %v; want 15:00", slot, ok)
		}
	})

	t.Run("CreateMeetingKeepsGivenIDAndCreatedAt", func(t *testing.T) {
		b := factory(t)
		createdAt := Today.Add(-time.Hour)
		in := domain.Meeting{
			ID: "agent-mtg-fixed", OwnerID: demodata.EmpXiaohua, Title: "訂單確認",
			Start: demodata.At(thu, "11:00"), End: demodata.At(thu, "11:30"),
			Source: domain.MeetingSourceAgent, CreatedAt: createdAt,
		}
		got, created, err := b.Calendar.CreateMeeting(t.Context(), in)
		if err != nil || !created || !meetingEqual(in, got) || !sameTime(got.CreatedAt, createdAt) {
			t.Fatalf("CreateMeeting = %s, %v, %v", dump(got), created, err)
		}
		// Without an idempotency key every create is a new meeting.
		in.ID = ""
		again, created, err := b.Calendar.CreateMeeting(t.Context(), in)
		if err != nil || !created || again.ID == got.ID {
			t.Fatalf("second create = %s, %v, %v", dump(again), created, err)
		}
		if n := len(list(t, b, demodata.EmpXiaohua, thu, thu.AddDate(0, 0, 1))); n != 2 {
			t.Fatalf("xiaohua has %d meetings on W1 Thursday, want 2", n)
		}
	})

	t.Run("Idempotency", func(t *testing.T) {
		b := factory(t)
		in := domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: "大安科技報價討論",
			Start: demodata.At(thu, "10:00"), End: demodata.At(thu, "11:00"),
			Source: domain.MeetingSourceAgent, IdempotencyKey: "task:idem:meeting",
		}
		first, created, err := b.Calendar.CreateMeeting(t.Context(), in)
		if err != nil || !created {
			t.Fatalf("first create = %v, %v", created, err)
		}
		retry := in
		retry.Title = "不同的標題"
		retry.Start, retry.End = demodata.At(thu, "11:00"), demodata.At(thu, "12:00")
		got, created, err := b.Calendar.CreateMeeting(t.Context(), retry)
		if err != nil || created {
			t.Fatalf("retry = %v, %v; want created=false", created, err)
		}
		if !meetingEqual(first, got) || !sameTime(first.CreatedAt, got.CreatedAt) {
			t.Fatalf("retry returned %s, want original %s", dump(got), dump(first))
		}
		listed := list(t, b, demodata.EmpXiaoming, thu, thu.AddDate(0, 0, 1))
		if ids := meetingIDs(listed); !stringsEqual(ids, []string{"seed-mtg-w1-thu1", first.ID, "seed-mtg-w1-thu2"}) {
			t.Fatalf("W1 Thursday = %v", ids)
		}
	})

	t.Run("IdempotencyRace", func(t *testing.T) {
		b := factory(t)
		var (
			ids     [raceWorkers]string
			created [raceWorkers]bool
			errs    [raceWorkers]error
		)
		race(raceWorkers, func(i int) {
			var m domain.Meeting
			m, created[i], errs[i] = b.Calendar.CreateMeeting(t.Context(), domain.Meeting{
				OwnerID: demodata.EmpXiaoming, Title: fmt.Sprintf("會議 %d", i),
				Start: demodata.At(thu, "10:00"), End: demodata.At(thu, "11:00"),
				Source: domain.MeetingSourceAgent, IdempotencyKey: "task:race:meeting",
			})
			ids[i] = m.ID
		})
		n := 0
		for i := range raceWorkers {
			if errs[i] != nil {
				t.Fatalf("worker %d: %v", i, errs[i])
			}
			if created[i] {
				n++
			}
			if ids[i] == "" || ids[i] != ids[0] {
				t.Fatalf("worker %d got meeting %q, worker 0 got %q", i, ids[i], ids[0])
			}
		}
		if n != 1 {
			t.Fatalf("%d creates reported created, want exactly 1", n)
		}
		if got := list(t, b, demodata.EmpXiaoming, demodata.At(thu, "10:00"), demodata.At(thu, "11:00")); len(got) != 1 {
			t.Fatalf("%d meetings at W1 Thu 10:00, want 1", len(got))
		}
	})
}
