package app_test

// End-to-end scenarios for the review follow-up: durable intake, delivery
// tracking, slot conflicts at approval, the supervisor's conversation
// history, unreachable assignees, notes and alternative slots on the card,
// platform handshakes, voice in mock mode and the demo data refresh. Like
// the scenarios in e2e_test.go they run on the memory backend and on
// PostgreSQL.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/internal/service"
)

// bossTasks lists the tasks the seeded boss dispatched.
func (h *harness) bossTasks() []domain.Task {
	h.t.Helper()
	tasks, err := h.app.Tasks.List(context.Background(), ports.TaskFilter{AssignerID: demodata.EmpBoss})
	if err != nil {
		h.t.Fatalf("list tasks: %v", err)
	}
	return tasks
}

// waitTask polls until the stored task satisfies ok.
func (h *harness) waitTask(id, what string, ok func(*domain.Task) bool) *domain.Task {
	h.t.Helper()
	deadline := time.Now().Add(stepTimeout)
	for {
		task := h.task(id)
		if ok(task) {
			return task
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("task %s never got %s: %+v\n%s", id, what, task, h.dump())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// quiet waits a moment for work that must NOT happen to have had the chance.
func quiet() { time.Sleep(300 * time.Millisecond) }

// ---- (a) durable intake ---------------------------------------------------------

// lossyBus loses the first `lose` messages published on TopicIncomingEvent:
// Publish reports success but the message never reaches a worker, as when
// the process dies right after acknowledging the webhook.
type lossyBus struct {
	ports.EventBus
	mu   sync.Mutex
	lose int
	lost int
}

func (b *lossyBus) Publish(ctx context.Context, topic, key string, payload []byte) error {
	b.mu.Lock()
	if topic == ports.TopicIncomingEvent && b.lose > 0 {
		b.lose--
		b.lost++
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	return b.EventBus.Publish(ctx, topic, key, payload)
}

func (b *lossyBus) Lost() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lost
}

// TestLostIncomingEventIsRecoveredOnce: a webhook is accepted (200) but its
// bus message is lost. Nothing happens until the reconciler finds the
// unprocessed event in the durable inbox; then the task is created exactly
// once, and neither later reconcile passes nor a platform redelivery
// process it again.
func TestLostIncomingEventIsRecoveredOnce(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		lossy := &lossyBus{lose: 1}
		h := newHarness(t, backend, withWrapBus(func(inner ports.EventBus) ports.EventBus {
			lossy.EventBus = inner
			return lossy
		}))
		event := map[string]any{"event_id": "evt-lost-1", "user_id": boss, "type": "text", "text": demoRequest}

		h.webhook(event)
		if lossy.Lost() != 1 {
			t.Fatalf("lost %d bus messages, want 1", lossy.Lost())
		}
		quiet()
		if got := h.mock.Messages(boss); len(got) != 0 {
			t.Fatalf("the boss got a reply although the event was lost:\n%s", h.dump())
		}
		if tasks := h.bossTasks(); len(tasks) != 0 {
			t.Fatalf("tasks were created from a lost event: %d", len(tasks))
		}

		// Within the grace period the event counts as in flight.
		if n, err := h.app.Orchestrator.Reconcile(ctx); err != nil || n != 0 {
			t.Fatalf("early reconcile = %d, %v; want 0 (event still within its grace)", n, err)
		}
		h.clock.Advance(service.DefaultIncomingGrace + time.Second)
		if n, err := h.app.Orchestrator.Reconcile(ctx); err != nil || n != 1 {
			t.Fatalf("reconcile = %d, %v; want the lost event handed out again", n, err)
		}
		ack := h.wait(boss, 0, "the dispatch acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))

		// Processed now: further passes and a redelivery change nothing.
		h.clock.Advance(service.DefaultIncomingGrace + time.Second)
		if _, err := h.app.Orchestrator.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		h.webhook(event)
		quiet()
		if tasks := h.bossTasks(); len(tasks) != 1 || tasks[0].ID != card.Message.Card.TaskID {
			t.Fatalf("tasks after recovery = %d, want exactly the one on the card", len(tasks))
		}
		if got := countKind(h.mock.Messages(boss), domain.MessageText); got != 1 {
			t.Fatalf("boss got %d replies, want 1 acknowledgement\n%s", got, h.dump())
		}
		if got := countKind(h.mock.Messages(xiaoming), domain.MessageApprovalCard); got != 1 {
			t.Fatalf("subordinate got %d cards, want 1", got)
		}
	})
}

// ---- (b) two approvals for the same slot -----------------------------------------

// TestSecondApprovalForTakenSlotIsRedrafted: two tasks propose the same
// slot. The first approval books it; the second approval finds it taken,
// creates no meeting, and the task comes back with a new card for another
// slot, which can then be approved.
func TestSecondApprovalForTakenSlotIsRedrafted(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		nextWed := time.Date(2026, 12, 16, 14, 0, 0, 0, h.loc)

		h.say(boss, "幫我叫小明約下週三下午跟大安科技開檢討會。")
		first := h.wait(xiaoming, 0, "the first task's card", isCardRevision(1))
		h.say(boss, "幫我叫小明約下週三下午跟宏遠電子開會。")
		second := h.wait(xiaoming, first.Seq, "the second task's card", isCardRevision(1))
		cardA, cardB := first.Message.Card, second.Message.Card
		if cardA.TaskID == cardB.TaskID {
			t.Fatal("both cards belong to the same task")
		}
		for _, c := range []*domain.ApprovalCard{cardA, cardB} {
			if c.Meeting == nil || !c.Meeting.Start.Equal(nextWed) {
				t.Fatalf("card of %s proposes %+v, want %s for both", c.TaskID, c.Meeting, nextWed)
			}
		}

		h.click(xiaoming, mustAction(t, cardA, domain.ActionApprove))
		h.wait(boss, 0, "the first report", isKind(domain.MessageTaskReport))
		h.waitStatus(cardA.TaskID, domain.StatusCompleted)

		h.click(xiaoming, mustAction(t, cardB, domain.ActionApprove))
		redrafted := h.wait(xiaoming, second.Seq, "the redrafted card of the second task", func(r mock.Record) bool {
			return isCardRevision(2)(r) && r.Message.Card.TaskID == cardB.TaskID
		})
		m := redrafted.Message.Card.Meeting
		if m == nil {
			t.Fatalf("redrafted card has no meeting:\n%s", redrafted.Text)
		}
		if m.Start.Before(nextWed.Add(time.Hour)) && m.End.After(nextWed) {
			t.Fatalf("redrafted card proposes %s–%s, which overlaps the booked %s", m.Start, m.End, nextWed)
		}
		if got := h.agentMeetings(demodata.EmpXiaoming, nextWed); len(got) != 1 || got[0].TaskID != cardA.TaskID {
			t.Fatalf("meetings after the conflicting approval = %+v, want only the first task's", got)
		}
		taskB := h.task(cardB.TaskID)
		if taskB.Status != domain.StatusWaitingApproval || taskB.Revision != 2 || taskB.Result != nil {
			t.Fatalf("second task: status %s revision %d result %+v", taskB.Status, taskB.Revision, taskB.Result)
		}
		if got := countKind(h.mock.Messages(boss), domain.MessageTaskReport); got != 1 {
			t.Fatalf("boss got %d reports, want 1 (the second task is not closed)", got)
		}

		// The new slot can be approved and is booked.
		h.click(xiaoming, mustAction(t, redrafted.Message.Card, domain.ActionApprove))
		h.waitStatus(cardB.TaskID, domain.StatusCompleted)
		all := append(h.agentMeetings(demodata.EmpXiaoming, nextWed), h.agentMeetings(demodata.EmpXiaoming, m.Start)...)
		booked := map[string]domain.Meeting{}
		for _, mt := range all {
			booked[mt.ID] = mt
		}
		if len(booked) != 2 {
			t.Fatalf("agent meetings = %+v, want one per task", booked)
		}
	})
}

// ---- (c) clarification through stored history -----------------------------------

// TestClarificationRoundTrip: a name two colleagues share makes the agent
// ask which one is meant; the boss's bare answer is understood only through
// the stored conversation, and the ORIGINAL request is dispatched to the
// person named.
func TestClarificationRoundTrip(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.addEmployee(domain.Employee{
			ID: "emp-meiling-lin", Name: "林美玲", Aliases: []string{"美玲"},
			Role: domain.RoleStaff, Title: "業務專員", Department: "業務部",
			ManagerID: demodata.EmpBoss, Active: true,
		}, "mock-meiling-lin")

		const request = "請美玲整理一下大安科技上季的報價"
		h.say(boss, request)
		question := h.wait(boss, 0, "the clarifying question", isKind(domain.MessageText))
		if !strings.Contains(question.Text, "張美玲") || !strings.Contains(question.Text, "林美玲") || !strings.Contains(question.Text, "？") {
			t.Fatalf("question = %q, want both colleagues named and a question", question.Text)
		}
		if tasks := h.bossTasks(); len(tasks) != 0 {
			t.Fatalf("an ambiguous request was dispatched: %+v", tasks)
		}

		h.say(boss, "張美玲")
		ack := h.wait(boss, question.Seq, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給張美玲的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := h.wait(demodata.MockMeiling, 0, "the approval card", isCardRevision(1))
		task := h.task(card.Message.Card.TaskID)
		if task.AssigneeID != demodata.EmpMeiling || !strings.Contains(task.Instructions, "大安科技上季的報價") {
			t.Fatalf("task: assignee %s instructions %q, want 張美玲 with the original request", task.AssigneeID, task.Instructions)
		}
		if got := h.bossTasks(); len(got) != 1 {
			t.Fatalf("tasks = %d, want 1", len(got))
		}
		if got := h.mock.Messages("mock-meiling-lin"); len(got) != 0 {
			t.Fatalf("林美玲 was contacted:\n%s", h.dump())
		}
	})
}

// ---- (d) one report while the closing notice keeps failing ----------------------

// failAfterReport arms the mock channel's FailNext right after a closing
// report went out, so the following closing notice to the assignee fails
// `failures` times.
type failAfterReport struct {
	ports.ChannelAdapter
	failures int
	armed    sync.Once
}

func (f *failAfterReport) SendMessage(ctx context.Context, to string, msg domain.OutboundMessage) error {
	if err := f.ChannelAdapter.SendMessage(ctx, to, msg); err != nil {
		return err
	}
	if msg.Kind == domain.MessageTaskReport {
		f.armed.Do(func() { f.ChannelAdapter.(*mock.Adapter).FailNext(f.failures, nil) })
	}
	return nil
}

// TestReportSentOnceWhileClosingNoticeFails: the assignee's closing notice
// fails three times before it goes through. The retries re-send the notice
// only (under one idempotency key), and the boss gets exactly one report.
func TestReportSentOnceWhileClosingNoticeFails(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		h := newHarness(t, backend, withWrapChannel(func(a ports.ChannelAdapter) ports.ChannelAdapter {
			if a.Type() != domain.ChannelMock {
				return a
			}
			return &failAfterReport{ChannelAdapter: a, failures: 3}
		}))

		h.say(boss, demoRequest)
		first := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		taskID := first.Message.Card.TaskID
		h.click(xiaoming, mustAction(t, first.Message.Card, domain.ActionApprove))

		h.wait(xiaoming, first.Seq, "the closing notice", func(r mock.Record) bool {
			return r.IdempotencyKey == taskID+":closing-notice"
		})
		// The notice is recorded just before the task is marked notified.
		task := h.waitTask(taskID, "marked notified", func(t *domain.Task) bool { return t.ClosureNotifiedAt != nil })
		if task.ReportDeliveredAt == nil || task.DeliveryFailedSince != nil {
			t.Fatalf("task delivery state: report %v failing since %v", task.ReportDeliveredAt, task.DeliveryFailedSince)
		}
		quiet()
		reports := 0
		for _, r := range h.mock.Messages(boss) {
			if r.Message.Kind == domain.MessageTaskReport {
				reports++
				if r.IdempotencyKey != taskID+":report" {
					t.Errorf("report idempotency key = %q", r.IdempotencyKey)
				}
			}
		}
		if reports != 1 {
			t.Fatalf("boss got %d reports, want exactly 1\n%s", reports, h.dump())
		}
		notices := 0
		for _, r := range h.mock.Messages(xiaoming) {
			if r.IdempotencyKey == taskID+":closing-notice" {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("assignee got %d closing notices, want 1 (failed sends are not recorded)", notices)
		}

		events, err := h.app.Tasks.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		notified := 0
		for _, e := range events {
			if e.Type == domain.TaskEventNotified {
				notified++
				var p struct {
					AssigneeNotified bool `json:"assignee_notified"`
				}
				if err := json.Unmarshal(e.Payload, &p); err != nil || !p.AssigneeNotified {
					t.Errorf("notified payload = %s (%v), want assignee_notified true", e.Payload, err)
				}
			}
			if e.Type == domain.TaskEventDeliveryAbandoned {
				t.Errorf("a delivery was abandoned: %s", e.Payload)
			}
		}
		if notified != 1 {
			t.Fatalf("task.notified recorded %d times, want 1", notified)
		}
	})
}

// ---- (e) a subordinate nobody can reach ------------------------------------------

// TestDispatchToUnreachableSubordinateIsRefused: an employee with no chat
// account is not given a task that could never reach them, and the boss is
// told why.
func TestDispatchToUnreachableSubordinateIsRefused(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.addEmployee(domain.Employee{
			ID: "emp-dawei", Name: "趙大偉", Aliases: []string{"大偉"},
			Role: domain.RoleStaff, Title: "業務專員", Department: "業務部",
			ManagerID: demodata.EmpBoss, Active: true,
		}, "")

		h.say(boss, "幫我叫大偉查一下大安科技上季的報價")
		reply := h.wait(boss, 0, "the refusal", isKind(domain.MessageText))
		if !strings.Contains(reply.Text, "趙大偉") || !strings.Contains(reply.Text, "綁定") || strings.Contains(reply.Text, "已交辦給") {
			t.Fatalf("reply = %q, want an explanation that 趙大偉 has no bound account", reply.Text)
		}
		quiet()
		if tasks := h.bossTasks(); len(tasks) != 0 {
			t.Fatalf("a task was created for an unreachable assignee: %+v", tasks)
		}
	})
}

// ---- (f) notes and alternative slots on the card ----------------------------------

// TestCardShowsNotesAndAlternativeSlots: the requested hour is taken, so the
// agent proposes another slot, says so in a note, and lists the other
// workable slots, all of which reach the approval card as data and as text.
func TestCardShowsNotesAndAlternativeSlots(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		// 下週三 16:00–17:00 is taken by 內部專案同步 in the seed.
		h.say(boss, "幫我叫小明約下週三下午4點跟大安科技開檢討會。")
		rec := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		card := rec.Message.Card
		if card.Meeting == nil || card.Meeting.Start.Hour() == 16 {
			t.Fatalf("meeting = %+v, want a slot other than the taken 16:00", card.Meeting)
		}
		if !strings.Contains(card.Notes, "16:00") {
			t.Fatalf("card notes = %q, want the note that 16:00 is taken", card.Notes)
		}
		if len(card.AlternativeSlots) == 0 {
			t.Fatalf("card has no alternative slots:\n%s", rec.Text)
		}
		for _, s := range card.AlternativeSlots {
			if s.Start.Equal(card.Meeting.Start) || !s.End.After(s.Start) {
				t.Errorf("alternative slot %+v repeats the proposal or is empty", s)
			}
		}
		for _, want := range []string{"其他可行時段：", "備註："} {
			if !strings.Contains(rec.Text, want) {
				t.Errorf("card text lacks %q:\n%s", want, rec.Text)
			}
		}
		if want := card.TaskID + ":card:r1"; rec.IdempotencyKey != want {
			t.Errorf("card idempotency key = %q, want %q", rec.IdempotencyKey, want)
		}
	})
}

// ---- (g) platform handshake through the app handler -------------------------------

// handshakeAdapter answers requests carrying X-Test-Handshake itself, as a
// platform's URL verification would be answered.
type handshakeAdapter struct{ ports.ChannelAdapter }

func (a handshakeAdapter) ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error) {
	if c := r.Header.Get("X-Test-Handshake"); c != "" {
		return nil, &ports.WebhookReply{ContentType: "application/json", Body: []byte(`{"challenge":"` + c + `"}`)}
	}
	return a.ChannelAdapter.ParseWebhook(r)
}

// TestWebhookHandshakeIsAnsweredByTheAdapter: a *ports.WebhookReply from
// ParseWebhook reaches the caller through the real application handler, and
// nothing is processed.
func TestWebhookHandshakeIsAnsweredByTheAdapter(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		h := newHarness(t, backend, withWrapChannel(func(a ports.ChannelAdapter) ports.ChannelAdapter {
			return handshakeAdapter{a}
		}))
		req, err := http.NewRequest(http.MethodPost, h.url+"/webhooks/mock",
			strings.NewReader(`{"user_id":"mock-boss","text":"`+demoRequest+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Test-Handshake", "abc123")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" || string(body) != `{"challenge":"abc123"}` {
			t.Fatalf("handshake = %d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
		quiet()
		if len(h.mock.All()) != 0 || len(h.bossTasks()) != 0 {
			t.Fatalf("the handshake request was processed:\n%s", h.dump())
		}
		// Ordinary requests still work.
		h.say(boss, demoRequest)
		h.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
	})
}

// ---- voice in mock mode ------------------------------------------------------------

// TestVoiceWithoutTranscriberIsDeclined: the offline mock LLM does not
// transcribe audio, so recorded audio is answered with the please-type
// notice and nothing is dispatched (it used to be turned into the demo
// request whatever was said).
func TestVoiceWithoutTranscriberIsDeclined(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.webhook(map[string]any{"user_id": boss, "type": "voice", "audio_base64": base64.StdEncoding.EncodeToString([]byte("fake m4a"))})
		reply := h.wait(boss, 0, "the voice notice", isKind(domain.MessageText))
		if !strings.Contains(reply.Text, "語音") || !strings.Contains(reply.Text, "文字") {
			t.Fatalf("reply = %q, want the please-type notice", reply.Text)
		}
		quiet()
		if tasks := h.bossTasks(); len(tasks) != 0 {
			t.Fatalf("untranscribed audio dispatched %d tasks", len(tasks))
		}
	})
}

// ---- demo data follows the calendar -----------------------------------------------

// TestDemoDataFollowsTheLocalDate: the demo dataset is re-seeded when the
// local date changes, so "last quarter" and "next week" keep their data
// while the service runs; meetings the agents booked are kept.
func TestDemoDataFollowsTheLocalDate(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		h := newHarness(t, backend, withStart(func(loc *time.Location) time.Time {
			return time.Date(2026, 12, 24, 10, 0, 0, 0, loc) // Thursday, 2026 Q4
		}))
		lastQuarter := func(today time.Time) []domain.Quote {
			t.Helper()
			qs, err := h.app.CRM.SearchQuotes(ctx, domain.QuoteQuery{
				Customer: "大安科技", From: demodata.LastQuarterStart(today), To: demodata.LastQuarterEnd(today),
			})
			if err != nil {
				t.Fatal(err)
			}
			return qs
		}
		seedMeetingsNextWeek := func(today time.Time) int {
			t.Helper()
			from := demodata.WeekStart(today).AddDate(0, 0, 7)
			ms, err := h.app.Calendar.ListMeetings(ctx, demodata.EmpXiaoming, from, from.AddDate(0, 0, 7))
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, m := range ms {
				if m.Source == domain.MeetingSourceSeed {
					n++
				}
			}
			return n
		}

		day1 := h.clock.Now()
		if got := lastQuarter(day1); len(got) != 2 {
			t.Fatalf("last-quarter quotes on %s = %d, want 2", day1.Format(time.DateOnly), len(got))
		}
		if refreshed, err := h.app.RefreshDemoData(ctx); err != nil || refreshed {
			t.Fatalf("refresh on the seeding day = %v, %v; want no-op", refreshed, err)
		}
		booked, created, err := h.app.Calendar.CreateMeeting(ctx, domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: "agent meeting", Source: domain.MeetingSourceAgent,
			Start: time.Date(2027, 1, 6, 14, 0, 0, 0, h.loc), End: time.Date(2027, 1, 6, 15, 0, 0, 0, h.loc),
			IdempotencyKey: "e2e-demo-refresh",
		})
		if err != nil || !created {
			t.Fatalf("create agent meeting: %v (created %v)", err, created)
		}

		// Twelve days later, in a new quarter, without a restart.
		h.clock.Set(time.Date(2027, 1, 5, 10, 0, 0, 0, h.loc))
		day2 := h.clock.Now()
		if n := seedMeetingsNextWeek(day2); n != 0 {
			t.Fatalf("stale seed already has %d meetings next week; the scenario proves nothing", n)
		}
		refreshed, err := h.app.RefreshDemoData(ctx)
		if err != nil || !refreshed {
			t.Fatalf("refresh on a new day = %v, %v; want a re-seed", refreshed, err)
		}
		got := lastQuarter(day2)
		if len(got) != 2 {
			t.Fatalf("last-quarter (2026 Q4) quotes after the refresh = %d, want 2", len(got))
		}
		for _, q := range got {
			if q.QuoteDate.Before(demodata.LastQuarterStart(day2)) {
				t.Errorf("quote %s dated %s is not in 2026 Q4", q.ID, q.QuoteDate)
			}
		}
		if n := seedMeetingsNextWeek(day2); n == 0 {
			t.Fatal("no seed meetings next week after the refresh")
		}
		ms, err := h.app.Calendar.ListMeetings(ctx, demodata.EmpXiaoming, booked.Start, booked.End)
		if err != nil {
			t.Fatal(err)
		}
		kept := false
		for _, m := range ms {
			kept = kept || m.ID == booked.ID
		}
		if !kept {
			t.Fatal("the refresh removed a meeting an agent had booked")
		}
		if refreshed, err := h.app.RefreshDemoData(ctx); err != nil || refreshed {
			t.Fatalf("second refresh on the same day = %v, %v; want no-op", refreshed, err)
		}
	})
}

// ---- voice with a transcriber -------------------------------------------------------

// TestVoiceAudioIsTranscribedAndDispatched sends recorded audio (not
// pre-transcribed text) through the mock channel's speech-to-text path.
func TestVoiceAudioIsTranscribedAndDispatched(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		h := newHarness(t, backend, withLLM(mockllm.NewBrain(mockllm.WithTranscript(demoRequest))))
		audio := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 64))
		h.webhook(map[string]any{"user_id": boss, "type": "voice", "audio_base64": audio})
		ack := h.wait(boss, 0, "the dispatch acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		if task := h.task(card.Message.Card.TaskID); task.OriginalRequest != demoRequest {
			t.Fatalf("original request = %q, want the transcript", task.OriginalRequest)
		}
	})
}
