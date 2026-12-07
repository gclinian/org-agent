package storagetest

import (
	"fmt"
	"reflect"
	"slices"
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
}
