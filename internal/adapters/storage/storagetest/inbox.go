package storagetest

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// incoming returns a minimal text event from the boss on ch.
func incoming(ch domain.ChannelType, id string) domain.IncomingEvent {
	return domain.IncomingEvent{
		ID: id, Channel: ch, ExternalUserID: "U-boss", Kind: domain.EventText,
		Text: "幫我叫小明整理大安科技上一季的報價", OccurredAt: Today,
	}
}

// eventEqual compares events field by field; OccurredAt as an instant.
func eventEqual(a, b domain.IncomingEvent) bool {
	at, bt := a.OccurredAt, b.OccurredAt
	a.OccurredAt, b.OccurredAt = time.Time{}, time.Time{}
	return at.Equal(bt) && reflect.DeepEqual(a, b)
}

func eventIDs(entries []ports.InboxEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Event.ID
	}
	return out
}

func runInbox(t *testing.T, factory Factory) {
	record := func(t *testing.T, b Backend, ev domain.IncomingEvent, now time.Time, want bool) {
		t.Helper()
		first, err := b.Inbox.Record(t.Context(), ev, now)
		if err != nil || first != want {
			t.Fatalf("Record(%s, %q) = %v, %v; want %v", ev.Channel, ev.ID, first, err, want)
		}
	}
	claim := func(t *testing.T, b Backend, now time.Time, stale time.Duration, limit int) []ports.InboxEntry {
		t.Helper()
		got, err := b.Inbox.ClaimStale(t.Context(), now, stale, limit)
		if err != nil {
			t.Fatalf("ClaimStale(%v, %v, %d): %v", now, stale, limit, err)
		}
		return got
	}
	expectClaim := func(t *testing.T, got []ports.InboxEntry, wantIDs []string, wantDeliveries []int) {
		t.Helper()
		var deliveries []int
		for _, e := range got {
			deliveries = append(deliveries, e.Deliveries)
		}
		if !slices.Equal(eventIDs(got), wantIDs) || !slices.Equal(deliveries, wantDeliveries) {
			t.Fatalf("claimed %v with deliveries %v; want %v with %v", eventIDs(got), deliveries, wantIDs, wantDeliveries)
		}
	}
	const stale = 5 * time.Minute
	t0 := Today

	t.Run("FirstAndDuplicate", func(t *testing.T) {
		b := factory(t)
		ev := incoming(domain.ChannelLINE, "evt-1")
		record(t, b, ev, t0, true)
		// A redelivery changes nothing: neither the payload nor the hand-out.
		changed := ev
		changed.Text = "重送的內容"
		record(t, b, changed, t0.Add(4*time.Minute), false)
		record(t, b, ev, t0.Add(4*time.Minute), false)
		record(t, b, incoming(domain.ChannelLINE, "evt-2"), t0.Add(4*time.Minute), true)

		got := claim(t, b, t0.Add(stale), stale, 0)
		expectClaim(t, got, []string{"evt-1"}, []int{2})
		if !eventEqual(got[0].Event, ev) {
			t.Fatalf("claimed %+v, want the first recorded %+v", got[0].Event, ev)
		}
	})

	t.Run("EmptyIDRejected", func(t *testing.T) {
		b := factory(t)
		for range 2 {
			if first, err := b.Inbox.Record(t.Context(), incoming(domain.ChannelLINE, ""), t0); err == nil {
				t.Fatalf("Record(empty id) = %v, nil; want an error", first)
			}
		}
		if got := claim(t, b, t0.Add(time.Hour), stale, 0); len(got) != 0 {
			t.Fatalf("an event without id was stored: %v", eventIDs(got))
		}
	})

	t.Run("ChannelIsolation", func(t *testing.T) {
		b := factory(t)
		record(t, b, incoming(domain.ChannelLINE, "evt-1"), t0, true)
		record(t, b, incoming(domain.ChannelSlack, "evt-1"), t0, true)
		record(t, b, incoming(domain.ChannelMock, "evt-1"), t0, true)
		record(t, b, incoming(domain.ChannelSlack, "evt-1"), t0, false)
		if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelSlack, "evt-1", t0); err != nil {
			t.Fatalf("MarkProcessed: %v", err)
		}
		got := claim(t, b, t0.Add(stale), stale, 0)
		var channels []domain.ChannelType
		for _, e := range got {
			channels = append(channels, e.Event.Channel)
		}
		slices.Sort(channels)
		if want := []domain.ChannelType{domain.ChannelLINE, domain.ChannelMock}; !slices.Equal(channels, want) {
			t.Fatalf("claimed channels %v, want %v", channels, want)
		}
	})

	t.Run("PayloadRoundTrip", func(t *testing.T) {
		b := factory(t)
		occurred := time.Date(2026, time.December, 8, 9, 41, 7, 123456789, Today.Location())
		events := []domain.IncomingEvent{
			{
				ID: "evt-action", Channel: domain.ChannelLINE, ExternalUserID: "U-xiaoming", Kind: domain.EventAction,
				Action: &domain.CardAction{
					Type: domain.ActionReject, TaskID: domain.NewID(), Revision: 3,
					Label: "退回修改", Comment: "請改到週四上午",
				},
				ReplyToken: "reply-token-1", OccurredAt: occurred,
			},
			{
				ID: "evt-voice", Channel: domain.ChannelLINE, ExternalUserID: "U-boss", Kind: domain.EventText,
				Text: "幫我叫小明約大安科技下週開會", Transcribed: true, OccurredAt: occurred.Add(time.Second),
			},
			{
				ID: "evt-sticker", Channel: domain.ChannelMock, ExternalUserID: "mock-boss", Kind: domain.EventUnsupported,
				Notice: "目前無法處理貼圖，請改用文字或語音。", OccurredAt: occurred.Add(2 * time.Second),
			},
		}
		for i, ev := range events {
			record(t, b, ev, t0.Add(time.Duration(i)*time.Second), true)
		}
		got := claim(t, b, t0.Add(time.Hour), stale, 0)
		if len(got) != len(events) {
			t.Fatalf("claimed %d events, want %d", len(got), len(events))
		}
		for i, want := range events {
			if !eventEqual(got[i].Event, want) {
				t.Errorf("event %s did not round-trip:\nwant %s\n got %s", want.ID, dump(want), dump(got[i].Event))
			}
		}
		// The returned event is a copy.
		got[0].Event.Action.Comment = "x"
		again := claim(t, b, t0.Add(2*time.Hour), stale, 1)
		if len(again) != 1 || again[0].Event.Action == nil || again[0].Event.Action.Comment != "請改到週四上午" {
			t.Fatalf("stored event changed through a returned copy: %s", dump(again))
		}
	})

	t.Run("ClaimStale", func(t *testing.T) {
		b := factory(t)
		record(t, b, incoming(domain.ChannelLINE, "e1"), t0, true)
		record(t, b, incoming(domain.ChannelLINE, "e2"), t0.Add(time.Minute), true)
		record(t, b, incoming(domain.ChannelLINE, "e3"), t0.Add(2*time.Minute), true)

		// Nothing is stale yet.
		expectClaim(t, claim(t, b, t0.Add(2*time.Minute), stale, 0), nil, nil)
		// Exactly at now-staleAfter counts as stale.
		expectClaim(t, claim(t, b, t0.Add(stale), stale, 0), []string{"e1"}, []int{2})
		// e1 was just handed out again: only e2 and e3, oldest first.
		expectClaim(t, claim(t, b, t0.Add(8*time.Minute), stale, 0), []string{"e2", "e3"}, []int{2, 2})
		// All three are due again; a limit takes the least recently handed
		// out first: e1 (+5m) before e2 and e3 (+8m).
		expectClaim(t, claim(t, b, t0.Add(13*time.Minute), stale, 1), []string{"e1"}, []int{3})

		// A processed event is never handed out again.
		if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelLINE, "e2", t0.Add(14*time.Minute)); err != nil {
			t.Fatalf("MarkProcessed: %v", err)
		}
		// Unknown and already processed events are ignored.
		for _, id := range []string{"e2", "never-seen"} {
			if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelLINE, id, t0.Add(15*time.Minute)); err != nil {
				t.Fatalf("MarkProcessed(%s): %v", id, err)
			}
		}
		// e3 (last handed out at +8m) before e1 (+13m).
		expectClaim(t, claim(t, b, t0.Add(time.Hour), stale, 0), []string{"e3", "e1"}, []int{3, 4})
	})

	t.Run("ClaimOrderFollowsHandOut", func(t *testing.T) {
		b := factory(t)
		record(t, b, incoming(domain.ChannelLINE, "old"), t0, true)
		record(t, b, incoming(domain.ChannelLINE, "new"), t0.Add(time.Minute), true)
		expectClaim(t, claim(t, b, t0.Add(stale), stale, 1), []string{"old"}, []int{2})
		// "old" was handed out after "new" now, so "new" comes first.
		expectClaim(t, claim(t, b, t0.Add(time.Hour), stale, 0), []string{"new", "old"}, []int{2, 3})
	})

	t.Run("Purge", func(t *testing.T) {
		b := factory(t)
		old, fresh := t0.Add(-48*time.Hour), t0
		record(t, b, incoming(domain.ChannelLINE, "old-done-1"), old, true)
		record(t, b, incoming(domain.ChannelLINE, "old-done-2"), old, true)
		record(t, b, incoming(domain.ChannelLINE, "old-pending"), old, true)
		record(t, b, incoming(domain.ChannelLINE, "new-done"), fresh, true)
		for _, id := range []string{"old-done-1", "old-done-2", "new-done"} {
			if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelLINE, id, fresh); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := b.Inbox.Purge(t.Context(), t0.Add(-72*time.Hour)); err != nil || n != 0 {
			t.Fatalf("Purge(-72h) = %d, %v; want 0", n, err)
		}
		if n, err := b.Inbox.Purge(t.Context(), t0.Add(-24*time.Hour)); err != nil || n != 2 {
			t.Fatalf("Purge(-24h) = %d, %v; want 2", n, err)
		}
		// Purged events are accepted again; kept ones are still duplicates.
		record(t, b, incoming(domain.ChannelLINE, "old-done-1"), fresh, true)
		record(t, b, incoming(domain.ChannelLINE, "new-done"), fresh, false)
		record(t, b, incoming(domain.ChannelLINE, "old-pending"), fresh, false)
		// The unprocessed event survived the purge and is still handed out.
		got := claim(t, b, fresh, stale, 0)
		expectClaim(t, got, []string{"old-pending"}, []int{2})
	})

	t.Run("RecordRace", func(t *testing.T) {
		b := factory(t)
		var (
			firsts [raceWorkers]bool
			errs   [raceWorkers]error
		)
		race(raceWorkers, func(i int) {
			firsts[i], errs[i] = b.Inbox.Record(t.Context(), incoming(domain.ChannelLINE, "evt-race"), t0)
		})
		n := 0
		for i := range raceWorkers {
			if errs[i] != nil {
				t.Fatalf("worker %d: %v", i, errs[i])
			}
			if firsts[i] {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%d workers saw the event first, want exactly 1", n)
		}
	})

	t.Run("ClaimRace", func(t *testing.T) {
		b := factory(t)
		const events, rounds = 40, 8
		for i := range events {
			record(t, b, incoming(domain.ChannelLINE, fmt.Sprintf("evt-%02d", i)), t0.Add(time.Duration(i)*time.Millisecond), true)
		}
		// Every round is one pass of all replicas at the same instant; the
		// events become stale again for the next round.
		for round := range rounds {
			now := t0.Add(time.Duration(round+1) * time.Hour)
			wantDeliveries := round + 2
			var (
				got  [raceWorkers][]ports.InboxEntry
				errs [raceWorkers]error
			)
			race(raceWorkers, func(i int) {
				got[i], errs[i] = b.Inbox.ClaimStale(t.Context(), now, stale, 3)
			})
			seen := map[string]int{}
			for i := range raceWorkers {
				if errs[i] != nil {
					t.Fatalf("round %d, worker %d: %v", round, i, errs[i])
				}
				for _, e := range got[i] {
					seen[e.Event.ID]++
					if e.Deliveries != wantDeliveries {
						t.Errorf("round %d, worker %d: %s handed out with deliveries %d, want %d",
							round, i, e.Event.ID, e.Deliveries, wantDeliveries)
					}
				}
			}
			for id, n := range seen {
				if n > 1 {
					t.Fatalf("round %d: %s was claimed by %d workers in the same pass", round, id, n)
				}
			}
			// Whatever the race left over is still due in this pass;
			// afterwards every event has been handed out exactly once more.
			for _, e := range claim(t, b, now, stale, 0) {
				seen[e.Event.ID]++
				if e.Deliveries != wantDeliveries {
					t.Errorf("round %d: left-over %s has deliveries %d, want %d", round, e.Event.ID, e.Deliveries, wantDeliveries)
				}
			}
			if len(seen) != events {
				t.Fatalf("round %d: %d distinct events claimed, want %d", round, len(seen), events)
			}
			for id, n := range seen {
				if n != 1 {
					t.Fatalf("round %d: %s claimed %d times, want once", round, id, n)
				}
			}
		}
	})

	// busy is the busyFor of StartProcessing: shorter than stale, like the
	// handling time-out is shorter than the grace in the service.
	const busy = 4 * time.Minute
	start := func(t *testing.T, b Backend, ch domain.ChannelType, id string, delivery int, now time.Time, want bool) {
		t.Helper()
		proceed, err := b.Inbox.StartProcessing(t.Context(), ch, id, delivery, now, busy)
		if err != nil || proceed != want {
			t.Fatalf("StartProcessing(%s, %q, delivery %d, %v) = %v, %v; want %v", ch, id, delivery, now, proceed, err, want)
		}
	}
	stop := func(t *testing.T, b Backend, ch domain.ChannelType, id string, delivery int) {
		t.Helper()
		if err := b.Inbox.StopProcessing(t.Context(), ch, id, delivery); err != nil {
			t.Fatalf("StopProcessing(%s, %q, delivery %d): %v", ch, id, delivery, err)
		}
	}
	release := func(t *testing.T, b Backend, ch domain.ChannelType, id string) {
		t.Helper()
		if err := b.Inbox.Release(t.Context(), ch, id); err != nil {
			t.Fatalf("Release(%s, %q): %v", ch, id, err)
		}
	}

	t.Run("StartProcessing", func(t *testing.T) {
		b := factory(t)
		record(t, b, incoming(domain.ChannelLINE, "e1"), t0, true)
		record(t, b, incoming(domain.ChannelLINE, "e2"), t0, true)

		// A worker starts on e1 at +4m: ClaimStale must leave it alone until
		// staleAfter has passed since then, while e2 is due at +5m.
		start(t, b, domain.ChannelLINE, "e1", 1, t0.Add(4*time.Minute), true)
		expectClaim(t, claim(t, b, t0.Add(stale), stale, 0), []string{"e2"}, []int{2})
		expectClaim(t, claim(t, b, t0.Add(4*time.Minute+stale-time.Second), stale, 0), nil, nil)
		// Deliveries was not changed by StartProcessing.
		expectClaim(t, claim(t, b, t0.Add(4*time.Minute+stale), stale, 0), []string{"e1"}, []int{2})

		// A processed event refuses every copy, whatever its number, even
		// one no copy ever started with.
		if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelLINE, "e2", t0.Add(10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range []int{0, 1, 2, 3} {
			start(t, b, domain.ChannelLINE, "e2", delivery, t0.Add(11*time.Minute), false)
		}
		start(t, b, domain.ChannelSlack, "e2", 1, t0.Add(11*time.Minute), true) // another channel: unknown
		// The refusal stamped nothing: e2 stays processed.
		expectClaim(t, claim(t, b, t0.Add(time.Hour), stale, 0), []string{"e1"}, []int{3})

		// An event that was never recorded may proceed, whatever the copy's
		// delivery number, and nothing is stored.
		for _, delivery := range []int{0, 1, 7, 1} {
			start(t, b, domain.ChannelLINE, "never-recorded", delivery, t0, true)
		}
		expectClaim(t, claim(t, b, t0.Add(2*time.Hour), stale, 0), []string{"e1"}, []int{4})
		record(t, b, incoming(domain.ChannelLINE, "never-recorded"), t0.Add(2*time.Hour), true)
	})

	// FirstCopyStarts: the copy that reaches a worker first handles the
	// event, whatever its number. An event whose queue was backlogged past
	// the grace was handed out again twice before its first copy started;
	// that copy must still proceed rather than be dropped in favour of the
	// newer ones, which would only wait through the same backlog again.
	t.Run("FirstCopyStarts", func(t *testing.T) {
		b := factory(t)
		ch := domain.ChannelLINE
		record(t, b, incoming(ch, "e1"), t0, true)
		expectClaim(t, claim(t, b, t0.Add(stale), stale, 0), []string{"e1"}, []int{2})
		expectClaim(t, claim(t, b, t0.Add(2*stale), stale, 0), []string{"e1"}, []int{3})

		s1 := t0.Add(2*stale + time.Minute)
		start(t, b, ch, "e1", 1, s1, true)
		// The copy that started may start again (a retry of its handling);
		// that renews its mark.
		s1 = s1.Add(30 * time.Second)
		start(t, b, ch, "e1", 1, s1, true)
		// While it is busy every other copy is refused, including a copy of
		// unknown origin and one never handed out.
		for _, delivery := range []int{2, 3, 0, 4} {
			start(t, b, ch, "e1", delivery, s1.Add(time.Second), false)
		}
		start(t, b, ch, "e1", 3, s1.Add(busy-time.Second), false)
		// The refusals neither stamped a hand-out (the event is due exactly
		// staleAfter after the last start) nor changed Deliveries.
		expectClaim(t, claim(t, b, s1.Add(stale-time.Second), stale, 0), nil, nil)
		s2 := s1.Add(stale)
		expectClaim(t, claim(t, b, s2, stale, 0), []string{"e1"}, []int{4})

		// busyFor after its start another copy may start, and takes over: it
		// is now the busy one, and every other copy, the previous one
		// included, is refused. Had a refusal moved the start mark, copy 2
		// would be refused here.
		start(t, b, ch, "e1", 2, s1.Add(busy), true)
		for _, delivery := range []int{1, 3, 4, 0} {
			start(t, b, ch, "e1", delivery, s1.Add(busy+time.Second), false)
		}
		// The previous copy can no longer give the event up either.
		stop(t, b, ch, "e1", 1)
		start(t, b, ch, "e1", 4, s1.Add(busy+2*time.Second), false)
		start(t, b, ch, "e1", 2, s1.Add(busy+2*time.Second), true)

		// Processed: no copy proceeds any more.
		if err := b.Inbox.MarkProcessed(t.Context(), ch, "e1", s2.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range []int{0, 1, 2, 4} {
			start(t, b, ch, "e1", delivery, s2.Add(time.Hour), false)
		}
		expectClaim(t, claim(t, b, s2.Add(time.Hour), stale, 0), nil, nil)
	})

	// A claim and a release hand out (or take back) a copy but leave the
	// start mark alone: the copy that started may still be running.
	t.Run("ClaimAndReleaseKeepTheStartMark", func(t *testing.T) {
		b := factory(t)
		ch := domain.ChannelLINE
		record(t, b, incoming(ch, "e1"), t0, true)
		start(t, b, ch, "e1", 1, t0, true)
		// A reconciler with a short staleAfter hands the event out while
		// copy 1 is busy.
		expectClaim(t, claim(t, b, t0.Add(time.Minute), time.Minute, 0), []string{"e1"}, []int{2})
		start(t, b, ch, "e1", 2, t0.Add(time.Minute), false)
		release(t, b, ch, "e1")
		expectClaim(t, claim(t, b, t0.Add(2*time.Minute), stale, 0), []string{"e1"}, []int{2})
		start(t, b, ch, "e1", 2, t0.Add(2*time.Minute), false)
		start(t, b, ch, "e1", 1, t0.Add(3*time.Minute), true)
		start(t, b, ch, "e1", 2, t0.Add(3*time.Minute+busy-time.Second), false)
		start(t, b, ch, "e1", 2, t0.Add(3*time.Minute+busy), true)
	})

	t.Run("StopProcessing", func(t *testing.T) {
		b := factory(t)
		ch := domain.ChannelLINE
		now := t0.Add(time.Hour)
		record(t, b, incoming(ch, "stale-1"), t0, true)
		record(t, b, incoming(ch, "stale-2"), t0.Add(time.Second), true)
		record(t, b, incoming(ch, "fresh"), now, true)
		record(t, b, incoming(ch, "untouched"), now, true)
		start(t, b, ch, "fresh", 1, now.Add(time.Second), true)

		// Only the copy that started can stop: any other number, and an
		// event no copy started on, change nothing.
		stop(t, b, ch, "fresh", 2)
		stop(t, b, ch, "fresh", 0)
		stop(t, b, ch, "untouched", 1)
		start(t, b, ch, "fresh", 3, now.Add(2*time.Second), false)
		expectClaim(t, claim(t, b, now.Add(2*time.Second), stale, 1), []string{"stale-1"}, []int{2})

		// Copy 1 gives up (its worker shuts down): the event was received a
		// moment ago and is not stale, yet the next claim returns it at
		// once, ahead of the stale event, and Deliveries was not changed.
		stop(t, b, ch, "fresh", 1)
		expectClaim(t, claim(t, b, now.Add(3*time.Second), stale, 1), []string{"fresh"}, []int{2})
		expectClaim(t, claim(t, b, now.Add(3*time.Second), stale, 0), []string{"stale-2"}, []int{2})
		// The start mark is gone: any copy may start at once.
		start(t, b, ch, "fresh", 2, now.Add(4*time.Second), true)
		start(t, b, ch, "fresh", 1, now.Add(5*time.Second), false)

		// Stopped events come out ahead of the rest, in claim order among
		// themselves (receive time, then channel and event id).
		start(t, b, ch, "untouched", 1, now.Add(5*time.Second), true)
		stop(t, b, ch, "untouched", 1)
		stop(t, b, ch, "fresh", 2)
		expectClaim(t, claim(t, b, now.Add(6*time.Second), stale, 0), []string{"fresh", "untouched"}, []int{3, 2})

		// Processed and unknown events are ignored.
		start(t, b, ch, "fresh", 3, now.Add(7*time.Second), true)
		if err := b.Inbox.MarkProcessed(t.Context(), ch, "fresh", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		stop(t, b, ch, "fresh", 3)
		stop(t, b, ch, "never-recorded", 1)
		stop(t, b, domain.ChannelSlack, "fresh", 3)
		start(t, b, ch, "fresh", 3, now.Add(9*time.Second), false)
		expectClaim(t, claim(t, b, now.Add(time.Hour), stale, 0), []string{"stale-1", "stale-2", "untouched"}, []int{3, 3, 3})
		record(t, b, incoming(ch, "never-recorded"), now, true)
		record(t, b, incoming(domain.ChannelSlack, "fresh"), now, true)
	})

	// StartRace: copies with different numbers reach workers at the same
	// instant: exactly one proceeds, and only its number may start again.
	t.Run("StartRace", func(t *testing.T) {
		b := factory(t)
		ch := domain.ChannelLINE
		record(t, b, incoming(ch, "evt-race"), t0, true)
		now := t0.Add(time.Minute)
		var (
			proceeds [raceWorkers]bool
			errs     [raceWorkers]error
		)
		race(raceWorkers, func(i int) {
			proceeds[i], errs[i] = b.Inbox.StartProcessing(t.Context(), ch, "evt-race", i, now, busy)
		})
		winner := -1
		for i := range raceWorkers {
			if errs[i] != nil {
				t.Fatalf("copy %d: %v", i, errs[i])
			}
			if proceeds[i] {
				if winner >= 0 {
					t.Fatalf("copies %d and %d both proceeded", winner, i)
				}
				winner = i
			}
		}
		if winner < 0 {
			t.Fatal("no copy proceeded")
		}
		for i := range raceWorkers {
			start(t, b, ch, "evt-race", i, now.Add(time.Second), i == winner)
		}
	})

	// FencingRace: for every event the copy queued by Accept (delivery 1)
	// starts while reconcilers, all at the same instant, claim the event and
	// start their copies, release their claim as after a failed re-publish,
	// or let a started copy give the event up. Two copies with different
	// numbers never both proceed for one event unless a copy that had
	// started stopped in between.
	t.Run("FencingRace", func(t *testing.T) {
		b := factory(t)
		const (
			events  = 32
			lanes   = raceWorkers / 2
			workers = raceWorkers - lanes
		)
		ids := make([]string, events)
		index := map[string]int{}
		for i := range ids {
			ids[i] = fmt.Sprintf("fence-%02d", i)
			index[ids[i]] = i
			record(t, b, incoming(domain.ChannelLINE, ids[i]), t0, true)
		}
		// Every call happens at the same instant, one grace after the
		// records: an event is due until some copy has started on it, and
		// again after that copy stopped.
		now := t0.Add(stale)
		var (
			mu       sync.Mutex
			proceeds [events][]int
			stops    [events]int
			failures []string
		)
		fail := func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			failures = append(failures, fmt.Sprintf(format, args...))
		}
		startCopy := func(i, delivery int, mayStop bool) {
			proceed, err := b.Inbox.StartProcessing(t.Context(), domain.ChannelLINE, ids[i], delivery, now, busy)
			if err != nil {
				fail("StartProcessing(%s, %d): %v", ids[i], delivery, err)
				return
			}
			if !proceed {
				return
			}
			mu.Lock()
			proceeds[i] = append(proceeds[i], delivery)
			if mayStop {
				stops[i]++
			}
			mu.Unlock()
			if mayStop {
				if err := b.Inbox.StopProcessing(t.Context(), domain.ChannelLINE, ids[i], delivery); err != nil {
					fail("StopProcessing(%s, %d): %v", ids[i], delivery, err)
				}
			}
		}
		race(raceWorkers, func(w int) {
			if w < lanes {
				// A lane worker starts the original copies of its events.
				for i := w; i < events; i += lanes {
					startCopy(i, 1, false)
				}
				return
			}
			// A reconciler: claim what is due, then start the copy (and
			// sometimes give it up), or give the claim back.
			for pass := range events {
				claimed, err := b.Inbox.ClaimStale(t.Context(), now, stale, 2)
				if err != nil {
					fail("ClaimStale: %v", err)
					return
				}
				for _, e := range claimed {
					i := index[e.Event.ID]
					switch (i + pass + w) % 4 {
					case 0:
						if err := b.Inbox.Release(t.Context(), domain.ChannelLINE, e.Event.ID); err != nil {
							fail("Release(%s): %v", e.Event.ID, err)
						}
					case 1:
						startCopy(i, e.Deliveries, true)
					default:
						startCopy(i, e.Deliveries, false)
					}
				}
			}
		})
		for _, f := range failures {
			t.Error(f)
		}
		for i, got := range proceeds {
			distinct := slices.Compact(slices.Sorted(slices.Values(got)))
			if len(distinct) > 1+stops[i] {
				t.Errorf("%s: copies of deliveries %v proceeded with only %d stops", ids[i], got, stops[i])
			}
		}
	})

	t.Run("Release", func(t *testing.T) {
		b := factory(t)
		record(t, b, incoming(domain.ChannelLINE, "e1"), t0, true)
		record(t, b, incoming(domain.ChannelLINE, "e2"), t0.Add(time.Minute), true)
		now := t0.Add(time.Hour)
		expectClaim(t, claim(t, b, now, stale, 0), []string{"e1", "e2"}, []int{2, 2})

		// The re-publish of e1 failed: it is due again at once, as if the
		// claim had not happened.
		release(t, b, domain.ChannelLINE, "e1")
		expectClaim(t, claim(t, b, now, stale, 0), []string{"e1"}, []int{2})
		// Released twice in a row (two failed re-publishes): never below 1.
		release(t, b, domain.ChannelLINE, "e1")
		release(t, b, domain.ChannelLINE, "e1")
		release(t, b, domain.ChannelLINE, "e1")
		expectClaim(t, claim(t, b, now, stale, 0), []string{"e1"}, []int{2})

		// Processed and unknown events are ignored.
		if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelLINE, "e2", now); err != nil {
			t.Fatal(err)
		}
		release(t, b, domain.ChannelLINE, "e2")
		release(t, b, domain.ChannelLINE, "never-recorded")
		release(t, b, domain.ChannelSlack, "e1")
		expectClaim(t, claim(t, b, now.Add(time.Second), stale, 0), nil, nil)
		start(t, b, domain.ChannelLINE, "e2", 2, now, false)
		record(t, b, incoming(domain.ChannelLINE, "never-recorded"), now, true)
	})

	// ReplicaMix runs several replicas that record, claim, start, stop,
	// release and finish the same events at once, all within busyFor of each
	// other: once MarkProcessed has returned for an event, neither ClaimStale
	// nor StartProcessing may hand it out again, two copies with different
	// numbers proceed only with a stop in between, and every event ends up
	// processed exactly as recorded.
	t.Run("ReplicaMix", func(t *testing.T) {
		b := factory(t)
		const (
			events   = 24
			replicas = 6
			rounds   = 25
		)
		ids := make([]string, events)
		for i := range ids {
			ids[i] = fmt.Sprintf("mix-%02d", i)
		}
		var (
			clock    atomic.Int64 // milliseconds after t0; every call gets a later instant
			done     [events]atomic.Bool
			firsts   [events]atomic.Int32
			mu       sync.Mutex
			failures []string
			proceeds [events][]int
			stops    [events]int
		)
		tick := func() time.Time { return t0.Add(time.Duration(clock.Add(1)) * time.Millisecond) }
		index := map[string]int{}
		for i, id := range ids {
			index[id] = i
		}
		fail := func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			failures = append(failures, fmt.Sprintf(format, args...))
		}
		finish := func(id string) {
			if err := b.Inbox.MarkProcessed(t.Context(), domain.ChannelLINE, id, tick()); err != nil {
				fail("MarkProcessed(%s): %v", id, err)
				return
			}
			done[index[id]].Store(true)
		}
		// handle starts a copy and, when it may proceed, finishes the event
		// or (giveUp, a worker shutting down) stops it.
		handle := func(r int, id string, delivery int, giveUp bool) {
			wasDone := done[index[id]].Load()
			proceed, err := b.Inbox.StartProcessing(t.Context(), domain.ChannelLINE, id, delivery, tick(), time.Hour)
			if err != nil {
				fail("replica %d StartProcessing(%s): %v", r, id, err)
				return
			}
			if !proceed {
				return
			}
			if wasDone {
				fail("replica %d: StartProcessing let %s proceed after it was processed", r, id)
			}
			mu.Lock()
			proceeds[index[id]] = append(proceeds[index[id]], delivery)
			if giveUp {
				stops[index[id]]++
			}
			mu.Unlock()
			if !giveUp {
				finish(id)
				return
			}
			if err := b.Inbox.StopProcessing(t.Context(), domain.ChannelLINE, id, delivery); err != nil {
				fail("replica %d StopProcessing(%s): %v", r, id, err)
			}
		}
		race(replicas, func(r int) {
			for round := range rounds {
				// Webhook (re)deliveries of every event to every replica.
				for _, i := range []int{(r + round) % events, (r*7 + round*3) % events} {
					first, err := b.Inbox.Record(t.Context(), incoming(domain.ChannelLINE, ids[i]), tick())
					if err != nil {
						fail("replica %d Record(%s): %v", r, ids[i], err)
						continue
					}
					if first {
						firsts[i].Add(1)
						if (r+round)%3 == 0 {
							handle(r, ids[i], 1, round%4 == 0) // processed straight from the webhook
						}
					}
				}
				var before [events]bool
				for i := range done {
					before[i] = done[i].Load()
				}
				claimed, err := b.Inbox.ClaimStale(t.Context(), tick(), 0, 4)
				if err != nil {
					fail("replica %d ClaimStale: %v", r, err)
					continue
				}
				for k, e := range claimed {
					if before[index[e.Event.ID]] {
						fail("replica %d: ClaimStale handed out %s after it was processed", r, e.Event.ID)
					}
					switch (r + round + k) % 4 {
					case 0: // the re-publish failed
						if err := b.Inbox.Release(t.Context(), domain.ChannelLINE, e.Event.ID); err != nil {
							fail("replica %d Release(%s): %v", r, e.Event.ID, err)
						}
					case 1: // a worker picks the copy up
						handle(r, e.Event.ID, e.Deliveries, false)
					case 2: // a worker picks the copy up and shuts down
						handle(r, e.Event.ID, e.Deliveries, true)
					default: // the copy is still queued somewhere
					}
				}
			}
		})
		for _, f := range failures {
			t.Error(f)
		}
		for i, got := range proceeds {
			distinct := slices.Compact(slices.Sorted(slices.Values(got)))
			if len(distinct) > 1+stops[i] {
				t.Errorf("%s: copies of deliveries %v proceeded with only %d stops", ids[i], got, stops[i])
			}
		}
		if t.Failed() {
			return
		}
		// Drain: whatever is left is handed out once more and finished.
		for _, e := range claim(t, b, t0.Add(24*time.Hour), 0, 0) {
			if done[index[e.Event.ID]].Load() {
				t.Fatalf("%s handed out after it was processed", e.Event.ID)
			}
			finish(e.Event.ID)
		}
		for _, e := range claim(t, b, t0.Add(48*time.Hour), 0, 0) {
			t.Errorf("%s still handed out after everything was processed", e.Event.ID)
		}
		for i, id := range ids {
			switch n := firsts[i].Load(); {
			case n > 1:
				t.Errorf("%s: %d Record calls reported a first sighting", id, n)
			case n == 1 && !done[i].Load():
				t.Errorf("%s was recorded but never processed", id)
			default:
				// A recorded event stays a duplicate; one never recorded in
				// this run is new.
				record(t, b, incoming(domain.ChannelLINE, id), t0.Add(72*time.Hour), n == 0)
			}
		}
	})
}
