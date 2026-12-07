package app_test

// End-to-end integration tests.
//
// Everything is real — HTTP routing, the channel registry, the orchestrator,
// both agents, the tool registry, the event bus and the storage layer —
// except the two things that need the outside world: the chat platform (the
// mock channel) and the model (the offline rule-based mock LLM).
//
// Each scenario runs on the in-memory backend, and again on PostgreSQL when
// TEST_DATABASE_URL is set (see `make test-integration`).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gclinian/org-agent/internal/adapters/channel/line"
	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/memory"
	"github.com/gclinian/org-agent/internal/app"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const (
	demoRequest  = "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。"
	demoFeedback = "改成下週四早上"

	boss     = demodata.MockBoss
	xiaoming = demodata.MockXiaoming

	stepTimeout = 20 * time.Second
)

// testClock is a clock the scenarios can move forward.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// harness is one fully wired application behind a real HTTP server.
type harness struct {
	t      *testing.T
	app    *app.App
	server *httptest.Server
	mock   *mock.Adapter
	url    string
	loc    *time.Location
	now    time.Time
	clock  *testClock
	dbURL  string // empty with the memory backend
}

// harnessOptions adjust one harness.
type harnessOptions struct {
	// start is the clock's starting time (default Tuesday 2026-12-08 10:00).
	start func(loc *time.Location) time.Time
	// llm replaces the default offline mock LLM.
	llm         ports.LLMProvider
	wrapBus     func(ports.EventBus) ports.EventBus
	wrapChannel func(ports.ChannelAdapter) ports.ChannelAdapter
	wrapInbox   func(ports.EventInbox) ports.EventInbox
	// env adds to (or overrides) the harness's environment.
	env           map[string]string
	configureLINE func(*line.Config)
}

type harnessOption func(*harnessOptions)

func withStart(start func(loc *time.Location) time.Time) harnessOption {
	return func(o *harnessOptions) { o.start = start }
}

func withLLM(m ports.LLMProvider) harnessOption {
	return func(o *harnessOptions) { o.llm = m }
}

func withWrapBus(w func(ports.EventBus) ports.EventBus) harnessOption {
	return func(o *harnessOptions) { o.wrapBus = w }
}

func withWrapChannel(w func(ports.ChannelAdapter) ports.ChannelAdapter) harnessOption {
	return func(o *harnessOptions) { o.wrapChannel = w }
}

func withEnv(env map[string]string) harnessOption {
	return func(o *harnessOptions) { o.env = env }
}

func withLINE(configure func(*line.Config)) harnessOption {
	return func(o *harnessOptions) { o.configureLINE = configure }
}

func withWrapInbox(w func(ports.EventInbox) ports.EventInbox) harnessOption {
	return func(o *harnessOptions) { o.wrapInbox = w }
}

// backends lists the storage backends to run a scenario on.
func backends() []string { return []string{config.StorageMemory, config.StoragePostgres} }

// forEachBackend runs scenario once per backend on a default harness.
func forEachBackend(t *testing.T, scenario func(t *testing.T, h *harness)) {
	t.Helper()
	onEachBackend(t, func(t *testing.T, backend string) { scenario(t, newHarness(t, backend)) })
}

// onEachBackend runs scenario once per backend, in parallel subtests; the
// scenario builds its own harness (to install hooks with per-run state).
func onEachBackend(t *testing.T, scenario func(t *testing.T, backend string)) {
	t.Helper()
	for _, backend := range backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			scenario(t, backend)
		})
	}
}

func newHarness(t *testing.T, backend string, opts ...harnessOption) *harness {
	t.Helper()
	var o harnessOptions
	for _, opt := range opts {
		opt(&o)
	}
	env := map[string]string{
		"APP_ENV":              config.EnvDevelopment,
		"APP_TIMEZONE":         "Asia/Taipei",
		"STORAGE_DRIVER":       backend,
		"LLM_PROVIDER":         config.LLMMock,
		"MOCK_CHANNEL_ENABLED": "true",
		// The scenarios drive the flow themselves; keep the reconciler quiet.
		"RECONCILE_INTERVAL": "1h",
	}
	if backend == config.StoragePostgres {
		env["DATABASE_URL"] = isolatedSchemaURL(t)
	}
	maps.Copy(env, o.env)
	cfg, err := config.LoadFrom(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatalf("config: %v", err)
	}

	// Tuesday 2026-12-08 10:00 in Taipei: "下週三" is 12/16, "下週四" is 12/17
	// and "上季" is 2026 Q3.
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, cfg.Location)
	if o.start != nil {
		now = o.start(cfg.Location)
	}
	clock := &testClock{now: now}

	logOut := io.Discard
	if os.Getenv("E2E_LOG") != "" {
		logOut = os.Stderr
	}
	logger := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a, err := app.New(ctx, app.Options{
		Config: cfg, Logger: logger, Clock: clock, LLM: o.llm,
		WrapBus: o.wrapBus, WrapChannel: o.wrapChannel, WrapInbox: o.wrapInbox,
		ConfigureLINE: o.configureLINE,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	if err := a.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(func() {
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := a.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	if a.MockChannel == nil {
		t.Fatal("mock channel is not enabled")
	}
	return &harness{t: t, app: a, server: srv, mock: a.MockChannel, url: srv.URL, loc: cfg.Location, now: now, clock: clock, dbURL: env["DATABASE_URL"]}
}

// addEmployee adds e to the organisation and, when mockID is not empty,
// binds that mock-channel account to it. The storage ports have no write
// access to the directory, so this goes to the backend itself.
func (h *harness) addEmployee(e domain.Employee, mockID string) {
	h.t.Helper()
	ctx := context.Background()
	if h.dbURL == "" {
		repo, ok := h.app.Employees.(*memory.EmployeeRepository)
		if !ok {
			h.t.Fatalf("employees are a %T, not the memory repository", h.app.Employees)
		}
		if err := repo.Upsert(e); err != nil {
			h.t.Fatalf("add employee: %v", err)
		}
	} else {
		conn, err := pgx.Connect(ctx, h.dbURL)
		if err != nil {
			h.t.Fatalf("connect: %v", err)
		}
		defer conn.Close(ctx)
		_, err = conn.Exec(ctx, `INSERT INTO employees (id, name, aliases, role, title, department, manager_id, active)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			e.ID, e.Name, e.Aliases, string(e.Role), e.Title, e.Department, e.ManagerID, e.Active)
		if err != nil {
			h.t.Fatalf("add employee: %v", err)
		}
	}
	if mockID == "" {
		return
	}
	err := h.app.Employees.BindIdentity(ctx, domain.Identity{EmployeeID: e.ID, Channel: domain.ChannelMock, ExternalUserID: mockID})
	if err != nil {
		h.t.Fatalf("bind %s: %v", mockID, err)
	}
}

// isolatedSchemaURL creates a private schema in the test database and
// returns a connection URL whose search_path points at it.
func isolatedSchemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping the PostgreSQL run (use `make test-integration`)")
	}
	schema := "e2e_" + strings.ReplaceAll(domain.NewID(), "-", "")[:20]

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			t.Logf("cleanup: connect: %v", err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`); err != nil {
			t.Logf("cleanup: drop schema: %v", err)
		}
	})

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// ---- driving the system through HTTP ----------------------------------------

func (h *harness) post(path string, body any) (int, string) {
	h.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		h.t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(h.url+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		h.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func (h *harness) webhook(event map[string]any) {
	h.t.Helper()
	if code, body := h.post("/webhooks/mock", event); code != http.StatusOK {
		h.t.Fatalf("POST /webhooks/mock = %d %s (event %v)", code, body, event)
	}
}

func (h *harness) say(user, text string) {
	h.t.Helper()
	h.webhook(map[string]any{"user_id": user, "type": "text", "text": text})
}

func (h *harness) click(user string, action domain.CardAction) {
	h.t.Helper()
	h.webhook(map[string]any{"user_id": user, "type": "action", "action_data": action.Encode()})
}

// wait blocks until the bot sends user a message after sequence `after` that
// satisfies match, failing the test with a dump of the outbox on timeout.
func (h *harness) wait(user string, after int64, what string, match func(mock.Record) bool) mock.Record {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
	defer cancel()
	rec, err := h.mock.WaitFor(ctx, user, after, match)
	if err != nil {
		h.t.Fatalf("timed out waiting for %s to receive %s: %v\n%s", user, what, err, h.dump())
	}
	return rec
}

func (h *harness) dump() string {
	var b strings.Builder
	b.WriteString("---- outbox ----\n")
	for _, r := range h.mock.All() {
		fmt.Fprintf(&b, "#%d → %s [%s]\n%s\n\n", r.Seq, r.Recipient, r.Message.Kind, r.Text)
	}
	return b.String()
}

func (h *harness) task(id string) *domain.Task {
	h.t.Helper()
	task, err := h.app.Tasks.Get(context.Background(), id)
	if err != nil {
		h.t.Fatalf("get task %s: %v", id, err)
	}
	return task
}

// waitStatus polls until the task reaches status (state changes that have no
// outbound message, e.g. a click being processed).
func (h *harness) waitStatus(id string, status domain.TaskStatus) *domain.Task {
	h.t.Helper()
	deadline := time.Now().Add(stepTimeout)
	for {
		task := h.task(id)
		if task.Status == status {
			return task
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("task %s is %s, want %s\n%s", id, task.Status, status, h.dump())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitEvents polls until the task's audit log holds at least n events of
// type typ.
func (h *harness) waitEvents(taskID, typ string, n int) {
	h.t.Helper()
	deadline := time.Now().Add(stepTimeout)
	for {
		events, err := h.app.Tasks.ListEvents(context.Background(), taskID)
		if err != nil {
			h.t.Fatalf("list events: %v", err)
		}
		got := 0
		for _, e := range events {
			if e.Type == typ {
				got++
			}
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("task %s has %d %s events, want %d\n%s", taskID, got, typ, n, h.dump())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// agentMeetings returns the meetings an agent created for owner on the given day.
func (h *harness) agentMeetings(ownerID string, day time.Time) []domain.Meeting {
	h.t.Helper()
	from := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, h.loc)
	all, err := h.app.Calendar.ListMeetings(context.Background(), ownerID, from, from.AddDate(0, 0, 1))
	if err != nil {
		h.t.Fatalf("list meetings: %v", err)
	}
	var out []domain.Meeting
	for _, m := range all {
		if m.Source == domain.MeetingSourceAgent {
			out = append(out, m)
		}
	}
	return out
}

func isKind(kind domain.MessageKind) func(mock.Record) bool {
	return func(r mock.Record) bool { return r.Message.Kind == kind }
}

func isCardRevision(rev int) func(mock.Record) bool {
	return func(r mock.Record) bool {
		return r.Message.Kind == domain.MessageApprovalCard && r.Message.Card != nil && r.Message.Card.Revision == rev
	}
}

func mustAction(t *testing.T, card *domain.ApprovalCard, kind domain.ActionType) domain.CardAction {
	t.Helper()
	a, ok := card.Action(kind)
	if !ok {
		t.Fatalf("card has no %s action: %+v", kind, card.Actions)
	}
	return a
}

func sectionText(sections []domain.CardSection) string {
	var b strings.Builder
	for _, s := range sections {
		b.WriteString(s.Title + "\n" + strings.Join(s.Items, "\n") + "\n")
	}
	return b.String()
}

func countKind(records []mock.Record, kind domain.MessageKind) int {
	n := 0
	for _, r := range records {
		if r.Message.Kind == kind {
			n++
		}
	}
	return n
}

// ---- scenarios ----------------------------------------------------------------

// TestFullApprovalLoop is the product demo, end to end:
// boss dispatches → the subordinate's agent queries the CRM and the calendar →
// approval card → reject with feedback → redraft and second card → approve →
// meeting written to the calendar → structured report to the boss → and
// duplicate / stale clicks change nothing.
func TestFullApprovalLoop(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		// Card sends are acknowledged late, so a click can arrive before the
		// delivery is recorded unless the scenario waits for the record.
		h := newHarness(t, backend, withWrapChannel(func(a ports.ChannelAdapter) ports.ChannelAdapter {
			return slowCardAck{a}
		}))
		ctx := context.Background()
		nextWed := time.Date(2026, 12, 16, 14, 0, 0, 0, h.loc)
		nextThu := time.Date(2026, 12, 17, 10, 0, 0, 0, h.loc)

		// 1. The boss dispatches by text; the same webhook is delivered twice
		//    (platform redelivery) and must create only one task.
		event := map[string]any{"event_id": "evt-boss-1", "user_id": boss, "type": "text", "text": demoRequest}
		h.webhook(event)
		h.webhook(event)

		ack := h.wait(boss, 0, "the dispatch acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}

		// 2. The subordinate's agent researches and sends an approval card.
		first := h.wait(xiaoming, 0, "the first approval card", isCardRevision(1))
		card := first.Message.Card
		task := h.task(card.TaskID)
		if task.Status != domain.StatusWaitingApproval || task.Revision != 1 {
			t.Fatalf("task after first draft: status %s revision %d", task.Status, task.Revision)
		}
		if task.AssignerID != demodata.EmpBoss || task.AssigneeID != demodata.EmpXiaoming || task.OriginalRequest != demoRequest {
			t.Fatalf("task parties/request: %+v", task)
		}
		if !strings.Contains(card.Assigner, "林志豪") || !strings.Contains(card.Assignee, "王小明") {
			t.Errorf("card parties: assigner %q assignee %q", card.Assigner, card.Assignee)
		}
		if card.Summary == "" || card.Request != demoRequest {
			t.Errorf("card summary/request: %q / %q", card.Summary, card.Request)
		}
		highlights := sectionText(card.Sections)
		for _, want := range []string{"報價重點", "Q-202608-017", "NT$1,260,000", "Q-202609-031"} {
			if !strings.Contains(highlights, want) {
				t.Errorf("card sections miss %q:\n%s", want, highlights)
			}
		}
		if strings.Contains(highlights, "宏遠電子") || strings.Contains(highlights, "北辰生醫") {
			t.Errorf("card shows quotations of other customers:\n%s", highlights)
		}
		if card.Meeting == nil || !card.Meeting.Start.Equal(nextWed) || !card.Meeting.End.Equal(nextWed.Add(time.Hour)) {
			t.Fatalf("proposed meeting = %+v, want %s (first free slot next Wednesday afternoon)", card.Meeting, nextWed)
		}
		// Cards, reports and closing notices carry one stable key per logical
		// delivery, so a platform that de-duplicates (LINE) drops re-sends.
		if want := card.TaskID + ":card:r1"; first.IdempotencyKey != want {
			t.Errorf("first card idempotency key = %q, want %q", first.IdempotencyKey, want)
		}
		approveV1 := mustAction(t, card, domain.ActionApprove)
		rejectV1 := mustAction(t, card, domain.ActionReject)
		if approveV1.Label != domain.LabelApprove || rejectV1.Label != domain.LabelReject || approveV1.Revision != 1 {
			t.Errorf("card actions: %+v", card.Actions)
		}
		// Nothing may be written to the calendar before approval.
		if got := h.agentMeetings(demodata.EmpXiaoming, nextWed); len(got) != 0 {
			t.Fatalf("meeting created before approval: %+v", got)
		}

		// 3. The subordinate rejects, then types what to change. The card
		//    reaches the outbox just before its delivery is recorded; wait
		//    for the record so the audit log below has a defined order.
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 1)
		h.click(xiaoming, rejectV1)
		prompt := h.wait(xiaoming, first.Seq, "the feedback prompt", isKind(domain.MessageText))
		h.waitStatus(card.TaskID, domain.StatusRevisionRequested)
		h.say(xiaoming, demoFeedback)

		// 4. The agent redrafts and sends a second card.
		second := h.wait(xiaoming, prompt.Seq, "the revised approval card", isCardRevision(2))
		revised := second.Message.Card
		if revised.TaskID != card.TaskID {
			t.Fatalf("revised card belongs to another task: %s vs %s", revised.TaskID, card.TaskID)
		}
		if want := card.TaskID + ":card:r2"; second.IdempotencyKey != want {
			t.Errorf("revised card idempotency key = %q, want %q", second.IdempotencyKey, want)
		}
		if !strings.Contains(revised.RevisionNote, demoFeedback) {
			t.Errorf("revision note = %q", revised.RevisionNote)
		}
		// The feedback is shown through the revision note; the summary states
		// the new result and never leaks the instructions the agent wrapped
		// around the feedback when asking the model for a redraft.
		if !strings.Contains(revised.Summary, "大安科技報價檢討會") || strings.Contains(revised.Summary, "submit_draft") ||
			strings.Contains(revised.Summary, "退回修改") || strings.Contains(revised.Summary, "reviewer_feedback") {
			t.Errorf("revised summary = %q", revised.Summary)
		}
		if revised.Meeting == nil || !revised.Meeting.Start.Equal(nextThu) || !revised.Meeting.End.Equal(nextThu.Add(time.Hour)) {
			t.Fatalf("revised meeting = %+v, want %s (first free slot next Thursday morning)", revised.Meeting, nextThu)
		}
		if !strings.Contains(sectionText(revised.Sections), "Q-202608-017") {
			t.Errorf("revised card lost the quotation highlights:\n%s", sectionText(revised.Sections))
		}
		task = h.task(card.TaskID)
		if task.Status != domain.StatusWaitingApproval || task.Revision != 2 || len(task.Feedback) != 1 || task.Feedback[0].Text != demoFeedback {
			t.Fatalf("task after redraft: status %s revision %d feedback %+v", task.Status, task.Revision, task.Feedback)
		}
		approveV2 := mustAction(t, revised, domain.ActionApprove)

		// 5. A click on the OUTDATED first card must not approve anything.
		h.waitEvents(card.TaskID, domain.TaskEventCardSent, 2)
		h.click(xiaoming, approveV1)
		stale := h.wait(xiaoming, second.Seq, "the stale-card notice", isKind(domain.MessageText))
		if got := h.task(card.TaskID); got.Status != domain.StatusWaitingApproval {
			t.Fatalf("stale click changed the task to %s (%q)", got.Status, stale.Text)
		}

		// 6. Approve the current card.
		h.click(xiaoming, approveV2)
		report := h.wait(boss, ack.Seq, "the closing report", isKind(domain.MessageTaskReport))
		rep := report.Message.Report
		if rep.Status != domain.StatusCompleted || rep.TaskID != card.TaskID || rep.Revisions != 2 {
			t.Fatalf("report: %+v", rep)
		}
		if rep.Meeting == nil || !rep.Meeting.Start.Equal(nextThu) {
			t.Errorf("report meeting = %+v", rep.Meeting)
		}
		if report.IdempotencyKey != card.TaskID+":report" {
			t.Errorf("report idempotency key = %q", report.IdempotencyKey)
		}
		if len(rep.Outcomes) != 1 || !strings.Contains(rep.Outcomes[0], "已建立會議") {
			t.Errorf("report outcomes = %q", rep.Outcomes)
		}
		if !strings.Contains(sectionText(rep.Sections), "NT$1,260,000") {
			t.Errorf("report lost the quotation highlights")
		}
		closing := h.wait(xiaoming, stale.Seq, "the closing notice", func(r mock.Record) bool {
			return r.Message.Kind == domain.MessageText && strings.Contains(r.Text, "結案")
		})
		if closing.IdempotencyKey != card.TaskID+":closing-notice" {
			t.Errorf("closing notice idempotency key = %q", closing.IdempotencyKey)
		}

		task = h.waitStatus(card.TaskID, domain.StatusCompleted)
		if task.ClosedAt == nil || task.Result == nil || len(task.Result.Actions) != 1 {
			t.Fatalf("completed task: closed_at %v result %+v", task.ClosedAt, task.Result)
		}
		meetings := h.agentMeetings(demodata.EmpXiaoming, nextThu)
		if len(meetings) != 1 {
			t.Fatalf("meetings on the calendar = %d, want exactly 1: %+v", len(meetings), meetings)
		}
		if m := meetings[0]; !m.Start.Equal(nextThu) || !m.End.Equal(nextThu.Add(time.Hour)) || m.TaskID != card.TaskID || m.OwnerID != demodata.EmpXiaoming {
			t.Fatalf("meeting = %+v", m)
		}
		if got := h.agentMeetings(demodata.EmpXiaoming, nextWed); len(got) != 0 {
			t.Fatalf("the rejected Wednesday proposal was written to the calendar: %+v", got)
		}

		// 7. Idempotency: hammer the approve button (current and outdated
		//    cards) from many goroutines. Every click gets a polite answer
		//    and nothing is executed again.
		const clicks = 12
		var wg sync.WaitGroup
		for i := 0; i < clicks; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				a := approveV2
				if i%3 == 0 {
					a = approveV1
				}
				code, body := h.post("/webhooks/mock", map[string]any{"user_id": xiaoming, "type": "action", "action_data": a.Encode()})
				if code != http.StatusOK {
					t.Errorf("duplicate click: %d %s", code, body)
				}
			}(i)
		}
		wg.Wait()
		after := closing.Seq
		for i := 0; i < clicks; i++ {
			rec := h.wait(xiaoming, after, fmt.Sprintf("the answer to duplicate click %d", i+1), isKind(domain.MessageText))
			after = rec.Seq
		}
		if got := h.agentMeetings(demodata.EmpXiaoming, nextThu); len(got) != 1 {
			t.Fatalf("duplicate clicks created meetings: now %d", len(got))
		}
		if got := countKind(h.mock.Messages(boss), domain.MessageTaskReport); got != 1 {
			t.Fatalf("boss received %d reports, want exactly 1", got)
		}
		if got := countKind(h.mock.Messages(xiaoming), domain.MessageApprovalCard); got != 2 {
			t.Fatalf("subordinate received %d cards, want exactly 2", got)
		}
		if got := h.task(card.TaskID); got.Status != domain.StatusCompleted || len(got.Result.Actions) != 1 {
			t.Fatalf("task after duplicate clicks: %s %+v", got.Status, got.Result)
		}

		// 8. The redelivered boss webhook produced exactly one task.
		tasks, err := h.app.Tasks.List(ctx, ports.TaskFilter{AssignerID: demodata.EmpBoss})
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 1 {
			t.Fatalf("tasks dispatched by the boss = %d, want 1", len(tasks))
		}
		if got := countKind(h.mock.Messages(boss), domain.MessageText); got != 1 {
			t.Errorf("boss received %d text messages, want 1 acknowledgement", got)
		}

		// 9. The audit log tells the whole story, in order.
		events, err := h.app.Tasks.ListEvents(ctx, card.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, e := range events {
			types = append(types, e.Type)
		}
		assertSubsequence(t, types, []string{
			domain.TaskEventCreated,
			domain.TaskEventClaimed,
			domain.TaskEventToolCalled, // CRM
			domain.TaskEventToolCalled, // calendar
			domain.TaskEventDraftSubmitted,
			domain.TaskEventCardSent,
			domain.TaskEventActionReceived, // reject
			domain.TaskEventFeedbackReceived,
			domain.TaskEventClaimed,
			domain.TaskEventDraftSubmitted,
			domain.TaskEventCardSent,
			domain.TaskEventActionReceived, // approve
			domain.TaskEventActionExecuted,
			domain.TaskEventNotified,
		})
		if n := countString(types, domain.TaskEventActionExecuted); n != 1 {
			t.Errorf("task.action_executed recorded %d times, want 1", n)
		}
	})
}

// TestVoiceDispatchAndInlineReject covers a voice message that arrives
// already transcribed (the mock channel's "text" field on a voice event) and
// a rejection that carries its feedback together with the click. Recorded
// audio is covered by TestVoiceAudioIsTranscribedAndDispatched and
// TestVoiceWithoutTranscriberIsDeclined.
func TestVoiceDispatchAndInlineReject(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		h.webhook(map[string]any{"user_id": boss, "type": "voice", "text": demoRequest})
		ack := h.wait(boss, 0, "the dispatch acknowledgement", isKind(domain.MessageText))
		if !strings.Contains(ack.Text, "已交辦給王小明的助理處理") {
			t.Fatalf("acknowledgement = %q", ack.Text)
		}
		first := h.wait(xiaoming, 0, "the first approval card", isCardRevision(1))
		reject := mustAction(t, first.Message.Card, domain.ActionReject)

		h.webhook(map[string]any{"user_id": xiaoming, "type": "action", "action_data": reject.Encode(), "comment": demoFeedback})
		second := h.wait(xiaoming, first.Seq, "the revised approval card", isCardRevision(2))
		want := time.Date(2026, 12, 17, 10, 0, 0, 0, h.loc)
		if m := second.Message.Card.Meeting; m == nil || !m.Start.Equal(want) {
			t.Fatalf("revised meeting = %+v, want %s", m, want)
		}
	})
}

// TestGuards covers the paths where nothing should be dispatched or changed.
func TestGuards(t *testing.T) {
	forEachBackend(t, func(t *testing.T, h *harness) {
		// An account that is not bound to any employee is told its own ID.
		h.say("mock-stranger", "哈囉")
		rec := h.wait("mock-stranger", 0, "the unbound-account notice", isKind(domain.MessageText))
		if !strings.Contains(rec.Text, "mock-stranger") {
			t.Errorf("notice does not show the account id: %q", rec.Text)
		}

		// A request naming nobody on the team dispatches nothing.
		h.say(boss, "今天天氣如何？")
		h.wait(boss, 0, "a reply", isKind(domain.MessageText))
		tasks, err := h.app.Tasks.List(context.Background(), ports.TaskFilter{AssignerID: demodata.EmpBoss})
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 0 {
			t.Fatalf("a task was dispatched for small talk: %+v", tasks)
		}

		// A staff member cannot dispatch.
		h.say(xiaoming, "幫我叫小華查一下大安科技上季的報價")
		h.wait(xiaoming, 0, "a reply", isKind(domain.MessageText))

		// Only the assignee may act on a card.
		h.say(boss, demoRequest)
		first := h.wait(xiaoming, 0, "the approval card", isCardRevision(1))
		approve := mustAction(t, first.Message.Card, domain.ActionApprove)
		h.click(demodata.MockXiaohua, approve)
		h.wait(demodata.MockXiaohua, 0, "the not-your-task notice", isKind(domain.MessageText))
		if got := h.task(first.Message.Card.TaskID); got.Status != domain.StatusWaitingApproval {
			t.Fatalf("a click by someone else changed the task to %s", got.Status)
		}

		// The generic webhook route knows only registered channels.
		if code, _ := h.post("/webhooks/slack", map[string]any{}); code != http.StatusNotFound {
			t.Errorf("POST /webhooks/slack = %d, want 404", code)
		}
		if code, _ := h.post("/webhooks/mock", map[string]any{"type": "text", "text": "no user"}); code != http.StatusBadRequest {
			t.Errorf("malformed mock webhook = %d, want 400", code)
		}
		resp, err := http.Get(h.url + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET /readyz = %d", resp.StatusCode)
		}
	})
}

func countString(list []string, want string) int {
	n := 0
	for _, s := range list {
		if s == want {
			n++
		}
	}
	return n
}

// slowCardAck returns from an approval card's send a moment after the
// channel took it, as a platform API that answers slowly does.
type slowCardAck struct{ ports.ChannelAdapter }

func (s slowCardAck) SendMessage(ctx context.Context, to string, msg domain.OutboundMessage) error {
	err := s.ChannelAdapter.SendMessage(ctx, to, msg)
	if msg.Kind == domain.MessageApprovalCard {
		time.Sleep(150 * time.Millisecond)
	}
	return err
}

// assertSubsequence checks that want appears in got in order (not necessarily
// adjacent).
func assertSubsequence(t *testing.T, got, want []string) {
	t.Helper()
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	if i != len(want) {
		t.Errorf("audit log is missing %q at position %d of the expected story.\n got: %s\nwant (in order): %s",
			want[i], i, strings.Join(got, " → "), strings.Join(want, " → "))
	}
}
