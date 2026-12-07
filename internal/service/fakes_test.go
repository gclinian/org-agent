package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/memory"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

const (
	boss     = demodata.MockBoss
	xiaoming = demodata.MockXiaoming
	xiaohua  = demodata.MockXiaohua

	demoRequest  = "請小明整理大安科技上季的報價，並約下週三下午開會"
	demoTitle    = "整理大安科技上季報價並約會議"
	demoFeedback = "改成下週四早上"
	toolMeeting  = ports.ToolCalendarCreateMeeting
)

// ---- clock -------------------------------------------------------------------

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// ---- bus ---------------------------------------------------------------------

// fakeBus records published messages; tests deliver them by hand with
// harness.drain, which makes every scenario deterministic.
type fakeBus struct {
	mu        sync.Mutex
	queue     []ports.BusMessage
	published []ports.BusMessage
	handlers  map[string]ports.BusHandler
	seq       int
	failLeft  int
	failErr   error
	// published receives a signal (non-blocking) on every publish when set.
	signal chan struct{}
}

func newFakeBus() *fakeBus {
	return &fakeBus{handlers: make(map[string]ports.BusHandler)}
}

func (b *fakeBus) Publish(ctx context.Context, topic, key string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failLeft > 0 {
		b.failLeft--
		return b.failErr
	}
	b.seq++
	msg := ports.BusMessage{
		ID: fmt.Sprintf("msg-%d", b.seq), Topic: topic, Key: key,
		Payload: slices.Clone(payload), Attempt: 1,
	}
	b.queue = append(b.queue, msg)
	b.published = append(b.published, msg)
	if b.signal != nil {
		select {
		case b.signal <- struct{}{}:
		default:
		}
	}
	return nil
}

func (b *fakeBus) Subscribe(topic string, handler ports.BusHandler) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.handlers[topic]; ok {
		return fmt.Errorf("topic %s already has a handler", topic)
	}
	b.handlers[topic] = handler
	return nil
}

func (b *fakeBus) Start(context.Context) error { return nil }
func (b *fakeBus) Close(context.Context) error { return nil }

func (b *fakeBus) failNext(n int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failLeft, b.failErr = n, err
}

// pop removes the oldest queued message.
func (b *fakeBus) pop() (ports.BusMessage, ports.BusHandler, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queue) == 0 {
		return ports.BusMessage{}, nil, false
	}
	msg := b.queue[0]
	b.queue = b.queue[1:]
	return msg, b.handlers[msg.Topic], true
}

func (b *fakeBus) pending() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.queue)
}

func (b *fakeBus) clearQueue() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queue = nil
}

func (b *fakeBus) history(topic string) []ports.BusMessage {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []ports.BusMessage
	for _, m := range b.published {
		if m.Topic == topic {
			out = append(out, m)
		}
	}
	return out
}

// ---- channels ----------------------------------------------------------------

// testRegistry is a minimal ports.ChannelRegistry that can also unregister.
type testRegistry struct {
	mu       sync.Mutex
	adapters map[domain.ChannelType]ports.ChannelAdapter
}

func newTestRegistry(adapters ...ports.ChannelAdapter) *testRegistry {
	r := &testRegistry{adapters: make(map[domain.ChannelType]ports.ChannelAdapter)}
	for _, a := range adapters {
		r.adapters[a.Type()] = a
	}
	return r
}

func (r *testRegistry) Register(a ports.ChannelAdapter) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.adapters[a.Type()]; ok {
		return errors.New("duplicate adapter")
	}
	r.adapters[a.Type()] = a
	return nil
}

func (r *testRegistry) Get(c domain.ChannelType) (ports.ChannelAdapter, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.adapters[c]
	return a, ok
}

func (r *testRegistry) Types() []domain.ChannelType {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.ChannelType
	for t := range r.adapters {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

func (r *testRegistry) remove(c domain.ChannelType) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.adapters, c)
}

// recordingAdapter stands in for a second platform (Slack, LINE, ...).
type recordingAdapter struct {
	channel domain.ChannelType
	mu      sync.Mutex
	sent    []sentMessage
}

type sentMessage struct {
	to  string
	msg domain.OutboundMessage
}

func (a *recordingAdapter) Type() domain.ChannelType { return a.channel }

func (a *recordingAdapter) ParseWebhook(*http.Request) ([]domain.IncomingEvent, error) {
	return nil, nil
}

func (a *recordingAdapter) SendMessage(_ context.Context, to string, msg domain.OutboundMessage) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, sentMessage{to: to, msg: msg})
	return nil
}

func (a *recordingAdapter) messages() []sentMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sent)
}

// flakyAdapter wraps the mock adapter and fails sends to chosen recipients:
// fail[recipient] > 0 fails that many sends, < 0 fails all of them. With
// lossy set a failing send is delivered anyway (the platform accepted it but
// the response was lost), which shows what a re-send looks like.
type flakyAdapter struct {
	ports.ChannelAdapter
	mu    sync.Mutex
	fail  map[string]int
	lossy bool
}

func (a *flakyAdapter) SendMessage(ctx context.Context, to string, msg domain.OutboundMessage) error {
	a.mu.Lock()
	n := a.fail[to]
	if n > 0 {
		a.fail[to]--
	}
	lossy := a.lossy
	a.mu.Unlock()
	if n == 0 {
		return a.ChannelAdapter.SendMessage(ctx, to, msg)
	}
	if lossy {
		if err := a.ChannelAdapter.SendMessage(ctx, to, msg); err != nil {
			return err
		}
	}
	return fmt.Errorf("send to %s: %w", to, errTest)
}

func (a *flakyAdapter) setFail(recipient string, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fail[recipient] = n
}

// flaky replaces the harness's mock channel by a flakyAdapter around it.
func (h *harness) flaky() *flakyAdapter {
	h.t.Helper()
	f := &flakyAdapter{ChannelAdapter: h.mock, fail: map[string]int{}}
	h.channels.remove(domain.ChannelMock)
	if err := h.channels.Register(f); err != nil {
		h.t.Fatal(err)
	}
	return f
}

// ---- agents --------------------------------------------------------------------

type planFunc func(in ports.SupervisorInput) (*ports.SupervisorPlan, error)

type fakeSupervisor struct {
	mu      sync.Mutex
	plan    planFunc
	inputs  []ports.SupervisorInput
	reports []ports.ReportInput
}

// dispatchTo plans one task for each given employee ID.
func dispatchTo(ids ...string) planFunc {
	return func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
		p := &ports.SupervisorPlan{}
		for _, id := range ids {
			p.Dispatches = append(p.Dispatches, ports.DispatchPlan{
				AssigneeID: id, Title: demoTitle, Instructions: "查詢 CRM 報價並找空檔",
			})
		}
		return p, nil
	}
}

func (s *fakeSupervisor) setPlan(p planFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plan = p
}

func (s *fakeSupervisor) Plan(_ context.Context, in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputs = append(s.inputs, in)
	return s.plan(in)
}

func (s *fakeSupervisor) BuildReport(_ context.Context, in ports.ReportInput) (domain.TaskReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports = append(s.reports, in)
	r := domain.TaskReport{
		TaskID: in.Task.ID, Title: in.Task.Title, Status: in.Task.Status,
		Assigner: in.Assigner.Name, Assignee: in.Assignee.Name, Request: in.Task.OriginalRequest,
		FailureReason: in.Task.FailureReason, Revisions: in.Task.Revision, ClosedAt: in.Now,
	}
	if in.Task.Draft != nil {
		r.Summary = in.Task.Draft.Summary
	}
	if in.Task.Result != nil {
		for _, a := range in.Task.Result.Actions {
			r.Outcomes = append(r.Outcomes, a.Summary)
		}
	}
	return r, nil
}

func (s *fakeSupervisor) planCalls() []ports.SupervisorInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.inputs)
}

type draftFunc func(ctx context.Context, in ports.DraftInput, call int) (*ports.DraftOutput, error)

type fakeEmployee struct {
	mu     sync.Mutex
	draft  draftFunc
	inputs []ports.DraftInput
}

func (e *fakeEmployee) setDraft(f draftFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.draft = f
}

func (e *fakeEmployee) Draft(ctx context.Context, in ports.DraftInput) (*ports.DraftOutput, error) {
	e.mu.Lock()
	e.inputs = append(e.inputs, in)
	call, f := len(e.inputs), e.draft
	e.mu.Unlock()
	if f == nil {
		f = defaultDraft
	}
	return f(ctx, in, call)
}

func (e *fakeEmployee) calls() []ports.DraftInput {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.inputs)
}

// defaultDraft proposes one meeting and continues the stored transcript.
func defaultDraft(_ context.Context, in ports.DraftInput, _ int) (*ports.DraftOutput, error) {
	rev := in.Task.Revision + 1
	transcript := append(slices.Clone(in.Task.Transcript),
		domain.ChatMessage{Role: domain.ChatRoleUser, Content: fmt.Sprintf("draft %d", rev)},
		domain.ChatMessage{Role: domain.ChatRoleAssistant, Content: fmt.Sprintf("reply %d", rev)},
	)
	return &ports.DraftOutput{
		Draft: domain.Draft{
			Summary:  fmt.Sprintf("第 %d 版草稿", rev),
			Sections: []domain.CardSection{{Title: "報價重點", Items: []string{"Q-202608-017 NT$1,260,000"}}},
			Meeting:  &domain.MeetingProposal{Title: "大安科技報價討論"},
			PlannedActions: []domain.PlannedAction{{
				Tool: toolMeeting, Arguments: json.RawMessage(fmt.Sprintf(`{"rev":%d}`, rev)), Description: "建立會議",
			}},
		},
		Transcript: transcript,
		Trace:      []ports.ToolTrace{{Name: ports.ToolCRMSearchQuotes, Arguments: `{}`, Summary: "找到 2 筆報價"}},
	}, nil
}

// ---- tools -----------------------------------------------------------------------

type toolCall struct {
	name string
	in   ports.ToolInput
}

// fakeTools behaves like an idempotent mutating tool: a repeated key returns
// the original result without a second side effect.
type fakeTools struct {
	mu       sync.Mutex
	calls    []toolCall
	effects  map[string]int
	failLeft int
	// reject, when set, may refuse a call before it has any effect, the way
	// calendar_create_meeting refuses a slot that is taken or past.
	reject func(in ports.ToolInput) error
}

func newFakeTools() *fakeTools { return &fakeTools{effects: make(map[string]int)} }

func (f *fakeTools) Register(...ports.Tool) error                { return nil }
func (f *fakeTools) Get(string) (ports.Tool, bool)               { return nil, false }
func (f *fakeTools) Specs(includeMutating bool) []ports.ToolSpec { return nil }

func (f *fakeTools) Execute(_ context.Context, name string, in ports.ToolInput) (ports.ToolResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, toolCall{name: name, in: in})
	if f.failLeft > 0 {
		f.failLeft--
		return ports.ToolResult{}, errors.New("calendar backend unavailable")
	}
	if f.reject != nil {
		if err := f.reject(in); err != nil {
			return ports.ToolResult{}, err
		}
	}
	if f.effects[in.IdempotencyKey] == 0 {
		f.effects[in.IdempotencyKey] = 1
	}
	return ports.ToolResult{Content: json.RawMessage(`{"created":true}`), Summary: "已建立會議「大安科技報價討論」"}, nil
}

func (f *fakeTools) failNext(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failLeft = n
}

func (f *fakeTools) snapshot() ([]toolCall, map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	effects := make(map[string]int, len(f.effects))
	for k, v := range f.effects {
		effects[k] = v
	}
	return slices.Clone(f.calls), effects
}

// ---- harness -------------------------------------------------------------------

type harness struct {
	t        *testing.T
	ctx      context.Context
	clock    *fakeClock
	store    *memory.Backend
	mock     *mock.Adapter
	channels *testRegistry
	bus      *fakeBus
	sup      *fakeSupervisor
	agent    *fakeEmployee
	tools    *fakeTools
	o        *Orchestrator
	eventSeq int
}

func newHarness(t *testing.T) *harness {
	return newHarnessWith(t, Config{})
}

func newHarnessWith(t *testing.T, cfg Config) *harness {
	t.Helper()
	today := time.Date(2026, 12, 8, 10, 0, 0, 0, demodata.Location())
	clock := &fakeClock{now: today}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &harness{
		t:     t,
		ctx:   context.Background(),
		clock: clock,
		store: memory.NewDemoBackend(today, clock),
		mock:  mock.New(mock.Config{Clock: clock, Logger: logger}),
		bus:   newFakeBus(),
		sup:   &fakeSupervisor{plan: dispatchTo(demodata.EmpXiaoming)},
		agent: &fakeEmployee{},
		tools: newFakeTools(),
	}
	h.channels = newTestRegistry(h.mock)
	o, err := New(cfg, Deps{
		Tasks: h.store.Tasks, Employees: h.store.Employees, Inbox: h.store.Inbox, Conversations: h.store.Conversations,
		Channels: h.channels, Bus: h.bus, Supervisor: h.sup, Employee: h.agent, Tools: h.tools,
		Clock: clock, Logger: logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := o.Subscribe(h.bus); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	h.o = o
	return h
}

// drain delivers queued bus messages until none is left, failing the test
// on any handler error.
func (h *harness) drain() {
	h.t.Helper()
	if errs := h.drainErrs(); len(errs) > 0 {
		h.t.Fatalf("drain: %v", errors.Join(errs...))
	}
}

// drainErrs delivers queued bus messages until none is left and returns the
// handler errors. Failed messages are not redelivered.
func (h *harness) drainErrs() []error {
	h.t.Helper()
	var errs []error
	for i := 0; ; i++ {
		if i > 1000 {
			h.t.Fatal("drain: bus never empties")
		}
		msg, handler, ok := h.bus.pop()
		if !ok {
			return errs
		}
		if handler == nil {
			h.t.Fatalf("no handler for topic %s", msg.Topic)
		}
		if err := handler(h.ctx, msg); err != nil {
			errs = append(errs, err)
		}
	}
}

func (h *harness) nextEventID() string {
	h.eventSeq++
	return fmt.Sprintf("evt-%d", h.eventSeq)
}

func (h *harness) handle(ev domain.IncomingEvent) {
	h.t.Helper()
	if ev.Channel == "" {
		ev.Channel = domain.ChannelMock
	}
	if err := h.o.HandleIncoming(h.ctx, ev); err != nil {
		h.t.Fatalf("HandleIncoming(%+v): %v", ev, err)
	}
}

func (h *harness) textEvent(user, text string) domain.IncomingEvent {
	return domain.IncomingEvent{
		ID: h.nextEventID(), Channel: domain.ChannelMock, ExternalUserID: user,
		Kind: domain.EventText, Text: text, OccurredAt: h.clock.Now(),
	}
}

func (h *harness) say(user, text string) {
	h.t.Helper()
	h.handle(h.textEvent(user, text))
}

func (h *harness) click(user string, a domain.CardAction) {
	h.t.Helper()
	h.handle(h.actionEvent(user, a))
}

func (h *harness) actionEvent(user string, a domain.CardAction) domain.IncomingEvent {
	a.Label = ""
	return domain.IncomingEvent{
		ID: h.nextEventID(), Channel: domain.ChannelMock, ExternalUserID: user,
		Kind: domain.EventAction, Action: &a, OccurredAt: h.clock.Now(),
	}
}

func (h *harness) task(id string) *domain.Task {
	h.t.Helper()
	t, err := h.store.Tasks.Get(h.ctx, id)
	if err != nil {
		h.t.Fatalf("get task %s: %v", id, err)
	}
	return t
}

func (h *harness) bossTasks() []domain.Task {
	h.t.Helper()
	tasks, err := h.store.Tasks.List(h.ctx, ports.TaskFilter{AssignerID: demodata.EmpBoss})
	if err != nil {
		h.t.Fatal(err)
	}
	return tasks
}

func (h *harness) eventTypes(taskID string) []string {
	h.t.Helper()
	events, err := h.store.Tasks.ListEvents(h.ctx, taskID)
	if err != nil {
		h.t.Fatal(err)
	}
	types := make([]string, len(events))
	for i, e := range events {
		types[i] = e.Type
	}
	return types
}

func (h *harness) events(taskID string) []domain.TaskEvent {
	h.t.Helper()
	events, err := h.store.Tasks.ListEvents(h.ctx, taskID)
	if err != nil {
		h.t.Fatal(err)
	}
	return events
}

// dispatch has the boss dispatch the demo request and returns the task ID.
func (h *harness) dispatch() string {
	h.t.Helper()
	known := map[string]bool{}
	for _, t := range h.bossTasks() {
		known[t.ID] = true
	}
	h.say(boss, demoRequest)
	var fresh []string
	for _, t := range h.bossTasks() {
		if !known[t.ID] {
			fresh = append(fresh, t.ID)
		}
	}
	if len(fresh) != 1 {
		h.t.Fatalf("new boss tasks = %d, want 1", len(fresh))
	}
	return fresh[0]
}

// toApproval dispatches and drains until the first card is delivered.
func (h *harness) toApproval() string {
	h.t.Helper()
	id := h.dispatch()
	h.drain()
	if got := h.task(id); got.Status != domain.StatusWaitingApproval || got.CardDeliveredRevision != 1 {
		h.t.Fatalf("task after drafting: status %s card r%d", got.Status, got.CardDeliveredRevision)
	}
	return id
}

func (h *harness) texts(user string) []string {
	var out []string
	for _, r := range h.mock.Messages(user) {
		if r.Message.Kind == domain.MessageText {
			out = append(out, r.Text)
		}
	}
	return out
}

func (h *harness) lastText(user string) string {
	h.t.Helper()
	texts := h.texts(user)
	if len(texts) == 0 {
		h.t.Fatalf("no text message for %s", user)
	}
	return texts[len(texts)-1]
}

func (h *harness) cards(user string) []domain.ApprovalCard {
	var out []domain.ApprovalCard
	for _, r := range h.mock.Messages(user) {
		if r.Message.Kind == domain.MessageApprovalCard {
			out = append(out, *r.Message.Card)
		}
	}
	return out
}

func (h *harness) lastCard(user string) domain.ApprovalCard {
	h.t.Helper()
	cards := h.cards(user)
	if len(cards) == 0 {
		h.t.Fatalf("no approval card for %s", user)
	}
	return cards[len(cards)-1]
}

func (h *harness) reports(user string) []domain.TaskReport {
	var out []domain.TaskReport
	for _, r := range h.mock.Messages(user) {
		if r.Message.Kind == domain.MessageTaskReport {
			out = append(out, *r.Message.Report)
		}
	}
	return out
}

func action(t *testing.T, c domain.ApprovalCard, typ domain.ActionType) domain.CardAction {
	t.Helper()
	a, ok := c.Action(typ)
	if !ok {
		t.Fatalf("card has no %s action: %+v", typ, c.Actions)
	}
	return a
}

// keyedTo returns the idempotency keys of the messages sent to user.
func (h *harness) keyedTo(user string) []string {
	var out []string
	for _, r := range h.mock.Messages(user) {
		out = append(out, r.IdempotencyKey)
	}
	return out
}

func countOf(list []string, want string) int {
	n := 0
	for _, s := range list {
		if s == want {
			n++
		}
	}
	return n
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("message does not contain %q:\n%s", w, got)
		}
	}
}
