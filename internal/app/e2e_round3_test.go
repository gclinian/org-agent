package app_test

// End-to-end scenarios for the third review round: an inbound event is
// handled once even when its handling is slow and another replica
// reconciles; clarifications with the offline mock end in one task; a
// manager's dispatch inside the feedback window; one closing report from
// competing workers; text with a NUL character; and a slot taken at
// approval is not presented as the assignee's feedback. Like the other
// scenarios they run on the memory backend and on PostgreSQL. Where a
// scenario needs a second replica, PostgreSQL gets a real second App on the
// same database and the memory backend (which replicas cannot share) uses
// competing workers inside one App.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/app"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/internal/service"
)

// replica starts a second App on h's PostgreSQL database, sharing h's clock.
// Of opts it honours withLLM and the wrap options.
func (h *harness) replica(opts ...harnessOption) *harness {
	t := h.t
	t.Helper()
	var o harnessOptions
	for _, opt := range opts {
		opt(&o)
	}
	if h.dbURL == "" {
		t.Fatal("replicas need the PostgreSQL backend")
	}
	env := map[string]string{
		"APP_ENV": config.EnvDevelopment, "APP_TIMEZONE": "Asia/Taipei",
		"STORAGE_DRIVER": config.StoragePostgres, "LLM_PROVIDER": config.LLMMock,
		"MOCK_CHANNEL_ENABLED": "true", "RECONCILE_INTERVAL": "1h", "DATABASE_URL": h.dbURL,
	}
	cfg, err := config.LoadFrom(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	out := io.Discard
	if os.Getenv("E2E_LOG") != "" {
		out = os.Stderr
	}
	logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})).With("replica", "B")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a, err := app.New(ctx, app.Options{
		Config: cfg, Logger: logger, Clock: h.clock, LLM: o.llm,
		WrapBus: o.wrapBus, WrapChannel: o.wrapChannel, WrapInbox: o.wrapInbox,
	})
	if err != nil {
		t.Fatalf("app.New (replica): %v", err)
	}
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(func() {
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := a.Shutdown(ctx); err != nil {
			t.Errorf("replica shutdown: %v", err)
		}
	})
	return &harness{t: t, app: a, server: srv, mock: a.MockChannel, url: srv.URL, loc: h.loc, now: h.now, clock: h.clock, dbURL: h.dbURL}
}

// textsTo returns the text messages user received from any of hs (each
// distinct App counted once).
func textsTo(user string, hs ...*harness) []string {
	var out []string
	seen := map[*app.App]bool{}
	for _, h := range hs {
		if seen[h.app] {
			continue
		}
		seen[h.app] = true
		for _, m := range h.mock.Messages(user) {
			if m.Message.Kind == domain.MessageText {
				out = append(out, m.Text)
			}
		}
	}
	return out
}

// gateLLM blocks the first chat call until release is closed.
type gateLLM struct {
	ports.LLMProvider
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gateLLM) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.entered)
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.LLMProvider.Chat(ctx, req)
}

// ---- a slow supervisor turn is handled once ----------------------------------

// TestSlowSupervisorTurnIsNotHandledTwice: the boss's message is still being
// planned (a slow model) on replica A for almost as long as a turn may take
// when replica B's reconciler runs. B must not hand the event out again, and
// once A answers, later passes find it processed: one acknowledgement, one
// task.
func TestSlowSupervisorTurnIsNotHandledTwice(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		gate := &gateLLM{LLMProvider: mockllm.NewBrain(), entered: make(chan struct{}), release: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gate.release) }) }
		inbox := newInboxLog()
		a := newHarness(t, backend, withLLM(gate), inbox.wrap("A"))
		t.Cleanup(release) // runs before the harness shuts down
		b := a
		if backend == config.StoragePostgres {
			b = a.replica(inbox.wrap("B"))
			inbox.waitClaims(t, "B", 1)
		}
		inbox.waitClaims(t, "A", 1)

		a.webhook(map[string]any{"event_id": "evt-slow-1", "user_id": boss, "type": "text", "text": demoRequest})
		select {
		case <-gate.entered:
		case <-time.After(stepTimeout):
			t.Fatal("planning never started")
		}
		// Just before the orchestrator would cut the turn off (it does so 30s
		// before the incoming grace ends).
		a.clock.Advance(service.DefaultIncomingGrace - 31*time.Second)
		if n, err := b.app.Orchestrator.Reconcile(ctx); err != nil || n != 0 {
			t.Fatalf("replica B's reconcile during the slow turn = %d, %v; want nothing handed out", n, err)
		}
		release()
		ack := a.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := a.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		// Move the clock only once the turn's bookkeeping has landed.
		inbox.waitProcessed(t, "evt-slow-1")
		a.waitEvents(card.Message.Card.TaskID, domain.TaskEventCardSent, 1)

		a.clock.Advance(service.DefaultIncomingGrace + time.Second)
		for _, h := range []*harness{a, b} {
			if n, err := h.app.Orchestrator.Reconcile(ctx); err != nil || n != 0 {
				t.Fatalf("reconcile after the turn = %d, %v; want nothing handed out", n, err)
			}
		}
		if texts := textsTo(boss, a, b); len(texts) != 1 {
			t.Fatalf("boss got %d replies, want 1: %q", len(texts), texts)
		}
		if tasks := a.bossTasks(); len(tasks) != 1 {
			t.Fatalf("tasks = %d, want 1", len(tasks))
		}
	})
}

// ---- queued copies of one event -----------------------------------------------

// inboxLog records, across every App of a scenario, what the orchestrators
// did with the event inbox: which events were marked processed, how each
// queued copy fared in StartProcessing, and how many reconcile passes
// claimed stale events. The scenarios wait on it instead of sleeping, so a
// fake clock is only moved once the bookkeeping it races with has landed.
type inboxLog struct {
	mu        sync.Mutex
	processed map[string]bool
	starts    map[string]bool // "<event id>#<delivery>" -> proceed
	claims    map[string]int  // per App
	recorded  []string        // texts of the events Record stored first, in order
}

func newInboxLog() *inboxLog {
	return &inboxLog{processed: map[string]bool{}, starts: map[string]bool{}, claims: map[string]int{}}
}

// wrap returns the WrapInbox hook for the App called name.
func (l *inboxLog) wrap(name string) harnessOption {
	return withWrapInbox(func(inner ports.EventInbox) ports.EventInbox {
		return &loggedInbox{EventInbox: inner, log: l, name: name}
	})
}

// waitFor polls cond (under the log's lock) until it holds.
func (l *inboxLog) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(stepTimeout)
	for {
		l.mu.Lock()
		ok := cond()
		l.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (l *inboxLog) waitProcessed(t *testing.T, eventID string) {
	t.Helper()
	l.waitFor(t, "event "+eventID+" to be marked processed", func() bool { return l.processed[eventID] })
}

// waitClaims waits until the App called name ran n reconcile passes over
// the inbox (every App runs one as it starts).
func (l *inboxLog) waitClaims(t *testing.T, name string, n int) {
	t.Helper()
	l.waitFor(t, fmt.Sprintf("%d reconcile passes on %s", n, name), func() bool { return l.claims[name] >= n })
}

// waitStart waits until copy delivery of eventID went through
// StartProcessing and returns whether it was allowed to proceed.
func (l *inboxLog) waitStart(t *testing.T, eventID string, delivery int) bool {
	t.Helper()
	key := fmt.Sprintf("%s#%d", eventID, delivery)
	var proceed bool
	l.waitFor(t, "copy "+key+" to reach a worker", func() bool {
		var seen bool
		proceed, seen = l.starts[key]
		return seen
	})
	return proceed
}

type loggedInbox struct {
	ports.EventInbox
	log  *inboxLog
	name string
}

func (i *loggedInbox) Record(ctx context.Context, ev domain.IncomingEvent, now time.Time) (bool, error) {
	first, err := i.EventInbox.Record(ctx, ev, now)
	if err == nil && first {
		i.log.mu.Lock()
		i.log.recorded = append(i.log.recorded, ev.Text)
		i.log.mu.Unlock()
	}
	return first, err
}

func (i *loggedInbox) MarkProcessed(ctx context.Context, ch domain.ChannelType, id string, now time.Time) error {
	err := i.EventInbox.MarkProcessed(ctx, ch, id, now)
	if err == nil {
		i.log.mu.Lock()
		i.log.processed[id] = true
		i.log.mu.Unlock()
	}
	return err
}

func (i *loggedInbox) StartProcessing(ctx context.Context, ch domain.ChannelType, id string, delivery int, now time.Time, busyFor time.Duration) (bool, error) {
	proceed, err := i.EventInbox.StartProcessing(ctx, ch, id, delivery, now, busyFor)
	if err == nil {
		i.log.mu.Lock()
		i.log.starts[fmt.Sprintf("%s#%d", id, delivery)] = proceed
		i.log.mu.Unlock()
	}
	return proceed, err
}

func (i *loggedInbox) ClaimStale(ctx context.Context, now time.Time, staleAfter time.Duration, limit int) ([]ports.InboxEntry, error) {
	entries, err := i.EventInbox.ClaimStale(ctx, now, staleAfter, limit)
	i.log.mu.Lock()
	i.log.claims[i.name]++
	i.log.mu.Unlock()
	return entries, err
}

// heldCopy is one queued copy of an inbound event kept back by holdingBus.
type heldCopy struct {
	key     string
	payload []byte
}

// holdingBus keeps messages published on TopicIncomingEvent instead of
// queuing them, like copies waiting in a backlogged lane, until release
// queues them. It holds the first limit copies, or every copy when limit is
// negative; other topics pass through.
type holdingBus struct {
	ports.EventBus
	limit int
	mu    sync.Mutex
	held  []heldCopy
}

func (b *holdingBus) wrap() harnessOption {
	return withWrapBus(func(inner ports.EventBus) ports.EventBus {
		b.EventBus = inner
		return b
	})
}

func (b *holdingBus) Publish(ctx context.Context, topic, key string, payload []byte) error {
	b.mu.Lock()
	if topic == ports.TopicIncomingEvent && (b.limit < 0 || len(b.held) < b.limit) {
		b.held = append(b.held, heldCopy{key: key, payload: payload})
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	return b.EventBus.Publish(ctx, topic, key, payload)
}

// release queues the held copy numbered delivery under key, or under its
// own key when key is empty, and reports whether this bus held it.
func (b *holdingBus) release(ctx context.Context, delivery int, key string) (bool, error) {
	b.mu.Lock()
	var found *heldCopy
	for i, c := range b.held {
		var p ports.IncomingEventPayload
		if err := json.Unmarshal(c.payload, &p); err == nil && p.Delivery == delivery {
			found = &b.held[i]
			b.held = append(b.held[:i:i], b.held[i+1:]...)
			break
		}
	}
	b.mu.Unlock()
	if found == nil {
		return false, nil
	}
	return true, b.EventBus.Publish(ctx, ports.TopicIncomingEvent, cmp.Or(key, found.key), found.payload)
}

// releaseCopy releases copy delivery from whichever of buses holds it.
func releaseCopy(t *testing.T, delivery int, key string, buses ...*holdingBus) {
	t.Helper()
	for _, b := range buses {
		ok, err := b.release(context.Background(), delivery, key)
		if err != nil {
			t.Fatalf("release copy %d: %v", delivery, err)
		}
		if ok {
			return
		}
	}
	t.Fatalf("no bus holds copy %d", delivery)
}

// otherLaneKey returns a bus key that the in-process bus (FNV-1a of the key
// modulo its lanes) puts in another lane than key, so a copy queued under it
// runs while key's lane is busy.
func otherLaneKey(key string, lanes uint32) string {
	lane := func(k string) uint32 {
		h := fnv.New32a()
		h.Write([]byte(k))
		return h.Sum32() % lanes
	}
	for i := 0; ; i++ {
		if k := fmt.Sprintf("%s#%d", key, i); lane(k) != lane(key) {
			return k
		}
	}
}

// TestCopyWhileAnotherIsHandlingIsDropped: the copy queued when the boss's
// message was accepted waits on replica A past the grace; replica B's
// reconciler hands the event out again and B is planning it (a slow model)
// when A's copy finally comes up. Another copy is busy with the event, so
// A's copy is dropped: one supervisor turn, one acknowledgement, one task.
func TestCopyWhileAnotherIsHandlingIsDropped(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		const eventID = "evt-busy-1"
		gate := &gateLLM{LLMProvider: mockllm.NewBrain(), entered: make(chan struct{}), release: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gate.release) }) }
		hold := &holdingBus{limit: 1}
		inbox := newInboxLog()
		var a, b *harness
		// The original copy's key: on one App it must run in another lane
		// than the copy B handles (8 lanes: BUS_WORKERS default), as it would
		// on another replica.
		key := otherLaneKey("mock:"+boss, 8)
		if backend == config.StoragePostgres {
			a = newHarness(t, backend, hold.wrap(), inbox.wrap("A"))
			b = a.replica(withLLM(gate), inbox.wrap("B"))
			inbox.waitClaims(t, "B", 1)
			key = ""
		} else {
			a = newHarness(t, backend, hold.wrap(), inbox.wrap("A"), withLLM(gate))
			b = a
		}
		t.Cleanup(release) // runs before the harnesses shut down
		// The reconcile pass every App runs as it starts must be over, so
		// only the explicit pass below hands the event out again.
		inbox.waitClaims(t, "A", 1)

		a.webhook(map[string]any{"event_id": eventID, "user_id": boss, "type": "text", "text": demoRequest})
		a.clock.Advance(service.DefaultIncomingGrace + time.Second)
		if n, err := b.app.Orchestrator.Reconcile(ctx); err != nil || n != 1 {
			t.Fatalf("replica B's reconcile = %d, %v; want the event handed out again", n, err)
		}
		select {
		case <-gate.entered:
		case <-time.After(stepTimeout):
			t.Fatal("replica B never started planning")
		}
		if !inbox.waitStart(t, eventID, 2) {
			t.Fatal("copy 2 was refused although nobody was handling the event")
		}
		// B is planning copy 2; A's original copy comes up now.
		releaseCopy(t, 1, key, hold)
		if inbox.waitStart(t, eventID, 1) {
			t.Fatal("copy 1 started while copy 2 was handling the event")
		}
		if texts := textsTo(boss, a, b); len(texts) != 0 {
			t.Fatalf("the event was answered while B was planning: %q", texts)
		}
		if tasks := a.bossTasks(); len(tasks) != 0 {
			t.Fatalf("the dropped copy created %d tasks", len(tasks))
		}

		release()
		ack := b.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := b.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		inbox.waitProcessed(t, eventID)
		b.waitEvents(card.Message.Card.TaskID, domain.TaskEventCardSent, 1)

		a.clock.Advance(service.DefaultIncomingGrace + time.Second)
		for _, h := range []*harness{a, b} {
			if n, err := h.app.Orchestrator.Reconcile(ctx); err != nil || n != 0 {
				t.Fatalf("reconcile after the turn = %d, %v; want nothing handed out", n, err)
			}
		}
		if texts := textsTo(boss, a, b); len(texts) != 1 {
			t.Fatalf("boss got %d replies, want 1: %q", len(texts), texts)
		}
		if tasks := a.bossTasks(); len(tasks) != 1 {
			t.Fatalf("tasks = %d, want 1", len(tasks))
		}
	})
}

// TestCopyThatWaitedPastTheGraceIsHandled: every copy of the boss's message
// waits in a backlog. The original copy waits through two grace periods
// while the reconcilers (one per replica on PostgreSQL) hand out copies 2
// and 3, which wait too. No copy has started, so the original is handled
// when it finally comes up, and the later copies find the event processed:
// one acknowledgement, one task, and the event is never abandoned.
func TestCopyThatWaitedPastTheGraceIsHandled(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		const eventID = "evt-backlog-1"
		holdA, holdB := &holdingBus{limit: -1}, &holdingBus{limit: -1}
		inbox := newInboxLog()
		a := newHarness(t, backend, holdA.wrap(), inbox.wrap("A"))
		b := a
		if backend == config.StoragePostgres {
			b = a.replica(holdB.wrap(), inbox.wrap("B"))
			inbox.waitClaims(t, "B", 1)
		}
		inbox.waitClaims(t, "A", 1)

		a.webhook(map[string]any{"event_id": eventID, "user_id": boss, "type": "text", "text": demoRequest})
		for i, h := range []*harness{b, a} {
			a.clock.Advance(service.DefaultIncomingGrace + time.Second)
			if n, err := h.app.Orchestrator.Reconcile(ctx); err != nil || n != 1 {
				t.Fatalf("reconcile pass %d = %d, %v; want the event handed out again", i+1, n, err)
			}
		}

		// The original copy comes up first, two grace periods late.
		releaseCopy(t, 1, "", holdA, holdB)
		if !inbox.waitStart(t, eventID, 1) {
			t.Fatal("the original copy was refused although no other copy had started")
		}
		ack := a.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := a.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		inbox.waitProcessed(t, eventID)
		a.waitEvents(card.Message.Card.TaskID, domain.TaskEventCardSent, 1)

		// The copies the reconcilers handed out come up after it.
		for _, delivery := range []int{2, 3} {
			releaseCopy(t, delivery, "", holdA, holdB)
			if inbox.waitStart(t, eventID, delivery) {
				t.Fatalf("copy %d started on a processed event", delivery)
			}
		}
		a.clock.Advance(service.DefaultIncomingGrace + time.Second)
		for _, h := range []*harness{a, b} {
			if n, err := h.app.Orchestrator.Reconcile(ctx); err != nil || n != 0 {
				t.Fatalf("reconcile after the turn = %d, %v; want nothing handed out", n, err)
			}
		}
		if texts := textsTo(boss, a, b); len(texts) != 1 {
			t.Fatalf("boss got %d replies, want 1: %q", len(texts), texts)
		}
		if tasks := a.bossTasks(); len(tasks) != 1 {
			t.Fatalf("tasks = %d, want 1", len(tasks))
		}
	})
}

// ---- clarifications end in one task ------------------------------------------

// TestClarificationsEndInOneTask: the offline mock asks who should do it
// when nobody is named, and what to do when only a name is sent; the answer
// creates exactly one task carrying the instructions.
func TestClarificationsEndInOneTask(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		// Nobody on the team is named: the agent asks who.
		h.say(boss, "幫我叫阿德查一下大安科技上季的報價")
		question := h.wait(boss, 0, "the who-question", isKind(domain.MessageText))
		if !strings.Contains(question.Text, "請問要交給哪一位？") {
			t.Fatalf("reply = %q, want a question asking who", question.Text)
		}
		h.say(boss, "小明")
		ack := h.wait(boss, question.Seq, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		task := h.task(card.Message.Card.TaskID)
		if !strings.Contains(task.Instructions, "大安科技上季的報價") || task.Instructions == "小明" {
			t.Fatalf("instructions = %q, want the original request", task.Instructions)
		}
		if got := h.bossTasks(); len(got) != 1 {
			t.Fatalf("tasks after the who-question = %d, want 1", len(got))
		}

		// Only a name: the agent asks what to do; the answer is the work.
		h.say(boss, "小華")
		what := h.wait(boss, ack.Seq, "the what-question", isKind(domain.MessageText))
		if !strings.Contains(what.Text, "請問要交給陳小華處理什麼事？") {
			t.Fatalf("reply = %q, want a question asking what 陳小華 should do", what.Text)
		}
		quiet()
		if got := h.bossTasks(); len(got) != 1 {
			t.Fatalf("a bare name dispatched a task: %d tasks", len(got))
		}
		const work = "查一下宏遠電子上季的報價"
		h.say(boss, work)
		ack2 := h.wait(boss, what.Seq, "the second acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack2.Text, "已交辦給陳小華的助理處理") {
			t.Fatalf("acknowledgement = %q", ack2.Text)
		}
		card2 := h.wait(demodata.MockXiaohua, 0, "陳小華's approval card", isCardRevision(1))
		if task := h.task(card2.Message.Card.TaskID); task.Instructions != work || task.AssigneeID != demodata.EmpXiaohua {
			t.Fatalf("task: assignee %s instructions %q, want 陳小華 with %q", task.AssigneeID, task.Instructions, work)
		}
		quiet()
		if got := h.bossTasks(); len(got) != 2 {
			t.Fatalf("tasks = %d, want 2 (one per clarified request)", len(got))
		}
	})
}

// ---- a manager dispatches inside the feedback window ----------------------------

// TestManagerDispatchInsideFeedbackWindow: 張美玲 is an assignee and a
// manager. She rejects her card and, before typing feedback, tells 阿傑 to do
// something. That is a new task for 阿傑, not feedback on her own task, which
// keeps waiting for her feedback.
func TestManagerDispatchInsideFeedbackWindow(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, "請美玲整理一下聯合精密上季的報價")
		first := h.wait(demodata.MockMeiling, 0, "張美玲's approval card", isCardRevision(1))
		ownTask := first.Message.Card.TaskID
		h.waitEvents(ownTask, domain.TaskEventCardSent, 1)
		h.click(demodata.MockMeiling, mustAction(t, first.Message.Card, domain.ActionReject))
		prompt := h.wait(demodata.MockMeiling, first.Seq, "the feedback prompt", isKind(domain.MessageText))
		h.waitStatus(ownTask, domain.StatusRevisionRequested)

		h.say(demodata.MockMeiling, "請阿傑查一下宏遠電子上季的報價")
		ack := h.wait(demodata.MockMeiling, prompt.Seq, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給李志傑") {
			t.Fatalf("reply = %q, want a dispatch to 李志傑", ack.Text)
		}
		card := h.wait(demodata.MockAjie, 0, "李志傑's approval card", isCardRevision(1))
		if task := h.task(card.Message.Card.TaskID); task.AssignerID != demodata.EmpMeiling || task.AssigneeID != demodata.EmpAjie {
			t.Fatalf("new task: assigner %s assignee %s", task.AssignerID, task.AssigneeID)
		}
		quiet()
		own := h.task(ownTask)
		if own.Status != domain.StatusRevisionRequested || len(own.Feedback) != 0 || own.Revision != 1 {
			t.Fatalf("her own task: %s revision %d feedback %+v; want it still waiting for feedback", own.Status, own.Revision, own.Feedback)
		}
		if got := countKind(h.mock.Messages(demodata.MockMeiling), domain.MessageApprovalCard); got != 1 {
			t.Fatalf("張美玲 got %d cards, want 1 (no redraft)", got)
		}
	})
}

// ---- one closing report from competing workers ----------------------------------

// reportGate holds the first closing report send until released; later
// report sends go straight through.
type reportGate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

type gatedReports struct {
	ports.ChannelAdapter
	gate *reportGate
}

func (g gatedReports) SendMessage(ctx context.Context, to string, msg domain.OutboundMessage) error {
	if msg.Kind == domain.MessageTaskReport {
		first := false
		g.gate.once.Do(func() { first = true })
		if first {
			close(g.gate.entered)
			<-g.gate.release
		}
	}
	return g.ChannelAdapter.SendMessage(ctx, to, msg)
}

// TestCompetingClosersSendOneReport: while one worker is sending a task's
// closing report, other workers (another replica's reconciler on
// PostgreSQL, more workers of the same process on memory) advance the same
// task. They leave the closure to the first worker: the boss gets one
// report and the audit log one task.notified.
func TestCompetingClosersSendOneReport(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		ctx := context.Background()
		gate := &reportGate{entered: make(chan struct{}), release: make(chan struct{})}
		wrap := func(a ports.ChannelAdapter) ports.ChannelAdapter { return gatedReports{a, gate} }
		a := newHarness(t, backend, withWrapChannel(wrap))
		closers := []*harness{a}
		if backend == config.StoragePostgres {
			closers = append(closers, a.replica(withWrapChannel(wrap)))
		}

		a.say(boss, demoRequest)
		card := a.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		taskID := card.Message.Card.TaskID
		a.click(xiaoming, mustAction(t, card.Message.Card, domain.ActionApprove))
		select {
		case <-gate.entered:
		case <-time.After(stepTimeout):
			t.Fatalf("the closing report was never sent\n%s", a.dump())
		}

		var wg sync.WaitGroup
		for _, h := range closers {
			for range 2 {
				wg.Go(func() {
					if err := h.app.Orchestrator.AdvanceTask(ctx, taskID); err != nil {
						t.Errorf("competing AdvanceTask: %v", err)
					}
				})
			}
		}
		wg.Wait()
		close(gate.release)

		a.waitTask(taskID, "marked notified", func(t *domain.Task) bool { return t.ClosureNotifiedAt != nil })
		quiet()
		reports := 0
		for _, h := range closers {
			reports += countKind(h.mock.Messages(boss), domain.MessageTaskReport)
		}
		if reports != 1 {
			t.Fatalf("boss got %d reports, want 1", reports)
		}
		events, err := a.app.Tasks.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if n := countEvents(events, domain.TaskEventNotified); n != 1 {
			t.Fatalf("task.notified recorded %d times, want 1", n)
		}
	})
}

func countEvents(events []domain.TaskEvent, typ string) int {
	n := 0
	for _, e := range events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// ---- text with a NUL character ------------------------------------------------

// TestWebhookTextWithNULIsAccepted: a NUL character (which PostgreSQL text
// cannot store) in the text and the event ID does not fail the webhook;
// the message is handled, stored without it, and a redelivery is still
// recognised.
func TestWebhookTextWithNULIsAccepted(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		event := map[string]any{
			"event_id": "evt-nul\x00-1", "user_id": boss, "type": "text",
			"text": "幫我叫小明查一下\x00大安科技上季的報價",
		}
		h.webhook(event)
		ack := h.wait(boss, 0, "the acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		card := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		task := h.task(card.Message.Card.TaskID)
		for _, s := range []string{task.Title, task.Instructions, task.OriginalRequest} {
			if strings.ContainsRune(s, 0) {
				t.Fatalf("stored text keeps the NUL: %q", s)
			}
		}
		if task.OriginalRequest != "幫我叫小明查一下大安科技上季的報價" {
			t.Errorf("original request = %q", task.OriginalRequest)
		}

		h.webhook(event) // platform redelivery
		quiet()
		if got := len(h.bossTasks()); got != 1 {
			t.Fatalf("tasks = %d, want 1", got)
		}
		if got := countKind(h.mock.Messages(boss), domain.MessageText); got != 1 {
			t.Fatalf("boss got %d replies, want 1", got)
		}
	})
}

// ---- a taken slot is a system notice, not feedback -------------------------------

// TestTakenSlotRedraftIsNotPresentedAsFeedback: approval finds the meeting
// slot taken; the new card says the system found the problem, and nothing
// on it attributes the change to the assignee.
func TestTakenSlotRedraftIsNotPresentedAsFeedback(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.say(boss, "幫我叫小明約下週三下午跟大安科技開檢討會。")
		first := h.wait(xiaoming, 0, "the first task's card", isCardRevision(1))
		h.say(boss, "幫我叫小明約下週三下午跟宏遠電子開會。")
		second := h.wait(xiaoming, first.Seq, "the second task's card", isCardRevision(1))
		cardB := second.Message.Card

		h.click(xiaoming, mustAction(t, first.Message.Card, domain.ActionApprove))
		h.waitStatus(first.Message.Card.TaskID, domain.StatusCompleted)
		h.click(xiaoming, mustAction(t, cardB, domain.ActionApprove))
		redrafted := h.wait(xiaoming, second.Seq, "the redrafted card", func(r mock.Record) bool {
			return isCardRevision(2)(r) && r.Message.Card.TaskID == cardB.TaskID
		})
		card := redrafted.Message.Card

		if !card.RevisionNoteFromSystem || card.RevisionNote == "" {
			t.Errorf("revision note = %q (from system %v), want it marked as a system notice", card.RevisionNote, card.RevisionNoteFromSystem)
		}
		if text := card.PlainText(); !strings.Contains(text, "系統通知：") || strings.Contains(text, "依回饋修改") {
			t.Errorf("card text presents the system notice as feedback:\n%s", text)
		}
		for _, field := range []struct{ name, text string }{{"summary", card.Summary}, {"notes", card.Notes}} {
			for _, bad := range []string{"已依回饋", "reviewer_feedback", "system_notice", "submit_draft"} {
				if strings.Contains(field.text, bad) {
					t.Errorf("card %s presents the notice as feedback or leaks the prompt (%q): %q", field.name, bad, field.text)
				}
			}
		}
		if !strings.Contains(card.Notes, "無法建立") {
			t.Errorf("card notes = %q, want the reason the original meeting could not be created", card.Notes)
		}
		task := h.task(cardB.TaskID)
		if len(task.Feedback) != 1 || !task.Feedback[0].FromSystem() {
			t.Fatalf("feedback = %+v, want one entry from the system", task.Feedback)
		}
		if strings.Contains(task.Feedback[0].Text, "（系統通知，非承辦人意見）") {
			t.Errorf("feedback text still carries the old preamble: %q", task.Feedback[0].Text)
		}
	})
}
