package mock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

func sampleCard() domain.ApprovalCard {
	return domain.ApprovalCard{
		TaskID:   "7f3a2b00-0000-4000-8000-000000000000",
		Revision: 1,
		Title:    "整理台積電報價",
		Assigner: "王董",
		Assignee: "王小明",
		Summary:  "已彙整最新報價",
		Sections: []domain.CardSection{{Title: "報價重點", Items: []string{"總額 NT$1,260,000"}}},
		Meeting:  &domain.MeetingProposal{Title: "報價討論", Start: testNow, End: testNow.Add(3600e9), Attendees: []string{"王董"}},
		Actions: []domain.CardAction{
			{Type: domain.ActionApprove, TaskID: "7f3a2b00-0000-4000-8000-000000000000", Revision: 1, Label: domain.LabelApprove},
			{Type: domain.ActionReject, TaskID: "7f3a2b00-0000-4000-8000-000000000000", Revision: 1},
		},
		CreatedAt: testNow,
	}
}

func send(t *testing.T, a *Adapter, to string, msg domain.OutboundMessage) {
	t.Helper()
	if err := a.SendMessage(context.Background(), to, msg); err != nil {
		t.Fatalf("SendMessage(%s): %v", to, err)
	}
}

func seqs(recs []Record) []int64 {
	out := make([]int64, len(recs))
	for i, r := range recs {
		out[i] = r.Seq
	}
	return out
}

func equalSeqs(got []Record, want ...int64) bool {
	s := seqs(got)
	if len(s) != len(want) {
		return false
	}
	for i := range s {
		if s[i] != want[i] {
			return false
		}
	}
	return true
}

func TestSendMessageRecords(t *testing.T) {
	a := newTestAdapter(t, Config{})
	if a.LastSeq() != 0 || len(a.All()) != 0 {
		t.Fatal("new adapter not empty")
	}
	send(t, a, "mock-boss", domain.TextMessage("收到").WithReplyToken("rt"))
	send(t, a, "mock-xiaoming", domain.CardMessage(sampleCard()))
	send(t, a, "mock-boss", domain.ReportMessage(domain.TaskReport{TaskID: "t", Title: "結案", Status: domain.StatusCompleted}))

	all := a.All()
	if !equalSeqs(all, 1, 2, 3) || a.LastSeq() != 3 {
		t.Fatalf("seqs = %v, last %d", seqs(all), a.LastSeq())
	}
	first := all[0]
	if first.Recipient != "mock-boss" || first.Text != "收到" || first.Message.ReplyToken != "rt" || !first.SentAt.Equal(testNow) {
		t.Fatalf("first record = %+v", first)
	}
	if card := all[1]; card.Message.Kind != domain.MessageApprovalCard || card.Text != card.Message.PlainText() || card.Message.Card == nil {
		t.Fatalf("card record = %+v", card)
	}
	if got := a.Messages("mock-boss"); !equalSeqs(got, 1, 3) {
		t.Fatalf("Messages(boss) = %v", seqs(got))
	}
	if got := a.Messages("nobody"); len(got) != 0 {
		t.Fatalf("Messages(nobody) = %v", seqs(got))
	}
	if got := a.Since(1, ""); !equalSeqs(got, 2, 3) {
		t.Fatalf("Since(1, all) = %v", seqs(got))
	}
	if got := a.Since(1, "mock-boss"); !equalSeqs(got, 3) {
		t.Fatalf("Since(1, boss) = %v", seqs(got))
	}
	if got := a.Since(3, ""); len(got) != 0 {
		t.Fatalf("Since(3) = %v", seqs(got))
	}
}

func TestSendMessageRejects(t *testing.T) {
	a := newTestAdapter(t, Config{})
	if err := a.SendMessage(context.Background(), "", domain.TextMessage("x")); err == nil {
		t.Fatal("empty recipient accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.SendMessage(ctx, "u", domain.TextMessage("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: error = %v", err)
	}
	if a.LastSeq() != 0 {
		t.Fatal("rejected sends were recorded")
	}
}

func TestRecordsAreCopies(t *testing.T) {
	a := newTestAdapter(t, Config{})
	msg := domain.CardMessage(sampleCard())
	send(t, a, "u", msg)

	// Mutating the sender's message does not change the record.
	msg.Card.Title = "changed"
	msg.Card.Sections[0].Items[0] = "changed"
	msg.Card.Actions[0].Label = "changed"
	msg.Card.Meeting.Attendees[0] = "changed"

	// Mutating a returned record does not change the stored one.
	got := a.All()[0]
	got.Message.Card.Sections[0].Title = "changed"
	got.Recipient = "changed"

	again := a.All()[0]
	c := again.Message.Card
	if again.Recipient != "u" || c.Title != "整理台積電報價" || c.Sections[0].Title != "報價重點" ||
		c.Sections[0].Items[0] != "總額 NT$1,260,000" || c.Actions[0].Label != domain.LabelApprove ||
		c.Meeting.Attendees[0] != "王董" {
		t.Fatalf("stored record was mutated: %+v", c)
	}

	report := domain.ReportMessage(domain.TaskReport{TaskID: "t", Outcomes: []string{"已建立會議"}})
	send(t, a, "u", report)
	report.Report.Outcomes[0] = "changed"
	if got := a.Messages("u")[1].Message.Report.Outcomes[0]; got != "已建立會議" {
		t.Fatalf("report outcome mutated: %q", got)
	}
}

func TestResetKeepsSequence(t *testing.T) {
	a := newTestAdapter(t, Config{})
	send(t, a, "u", domain.TextMessage("1"))
	send(t, a, "u", domain.TextMessage("2"))
	a.FailNext(5, errors.New("down"))
	a.Reset()
	if len(a.All()) != 0 {
		t.Fatal("Reset left records")
	}
	if a.LastSeq() != 2 {
		t.Fatalf("LastSeq after Reset = %d, want 2", a.LastSeq())
	}
	send(t, a, "u", domain.TextMessage("3")) // FailNext was disarmed
	if got := a.All(); !equalSeqs(got, 3) {
		t.Fatalf("after Reset seqs = %v", seqs(got))
	}
}

func TestCapacityEviction(t *testing.T) {
	a := newTestAdapter(t, Config{Capacity: 3})
	for i := range 10 {
		send(t, a, fmt.Sprintf("u%d", i%2), domain.TextMessage(fmt.Sprint(i)))
	}
	if got := a.All(); !equalSeqs(got, 8, 9, 10) {
		t.Fatalf("All() = %v, want [8 9 10]", seqs(got))
	}
	if got := a.Messages("u1"); !equalSeqs(got, 8, 10) {
		t.Fatalf("Messages(u1) = %v", seqs(got))
	}
	if a.LastSeq() != 10 {
		t.Fatalf("LastSeq = %d", a.LastSeq())
	}
	if c := cap(a.records); c > 2*3 {
		t.Fatalf("backing array grew to %d", c)
	}
}

func TestFailNext(t *testing.T) {
	a := newTestAdapter(t, Config{})
	boom := errors.New("platform down")
	a.FailNext(2, boom)
	for i := range 2 {
		if err := a.SendMessage(context.Background(), "u", domain.TextMessage("x")); !errors.Is(err, boom) {
			t.Fatalf("send %d: error = %v, want boom", i, err)
		}
	}
	if a.LastSeq() != 0 || len(a.All()) != 0 {
		t.Fatal("failed sends were recorded")
	}
	send(t, a, "u", domain.TextMessage("third"))
	if got := a.All(); !equalSeqs(got, 1) {
		t.Fatalf("seqs = %v, want [1]", seqs(got))
	}

	a.FailNext(1, nil)
	if err := a.SendMessage(context.Background(), "u", domain.TextMessage("x")); err == nil {
		t.Fatal("FailNext with nil error did not fail")
	}
	a.FailNext(3, boom)
	a.FailNext(0, boom)
	send(t, a, "u", domain.TextMessage("disarmed"))
}

func TestWaitForAlreadyPresent(t *testing.T) {
	a := newTestAdapter(t, Config{})
	send(t, a, "u", domain.TextMessage("a"))
	send(t, a, "v", domain.TextMessage("b"))
	send(t, a, "u", domain.TextMessage("c"))

	rec, err := a.WaitFor(context.Background(), "u", 0, nil)
	if err != nil || rec.Seq != 1 {
		t.Fatalf("WaitFor = %+v, %v", rec, err)
	}
	rec, err = a.WaitFor(context.Background(), "u", 1, nil)
	if err != nil || rec.Seq != 3 {
		t.Fatalf("WaitFor after 1 = %+v, %v", rec, err)
	}
	rec, err = a.WaitFor(context.Background(), "", 0, func(r Record) bool { return r.Text == "b" })
	if err != nil || rec.Seq != 2 || rec.Recipient != "v" {
		t.Fatalf("WaitFor any/match = %+v, %v", rec, err)
	}
}

func TestWaitForBlocksUntilMatch(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	send(t, a, "u", domain.TextMessage("old"))

	type result struct {
		rec Record
		err error
	}
	done := make(chan result, 1)
	go func() {
		rec, err := a.WaitFor(context.Background(), "u", 1, func(r Record) bool {
			return r.Message.Kind == domain.MessageApprovalCard
		})
		done <- result{rec, err}
	}()

	recv(t, blocked) // waiting: "old" is at or before afterSeq
	send(t, a, "v", domain.CardMessage(sampleCard()))
	recv(t, blocked) // woke, other recipient does not count
	send(t, a, "u", domain.TextMessage("not a card"))
	recv(t, blocked) // woke, match rejected it
	send(t, a, "u", domain.CardMessage(sampleCard()))

	res := recv(t, done)
	if res.err != nil || res.rec.Seq != 4 || res.rec.Recipient != "u" || res.rec.Message.Card == nil {
		t.Fatalf("WaitFor = %+v, %v", res.rec, res.err)
	}
	select {
	case <-blocked:
		t.Fatal("WaitFor blocked again after returning")
	default:
	}
}

func TestWaitForContextCancelled(t *testing.T) {
	a := newTestAdapter(t, Config{})
	hook, blocked := waitSignal()
	a.waitHook = hook
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := a.WaitFor(ctx, "u", 0, nil)
		errc <- err
	}()
	recv(t, blocked)
	cancel()
	if err := recv(t, errc); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}

	// An already-done context with nothing to return fails immediately.
	if _, err := a.WaitFor(ctx, "u", 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}

func TestWaitForMatchMayUseAdapter(t *testing.T) {
	a := newTestAdapter(t, Config{})
	send(t, a, "u", domain.TextMessage("x"))
	rec, err := a.WaitFor(context.Background(), "u", 0, func(r Record) bool { return a.LastSeq() == r.Seq })
	if err != nil || rec.Seq != 1 {
		t.Fatalf("WaitFor = %+v, %v", rec, err)
	}
}

func TestConcurrentSenders(t *testing.T) {
	const senders, perSender = 16, 50
	a := newTestAdapter(t, Config{Capacity: senders * perSender})

	waiters := make(chan Record, senders)
	var wg sync.WaitGroup
	for i := range senders {
		to := fmt.Sprintf("u%d", i)
		wg.Add(2)
		go func() {
			defer wg.Done()
			rec, err := a.WaitFor(context.Background(), to, 0, func(r Record) bool { return r.Text == "last" })
			if err != nil {
				t.Errorf("WaitFor(%s): %v", to, err)
			}
			waiters <- rec
		}()
		go func() {
			defer wg.Done()
			for j := range perSender {
				text := fmt.Sprint(j)
				if j == perSender-1 {
					text = "last"
				}
				if err := a.SendMessage(context.Background(), to, domain.TextMessage(text)); err != nil {
					t.Errorf("send: %v", err)
				}
				a.Since(0, to)
				a.LastSeq()
			}
		}()
	}
	wg.Wait()
	close(waiters)
	for rec := range waiters {
		if rec.Text != "last" {
			t.Fatalf("waiter got %+v", rec)
		}
	}

	all := a.All()
	if len(all) != senders*perSender || a.LastSeq() != senders*perSender {
		t.Fatalf("records = %d, last seq %d", len(all), a.LastSeq())
	}
	for i, r := range all {
		if r.Seq != int64(i+1) {
			t.Fatalf("record %d has seq %d", i, r.Seq)
		}
	}
	for i := range senders {
		got := a.Messages(fmt.Sprintf("u%d", i))
		if len(got) != perSender {
			t.Fatalf("u%d has %d records", i, len(got))
		}
		for j, r := range got {
			want := fmt.Sprint(j)
			if j == perSender-1 {
				want = "last"
			}
			if r.Text != want {
				t.Fatalf("u%d record %d text %q, want %q (per-sender order lost)", i, j, r.Text, want)
			}
		}
	}
}

// A retried delivery is recorded again (the mock never de-duplicates), and
// each record carries the sender's idempotency key so tests can tell a
// retry of the same logical message from a new one.
func TestSendMessageRecordsIdempotencyKey(t *testing.T) {
	a := newTestAdapter(t, Config{})
	card := domain.CardMessage(sampleCard()).WithIdempotencyKey("t1:card:r1")
	send(t, a, "mock-xiaoming", card)
	send(t, a, "mock-xiaoming", card)
	send(t, a, "mock-boss", domain.TextMessage("已交辦"))

	all := a.All()
	if len(all) != 3 {
		t.Fatalf("records = %d, want every send kept", len(all))
	}
	for i, want := range []string{"t1:card:r1", "t1:card:r1", ""} {
		if all[i].IdempotencyKey != want || all[i].Message.IdempotencyKey != want {
			t.Fatalf("record %d key = %q / %q, want %q", i, all[i].IdempotencyKey, all[i].Message.IdempotencyKey, want)
		}
	}
}

func TestRecordsCopyAlternativeSlots(t *testing.T) {
	a := newTestAdapter(t, Config{})
	card := sampleCard()
	card.AlternativeSlots = []domain.TimeSlot{{Start: testNow, End: testNow.Add(time.Hour)}}
	msg := domain.CardMessage(card)
	send(t, a, "u", msg)
	msg.Card.AlternativeSlots[0].Start = time.Time{}
	if got := a.All()[0].Message.Card.AlternativeSlots[0].Start; !got.Equal(testNow) {
		t.Fatalf("stored alternative slot was mutated: %v", got)
	}
}
