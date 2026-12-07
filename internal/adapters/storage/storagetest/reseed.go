package storagetest

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
)

// seedMeetingsOf returns the demo seed meetings of owner for today.
func seedMeetingsOf(today time.Time, owner string) []domain.Meeting {
	var out []domain.Meeting
	for _, m := range demodata.Meetings(today) {
		if m.OwnerID == owner {
			out = append(out, m)
		}
	}
	return out
}

// expectSeedFor checks that the CRM and the calendar hold the demo data of
// today: the 大安科技 quotations of the previous quarter and 王小明's seed
// meetings of this and next week.
func expectSeedFor(t *testing.T, b Backend, today time.Time) {
	t.Helper()
	quotes, err := b.CRM.SearchQuotes(t.Context(), domain.QuoteQuery{
		Customer: "大安科技", From: demodata.LastQuarterStart(today), To: demodata.LastQuarterEnd(today),
	})
	if err != nil {
		t.Fatalf("SearchQuotes: %v", err)
	}
	want := map[string]domain.Quote{}
	for _, q := range demodata.Quotes(today) {
		want[q.ID] = q
	}
	if got := quoteIDs(quotes); !slices.Equal(got, []string{demodata.QuoteDaan02, demodata.QuoteDaan01}) {
		t.Fatalf("大安科技 quotes of the quarter before %s = %v", today.Format(time.DateOnly), got)
	}
	for _, q := range quotes {
		if w := want[q.ID]; !q.QuoteDate.Equal(w.QuoteDate) || q.QuoteNo != w.QuoteNo {
			t.Errorf("quote %s = %s %v, want %s %v", q.ID, q.QuoteNo, q.QuoteDate, w.QuoteNo, w.QuoteDate)
		}
	}

	w0 := demodata.WeekStart(today)
	meetings, err := b.Calendar.ListMeetings(t.Context(), demodata.EmpXiaoming, w0, w0.AddDate(0, 0, 14))
	if err != nil {
		t.Fatalf("ListMeetings: %v", err)
	}
	var seeds []domain.Meeting
	for _, m := range meetings {
		if m.Source == domain.MeetingSourceSeed {
			seeds = append(seeds, m)
		}
	}
	wantSeeds := seedMeetingsOf(today, demodata.EmpXiaoming)
	if len(seeds) != len(wantSeeds) {
		t.Fatalf("%d seed meetings in the weeks of %s, want %d", len(seeds), today.Format(time.DateOnly), len(wantSeeds))
	}
	byID := map[string]domain.Meeting{}
	for _, m := range seeds {
		byID[m.ID] = m
	}
	for _, w := range wantSeeds {
		got, ok := byID[w.ID]
		if !ok || !got.Start.Equal(w.Start) || !got.End.Equal(w.End) {
			t.Errorf("seed meeting %s = %+v, want %v–%v", w.ID, got, w.Start, w.End)
		}
	}
}

// runReseed specifies re-running the demo seed on a live backend, which the
// application does whenever the local date changes.
func runReseed(t *testing.T, factory Factory) {
	reseed := func(t *testing.T, b Backend, day time.Time) {
		t.Helper()
		if b.Reseed == nil {
			t.Skip("backend cannot reseed")
		}
		if err := b.Reseed(t.Context(), day); err != nil {
			t.Fatalf("Reseed(%s): %v", day.Format(time.DateOnly), err)
		}
	}
	nextWeek := Today.AddDate(0, 0, 7)
	// 2027-01-05: across a quarter (and year) boundary from Today.
	nextQuarter := time.Date(2027, time.January, 5, 9, 0, 0, 0, Today.Location())

	t.Run("MovesToTheNewDayAndKeepsAgentMeetings", func(t *testing.T) {
		b := factory(t)
		if b.Reseed == nil {
			t.Skip("backend cannot reseed")
		}
		wed := demodata.NextWeekStart(Today).AddDate(0, 0, 2)
		agent, created, err := b.Calendar.CreateMeeting(t.Context(), domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: "大安科技報價討論",
			Start: demodata.At(wed, "14:00"), End: demodata.At(wed, "15:00"),
			IdempotencyKey: "task-reseed:meeting", TaskID: "task-reseed",
		})
		if err != nil || !created {
			t.Fatalf("CreateMeeting = %v, %v", created, err)
		}

		for _, day := range []time.Time{nextWeek, nextQuarter, Today} {
			reseed(t, b, day)
			expectSeedFor(t, b, day)
			got, err := b.Calendar.ListMeetings(t.Context(), demodata.EmpXiaoming, agent.Start, agent.End)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(got, func(m domain.Meeting) bool { return m.ID == agent.ID && m.Title == agent.Title }) {
				t.Fatalf("agent meeting lost after reseeding for %s: %s", day.Format(time.DateOnly), dump(got))
			}
		}
		// The idempotency key of the agent meeting still works.
		again, created, err := b.Calendar.CreateMeeting(t.Context(), domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: "重複", Start: agent.Start, End: agent.End,
			IdempotencyKey: "task-reseed:meeting",
		})
		if err != nil || created || again.ID != agent.ID {
			t.Fatalf("CreateMeeting(same key) after reseeding = %s, %v, %v", again.ID, created, err)
		}
		// Old seed meetings are gone: next quarter's weeks held none before.
		old, err := b.Calendar.ListMeetings(t.Context(), demodata.EmpXiaoming,
			demodata.WeekStart(nextQuarter), demodata.WeekStart(nextQuarter).AddDate(0, 0, 14))
		if err != nil || len(old) != 0 {
			t.Fatalf("meetings left in the weeks of an earlier seed: %s, %v", dump(old), err)
		}
	})

	t.Run("SameDayIsIdempotent", func(t *testing.T) {
		b := factory(t)
		reseed(t, b, Today)
		reseed(t, b, Today)
		expectSeedFor(t, b, Today)
		all, err := b.CRM.SearchQuotes(t.Context(), domain.QuoteQuery{})
		if err != nil || len(all) != len(demodata.Quotes(Today)) {
			t.Fatalf("%d quotes after reseeding twice, %v; want %d", len(all), err, len(demodata.Quotes(Today)))
		}
	})

	t.Run("WhileServing", func(t *testing.T) {
		b := factory(t)
		if b.Reseed == nil {
			t.Skip("backend cannot reseed")
		}
		// Readers look at a window covering both reference days' weeks, so
		// a consistent view always shows exactly one seed of 王小明.
		from := demodata.WeekStart(Today)
		to := from.AddDate(0, 0, 21)
		wantSeeds := len(seedMeetingsOf(Today, demodata.EmpXiaoming))
		wantQuotes := len(demodata.Quotes(Today))

		var (
			stop     atomic.Bool
			wg       sync.WaitGroup
			mu       sync.Mutex
			failures []string
			created  atomic.Int64
		)
		fail := func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			failures = append(failures, fmt.Sprintf(format, args...))
		}
		const readers, writers, reseeders = 4, 2, 3
		for range readers {
			wg.Go(func() {
				for !stop.Load() {
					quotes, err := b.CRM.SearchQuotes(t.Context(), domain.QuoteQuery{})
					if err != nil || len(quotes) != wantQuotes {
						fail("SearchQuotes during reseed = %d quotes, %v", len(quotes), err)
						return
					}
					ms, err := b.Calendar.ListMeetings(t.Context(), demodata.EmpXiaoming, from, to)
					if err != nil {
						fail("ListMeetings during reseed: %v", err)
						return
					}
					seeds := 0
					for _, m := range ms {
						if m.Source == domain.MeetingSourceSeed {
							seeds++
						}
					}
					if seeds != wantSeeds {
						fail("a reader saw %d seed meetings, want %d (a partial seed)", seeds, wantSeeds)
						return
					}
				}
			})
		}
		for w := range writers {
			wg.Go(func() {
				for i := 0; !stop.Load(); i++ {
					start := from.AddDate(0, 0, 5).Add(time.Duration(w*1000+i) * time.Minute)
					_, ok, err := b.Calendar.CreateMeeting(t.Context(), domain.Meeting{
						OwnerID: demodata.EmpXiaohua, Title: "agent", Start: start, End: start.Add(time.Minute),
						IdempotencyKey: fmt.Sprintf("reseed-writer-%d-%d", w, i),
					})
					if err != nil || !ok {
						fail("CreateMeeting during reseed = %v, %v", ok, err)
						return
					}
					created.Add(1)
				}
			})
		}
		var reseedWG sync.WaitGroup
		for r := range reseeders {
			reseedWG.Go(func() {
				for i := range 10 {
					day := Today
					if (r+i)%2 == 1 {
						day = nextWeek
					}
					if err := b.Reseed(t.Context(), day); err != nil {
						fail("Reseed(%s): %v", day.Format(time.DateOnly), err)
						return
					}
				}
			})
		}
		reseedWG.Wait()
		stop.Store(true)
		wg.Wait()
		for _, f := range failures {
			t.Error(f)
		}
		if t.Failed() {
			return
		}

		// Settle on one day: no duplicates, every agent meeting kept.
		reseed(t, b, Today)
		expectSeedFor(t, b, Today)
		agentMeetings, err := b.Calendar.ListMeetings(t.Context(), demodata.EmpXiaohua, from, to.AddDate(1, 0, 0))
		if err != nil {
			t.Fatal(err)
		}
		agents := 0
		for _, m := range agentMeetings {
			if m.Source == domain.MeetingSourceAgent {
				agents++
			}
		}
		if int64(agents) != created.Load() {
			t.Fatalf("%d agent meetings survived the reseeds, want %d", agents, created.Load())
		}
		if all, err := b.CRM.SearchQuotes(t.Context(), domain.QuoteQuery{}); err != nil || len(all) != wantQuotes {
			t.Fatalf("%d quotes after concurrent reseeds, %v; want %d", len(all), err, wantQuotes)
		}
	})
}
