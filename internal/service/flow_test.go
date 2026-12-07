package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func TestHappyPath(t *testing.T) {
	h := newHarness(t)

	// 1. The boss dispatches; the task is stored and queued, the boss is
	//    acknowledged with the reply token.
	ev := h.textEvent(boss, demoRequest)
	ev.ReplyToken = "rt-boss"
	h.handle(ev)

	tasks := h.bossTasks()
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(tasks))
	}
	task := tasks[0]
	if task.Status != domain.StatusDispatched || task.AssigneeID != demodata.EmpXiaoming ||
		task.OriginalRequest != demoRequest || task.Title != demoTitle ||
		task.SourceChannel != domain.ChannelMock || task.DedupKey != "mock:"+ev.ID+":"+demodata.EmpXiaoming+":0" ||
		!task.CreatedAt.Equal(h.clock.Now()) {
		t.Fatalf("created task = %+v", task)
	}
	plans := h.sup.planCalls()
	if len(plans) != 1 || plans[0].Text != demoRequest || plans[0].Sender.ID != demodata.EmpBoss ||
		!plans[0].Now.Equal(h.clock.Now()) {
		t.Fatalf("plan input = %+v", plans)
	}
	var team []string
	for _, e := range plans[0].Team {
		team = append(team, e.ID)
	}
	for _, want := range []string{demodata.EmpXiaoming, demodata.EmpXiaohua, demodata.EmpMeiling, demodata.EmpAjie} {
		if !slices.Contains(team, want) {
			t.Errorf("team %v misses %s", team, want)
		}
	}
	ack := h.mock.Messages(boss)
	if len(ack) != 1 || ack[0].Message.ReplyToken != "rt-boss" {
		t.Fatalf("boss messages = %+v", ack)
	}
	mustContain(t, ack[0].Text, "已交辦給王小明的助理處理", demoTitle, domain.ShortID(task.ID), "確認後")
	if adv := h.bus.history(ports.TopicTaskAdvance); len(adv) != 1 || adv[0].Key != task.ID {
		t.Fatalf("advance messages = %+v", adv)
	}

	// 2. Drafting produces revision 1 and its card reaches the assignee.
	h.drain()
	got := h.task(task.ID)
	if got.Status != domain.StatusWaitingApproval || got.Revision != 1 || got.CardDeliveredRevision != 1 ||
		got.Attempt != 0 || got.LeaseExpiresAt != nil || len(got.Transcript) != 2 || got.Draft == nil {
		t.Fatalf("task after drafting = %+v", got)
	}
	in := h.agent.calls()
	if len(in) != 1 || in[0].Assigner.ID != demodata.EmpBoss || in[0].Assignee.ID != demodata.EmpXiaoming ||
		in[0].Task.Status != domain.StatusInProgress || in[0].Task.Attempt != 1 {
		t.Fatalf("draft input = %+v", in)
	}
	cards := h.cards(xiaoming)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want 1", len(cards))
	}
	card := cards[0]
	if card.TaskID != task.ID || card.Revision != 1 || card.Title != demoTitle ||
		card.Assigner != "林志豪 總經理" || card.Assignee != "王小明 資深業務專員" ||
		card.Request != demoRequest || card.Summary != "第 1 版草稿" || card.RevisionNote != "" ||
		card.Meeting == nil || len(card.Sections) != 1 {
		t.Fatalf("card = %+v", card)
	}
	approve := action(t, card, domain.ActionApprove)
	reject := action(t, card, domain.ActionReject)
	if approve.Label != domain.LabelApprove || reject.Label != domain.LabelReject ||
		approve.Revision != 1 || reject.TaskID != task.ID {
		t.Fatalf("actions = %+v", card.Actions)
	}
	if calls, _ := h.tools.snapshot(); len(calls) != 0 {
		t.Fatalf("tools ran before approval: %+v", calls)
	}

	// 3. Approve: acknowledged, then executed exactly once and reported.
	h.click(xiaoming, approve)
	mustContain(t, h.lastText(xiaoming), "已收到您的核准")
	if s := h.task(task.ID).Status; s != domain.StatusApproved {
		t.Fatalf("status after approve = %s", s)
	}
	h.drain()

	done := h.task(task.ID)
	if done.Status != domain.StatusCompleted || done.ClosedAt == nil || done.ClosureNotifiedAt == nil ||
		done.Result == nil || len(done.Result.Actions) != 1 || done.Result.Actions[0].Tool != toolMeeting {
		t.Fatalf("completed task = %+v", done)
	}
	calls, effects := h.tools.snapshot()
	wantKey := task.ID + ":r1:a0"
	if len(calls) != 1 || calls[0].name != toolMeeting || calls[0].in.IdempotencyKey != wantKey ||
		calls[0].in.Actor.ID != demodata.EmpXiaoming || calls[0].in.TaskID != task.ID ||
		string(calls[0].in.Arguments) != `{"rev":1}` || len(effects) != 1 {
		t.Fatalf("tool calls = %+v effects = %v", calls, effects)
	}
	mustContain(t, h.lastText(xiaoming), "已結案", "已建立會議", "林志豪")
	reports := h.reports(boss)
	if len(reports) != 1 || reports[0].Status != domain.StatusCompleted || reports[0].TaskID != task.ID ||
		len(reports[0].Outcomes) != 1 {
		t.Fatalf("boss reports = %+v", reports)
	}
	if n := len(h.mock.Messages(boss)); n != 2 {
		t.Errorf("boss got %d messages, want ack + report", n)
	}

	wantEvents := []string{
		domain.TaskEventCreated,
		domain.TaskEventClaimed,
		domain.TaskEventToolCalled,
		domain.TaskEventDraftSubmitted,
		domain.TaskEventCardSent,
		domain.TaskEventActionReceived,
		domain.TaskEventStatusChanged, // WAITING_APPROVAL -> APPROVED
		domain.TaskEventActionExecuted,
		domain.TaskEventStatusChanged, // APPROVED -> COMPLETED
		domain.TaskEventNotified,
	}
	if got := h.eventTypes(task.ID); !slices.Equal(got, wantEvents) {
		t.Fatalf("audit log:\n got %v\nwant %v", got, wantEvents)
	}
	evs := h.events(task.ID)
	if evs[6].Actor != demodata.EmpXiaoming || evs[6].To != domain.StatusApproved {
		t.Errorf("approval event = %+v", evs[6])
	}

	// 4. Advancing a finished task again does nothing.
	before := h.mock.LastSeq()
	for range 3 {
		if err := h.o.AdvanceTask(h.ctx, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	if h.mock.LastSeq() != before || h.bus.pending() != 0 {
		t.Fatal("advancing a closed task sent something")
	}
}

func TestRejectWithoutCommentThenFeedback(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	first := h.lastCard(xiaoming)

	h.click(xiaoming, action(t, first, domain.ActionReject))
	if s := h.task(id).Status; s != domain.StatusRevisionRequested {
		t.Fatalf("status after reject = %s", s)
	}
	mustContain(t, h.lastText(xiaoming), "改成下週四早上", "輸入")
	if h.bus.pending() != 0 {
		t.Fatal("reject without comment queued work")
	}
	// Nothing to do while waiting for the feedback.
	if err := h.o.AdvanceTask(h.ctx, id); err != nil {
		t.Fatal(err)
	}

	h.say(xiaoming, demoFeedback)
	got := h.task(id)
	if got.Status != domain.StatusRevising || len(got.Feedback) != 1 ||
		got.Feedback[0].Text != demoFeedback || got.Feedback[0].Revision != 1 || !got.Feedback[0].At.Equal(h.clock.Now()) {
		t.Fatalf("task after feedback = %+v", got)
	}
	mustContain(t, h.lastText(xiaoming), "重新草擬", "新的審批卡片")

	h.drain()
	calls := h.agent.calls()
	if len(calls) != 2 {
		t.Fatalf("draft calls = %d", len(calls))
	}
	redraft := calls[1].Task
	if len(redraft.Feedback) != 1 || redraft.Feedback[0].Text != demoFeedback || len(redraft.Transcript) != 2 ||
		redraft.Draft == nil || redraft.Revision != 1 {
		t.Fatalf("redraft input = %+v", redraft)
	}
	second := h.lastCard(xiaoming)
	if second.Revision != 2 || second.RevisionNote != demoFeedback || second.Summary != "第 2 版草稿" {
		t.Fatalf("second card = %+v", second)
	}
	if got := h.task(id); got.Revision != 2 || len(got.Transcript) != 4 {
		t.Fatalf("task after redraft: revision %d transcript %d", got.Revision, len(got.Transcript))
	}

	h.click(xiaoming, action(t, second, domain.ActionApprove))
	h.drain()
	if s := h.task(id).Status; s != domain.StatusCompleted {
		t.Fatalf("status = %s", s)
	}
	calls2, _ := h.tools.snapshot()
	if len(calls2) != 1 || calls2[0].in.IdempotencyKey != id+":r2:a0" || string(calls2[0].in.Arguments) != `{"rev":2}` {
		t.Fatalf("tool calls = %+v", calls2)
	}
	if r := h.reports(boss); len(r) != 1 || r[0].Revisions != 2 {
		t.Fatalf("reports = %+v", r)
	}
	types := h.eventTypes(id)
	if n := countOf(types, domain.TaskEventFeedbackReceived); n != 1 {
		t.Errorf("feedback events = %d", n)
	}
	if n := countOf(types, domain.TaskEventCardSent); n != 2 {
		t.Errorf("card events = %d", n)
	}
}

func TestRejectWithInlineComment(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	reject := action(t, h.lastCard(xiaoming), domain.ActionReject)
	reject.Comment = "  " + demoFeedback + "  "

	h.click(xiaoming, reject)
	got := h.task(id)
	if got.Status != domain.StatusRevising || len(got.Feedback) != 1 || got.Feedback[0].Text != demoFeedback {
		t.Fatalf("task after inline reject = %+v", got)
	}
	mustContain(t, h.lastText(xiaoming), "重新草擬")
	h.drain()
	if c := h.lastCard(xiaoming); c.Revision != 2 || c.RevisionNote != demoFeedback {
		t.Fatalf("second card = %+v", c)
	}
	types := h.eventTypes(id)
	i := slices.Index(types, domain.TaskEventActionReceived)
	if i < 0 || types[i+1] != domain.TaskEventFeedbackReceived || types[i+2] != domain.TaskEventClaimed {
		t.Fatalf("audit log = %v", types)
	}
}

func TestDuplicateApproveSequential(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	approve := action(t, h.lastCard(xiaoming), domain.ActionApprove)

	h.click(xiaoming, approve)
	h.click(xiaoming, approve) // before execution
	mustContain(t, h.lastText(xiaoming), "已經核准過了")
	if n := len(h.bus.history(ports.TopicTaskAdvance)); n != 2 { // dispatch + first approval
		t.Fatalf("advance messages = %d, want 2", n)
	}
	h.drain()
	h.click(xiaoming, approve) // after completion
	mustContain(t, h.lastText(xiaoming), "已經核准過了")
	h.drain()

	calls, effects := h.tools.snapshot()
	if len(calls) != 1 || len(effects) != 1 {
		t.Fatalf("tool calls = %d effects = %d", len(calls), len(effects))
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d", n)
	}
	if s := h.task(id).Status; s != domain.StatusCompleted {
		t.Fatalf("status = %s", s)
	}
}

func TestDuplicateApproveConcurrent(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	approve := action(t, h.lastCard(xiaoming), domain.ActionApprove)
	textsBefore := len(h.texts(xiaoming))

	const clicks = 20
	var wg sync.WaitGroup
	errs := make(chan error, clicks)
	for range clicks {
		ev := h.actionEvent(xiaoming, approve)
		wg.Go(func() {
			if err := h.o.HandleIncoming(h.ctx, ev); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	h.drain()

	texts := h.texts(xiaoming)[textsBefore:]
	var accepted, polite int
	for _, s := range texts {
		switch {
		case strings.Contains(s, "已收到您的核准"):
			accepted++
		case strings.Contains(s, "已經核准過了"):
			polite++
		}
	}
	// Plus the closing notice.
	if accepted != 1 || polite != clicks-1 || len(texts) != clicks+1 {
		t.Fatalf("accepted %d polite %d texts %d:\n%s", accepted, polite, len(texts), strings.Join(texts, "\n"))
	}
	calls, _ := h.tools.snapshot()
	if len(calls) != 1 {
		t.Fatalf("tool executions = %d", len(calls))
	}
	if n := len(h.reports(boss)); n != 1 {
		t.Fatalf("reports = %d", n)
	}
	types := h.eventTypes(id)
	if countOf(types, domain.TaskEventActionReceived) != clicks || countOf(types, domain.TaskEventActionExecuted) != 1 {
		t.Fatalf("audit log = %v", types)
	}
}

func TestOutdatedCardClick(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	first := h.lastCard(xiaoming)
	reject := action(t, first, domain.ActionReject)
	reject.Comment = demoFeedback
	h.click(xiaoming, reject)
	h.drain()
	if c := h.lastCard(xiaoming); c.Revision != 2 {
		t.Fatalf("expected revision 2 card, got %d", c.Revision)
	}
	advances := len(h.bus.history(ports.TopicTaskAdvance))

	h.click(xiaoming, action(t, first, domain.ActionApprove))
	mustContain(t, h.lastText(xiaoming), "已過期", "第 1 版", "第 2 版")
	got := h.task(id)
	if got.Status != domain.StatusWaitingApproval || got.Revision != 2 {
		t.Fatalf("outdated click changed the task: %s r%d", got.Status, got.Revision)
	}
	if n := len(h.bus.history(ports.TopicTaskAdvance)); n != advances {
		t.Fatal("outdated click queued work")
	}
	if calls, _ := h.tools.snapshot(); len(calls) != 0 {
		t.Fatal("outdated click executed actions")
	}
}

func TestConflictAnswersFollowTheTaskState(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *harness, card domain.ApprovalCard)
		want  string
	}{
		{
			name: "awaiting feedback",
			setup: func(h *harness, c domain.ApprovalCard) {
				h.click(xiaoming, action(h.t, c, domain.ActionReject))
			},
			want: "請直接輸入您的修改意見",
		},
		{
			name: "revising",
			setup: func(h *harness, c domain.ApprovalCard) {
				r := action(h.t, c, domain.ActionReject)
				r.Comment = demoFeedback
				h.click(xiaoming, r)
			},
			want: "新的審批卡片稍後送達",
		},
		{
			name: "failed",
			setup: func(h *harness, c domain.ApprovalCard) {
				_, err := h.store.Tasks.Transition(h.ctx, ports.TaskTransition{
					TaskID: c.TaskID, From: []domain.TaskStatus{domain.StatusWaitingApproval},
					To: domain.StatusFailed, Now: h.clock.Now(),
				})
				if err != nil {
					h.t.Fatal(err)
				}
			},
			want: "已終止",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			id := h.toApproval()
			card := h.lastCard(xiaoming)
			tc.setup(h, card)
			status := h.task(id).Status

			h.click(xiaoming, action(t, card, domain.ActionApprove))
			mustContain(t, h.lastText(xiaoming), tc.want)
			if got := h.task(id).Status; got != status {
				t.Fatalf("status changed from %s to %s", status, got)
			}
		})
	}
}

func TestActionByNonAssignee(t *testing.T) {
	h := newHarness(t)
	id := h.toApproval()
	h.click(xiaohua, action(t, h.lastCard(xiaoming), domain.ActionApprove))

	mustContain(t, h.lastText(xiaohua), "只有承辦人", domain.ShortID(id))
	if s := h.task(id).Status; s != domain.StatusWaitingApproval {
		t.Fatalf("status = %s", s)
	}
	if n := countOf(h.eventTypes(id), domain.TaskEventActionReceived); n != 0 {
		t.Fatalf("a foreign click was recorded %d times", n)
	}
}

func TestActionOnUnknownTask(t *testing.T) {
	h := newHarness(t)
	h.click(xiaoming, domain.CardAction{Type: domain.ActionApprove, TaskID: "no-such-task", Revision: 1})
	mustContain(t, h.lastText(xiaoming), "找不到")
}

func TestUnknownSenderGetsTheirID(t *testing.T) {
	h := newHarness(t)
	ev := h.textEvent("mock-stranger", "哈囉")
	ev.ReplyToken = "rt-1"
	h.handle(ev)
	msgs := h.mock.Messages("mock-stranger")
	if len(msgs) != 1 || msgs[0].Message.ReplyToken != "rt-1" {
		t.Fatalf("messages = %+v", msgs)
	}
	mustContain(t, msgs[0].Text, "mock-stranger", "尚未綁定", "管理員")
	if len(h.sup.planCalls()) != 0 {
		t.Fatal("an unknown sender reached the supervisor agent")
	}
}

func TestFollowAndUnsupported(t *testing.T) {
	h := newHarness(t)
	h.handle(domain.IncomingEvent{ID: "f1", ExternalUserID: boss, Kind: domain.EventFollow})
	h.handle(domain.IncomingEvent{ID: "f2", ExternalUserID: xiaoming, Kind: domain.EventFollow})
	bossWelcome, staffWelcome := h.lastText(boss), h.lastText(xiaoming)
	mustContain(t, bossWelcome, "林志豪", "交辦")
	mustContain(t, staffWelcome, "王小明", "審批卡片")
	if bossWelcome == staffWelcome {
		t.Error("welcome does not depend on the role")
	}

	h.handle(domain.IncomingEvent{ID: "u1", ExternalUserID: xiaoming, Kind: domain.EventUnsupported, Notice: "語音辨識失敗，請再說一次"})
	if got := h.lastText(xiaoming); got != "語音辨識失敗，請再說一次" {
		t.Errorf("notice = %q", got)
	}
	h.handle(domain.IncomingEvent{ID: "u2", ExternalUserID: xiaoming, Kind: domain.EventUnsupported})
	if got := h.lastText(xiaoming); got != msgUnsupportedDefault {
		t.Errorf("default notice = %q", got)
	}
	h.handle(domain.IncomingEvent{ID: "u3", ExternalUserID: xiaoming, Kind: domain.EventAction})
	if got := h.lastText(xiaoming); got != msgUnsupportedDefault {
		t.Errorf("action without payload = %q", got)
	}
	h.handle(domain.IncomingEvent{ID: "u4", ExternalUserID: boss, Kind: domain.EventText, Text: "   "})
	if got := h.lastText(boss); got != msgNoFeedbackAwaited(nil) {
		t.Errorf("blank text = %q", got)
	}
	if len(h.sup.planCalls()) != 0 || len(h.bossTasks()) != 0 {
		t.Fatal("non-text events dispatched work")
	}
}

func TestStaffStrayText(t *testing.T) {
	h := newHarness(t)
	h.say(xiaoming, "幫我叫小華查報價")
	first := h.lastText(xiaoming)
	mustContain(t, first, "主管交辦")
	if strings.Contains(first, "等待您審批") {
		t.Errorf("guidance lists tasks that do not exist: %q", first)
	}

	id := h.toApproval()
	h.say(xiaoming, "請問進度？")
	mustContain(t, h.lastText(xiaoming), "等待您審批", domain.ShortID(id), demoTitle, "第 1 版")
	if len(h.sup.planCalls()) != 1 { // only the boss's dispatch
		t.Fatal("staff text reached the supervisor agent")
	}
}

func TestSupervisorPlanOutcomes(t *testing.T) {
	t.Run("no dispatch passes the reply through", func(t *testing.T) {
		h := newHarness(t)
		h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
			return &ports.SupervisorPlan{Reply: "今天天氣晴朗。"}, nil
		})
		h.say(boss, "今天天氣如何？")
		if got := h.lastText(boss); got != "今天天氣晴朗。" {
			t.Fatalf("reply = %q", got)
		}
		if len(h.bossTasks()) != 0 || h.bus.pending() != 0 {
			t.Fatal("something was dispatched")
		}
	})
	t.Run("empty plan gets a default answer", func(t *testing.T) {
		h := newHarness(t)
		h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) { return nil, nil })
		h.say(boss, "嗯")
		if got := h.lastText(boss); got != msgNothingToDispatch {
			t.Fatalf("reply = %q", got)
		}
	})
	t.Run("two assignees and an agent reply", func(t *testing.T) {
		h := newHarness(t)
		h.sup.setPlan(func(in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
			p, _ := dispatchTo(demodata.EmpXiaoming, demodata.EmpMeiling)(in)
			p.Reply = "另外提醒：週五要結帳。"
			return p, nil
		})
		ev := h.textEvent(boss, "小明整理報價，美玲確認帳款")
		h.handle(ev)
		tasks := h.bossTasks()
		if len(tasks) != 2 {
			t.Fatalf("tasks = %d", len(tasks))
		}
		keys := map[string]string{}
		for _, task := range tasks {
			keys[task.AssigneeID] = task.DedupKey
		}
		if keys[demodata.EmpXiaoming] != "mock:"+ev.ID+":"+demodata.EmpXiaoming+":0" ||
			keys[demodata.EmpMeiling] != "mock:"+ev.ID+":"+demodata.EmpMeiling+":0" {
			t.Fatalf("dedup keys = %v", keys)
		}
		msgs := h.mock.Messages(boss)
		if len(msgs) != 1 {
			t.Fatalf("boss got %d messages, want one acknowledgement", len(msgs))
		}
		mustContain(t, msgs[0].Text, "已交辦給王小明的助理處理", "已交辦給張美玲的助理處理",
			domain.ShortID(tasks[0].ID), domain.ShortID(tasks[1].ID), "另外提醒：週五要結帳。")
		if n := len(h.bus.history(ports.TopicTaskAdvance)); n != 2 {
			t.Fatalf("advance messages = %d", n)
		}
		h.drain()
		if len(h.cards(xiaoming)) != 1 || len(h.cards(demodata.MockMeiling)) != 1 {
			t.Fatal("each assignee should get one card")
		}
	})
	t.Run("assignee outside the team is skipped", func(t *testing.T) {
		h := newHarness(t)
		h.sup.setPlan(dispatchTo("emp-ghost", demodata.EmpXiaohua))
		h.say(boss, "交辦")
		tasks := h.bossTasks()
		if len(tasks) != 1 || tasks[0].AssigneeID != demodata.EmpXiaohua {
			t.Fatalf("tasks = %+v", tasks)
		}
	})
	t.Run("failing plan apologises", func(t *testing.T) {
		h := newHarness(t)
		h.sup.setPlan(func(ports.SupervisorInput) (*ports.SupervisorPlan, error) {
			return nil, errTest
		})
		h.say(boss, demoRequest) // HandleIncoming returns nil
		if got := h.lastText(boss); got != msgPlanFailed {
			t.Fatalf("reply = %q", got)
		}
		if len(h.bossTasks()) != 0 {
			t.Fatal("task created despite a failed plan")
		}
	})
	t.Run("recent tasks are shown to the agent", func(t *testing.T) {
		h := newHarnessWith(t, Config{RecentTasks: 2})
		for range 3 {
			h.dispatch()
			h.clock.Advance(1)
		}
		h.say(boss, "進度如何？")
		calls := h.sup.planCalls()
		last := calls[len(calls)-1]
		if len(last.RecentTasks) != 2 {
			t.Fatalf("recent tasks = %d, want 2", len(last.RecentTasks))
		}
	})
}

func TestManagerDispatchesToOwnTeam(t *testing.T) {
	h := newHarness(t)
	h.sup.setPlan(dispatchTo(demodata.EmpAjie))
	h.say(demodata.MockMeiling, "阿傑對一下帳")
	in := h.sup.planCalls()[0]
	if len(in.Team) != 1 || in.Team[0].ID != demodata.EmpAjie {
		t.Fatalf("manager's team = %+v", in.Team)
	}
	mustContain(t, h.lastText(demodata.MockMeiling), "已交辦給李志傑的助理處理")
}

func TestRedeliveredBossEventCreatesOneTask(t *testing.T) {
	h := newHarness(t)
	ev := h.textEvent(boss, demoRequest)
	h.handle(ev)
	h.handle(ev)
	tasks := h.bossTasks()
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(tasks))
	}
	if n := countOf(h.eventTypes(tasks[0].ID), domain.TaskEventCreated); n != 1 {
		t.Fatalf("created events = %d", n)
	}
	texts := h.texts(boss)
	if len(texts) != 2 || texts[0] != texts[1] {
		t.Fatalf("acknowledgements differ: %q", texts)
	}
	h.drain()
	if n := len(h.cards(xiaoming)); n != 1 {
		t.Fatalf("cards = %d, want 1", n)
	}
}

func TestFeedbackTextPrecedesDispatch(t *testing.T) {
	// A manager who is also an assignee: her typed feedback must not be
	// mistaken for a new dispatch.
	h := newHarness(t)
	h.sup.setPlan(dispatchTo(demodata.EmpMeiling))
	h.dispatch()
	h.drain()
	card := h.lastCard(demodata.MockMeiling)
	h.click(demodata.MockMeiling, action(t, card, domain.ActionReject))
	h.say(demodata.MockMeiling, demoFeedback)
	if n := len(h.sup.planCalls()); n != 1 {
		t.Fatalf("plan calls = %d, want only the boss's", n)
	}
	if s := h.task(card.TaskID).Status; s != domain.StatusRevising {
		t.Fatalf("status = %s", s)
	}
}

func TestFailedReplyIsNotAnError(t *testing.T) {
	h := newHarness(t)
	h.mock.FailNext(1, errTest)
	h.say(boss, demoRequest) // the acknowledgement fails; the dispatch stands
	if len(h.bossTasks()) != 1 || len(h.mock.Messages(boss)) != 0 {
		t.Fatal("dispatch should survive a failed acknowledgement")
	}
}

func TestLostAdvanceAfterApprovalIsLeftToTheReconciler(t *testing.T) {
	h := newHarnessWith(t, Config{ReconcileGrace: time.Second})
	id := h.toApproval()
	h.bus.failNext(1, ports.ErrBusFull)
	h.click(xiaoming, action(t, h.lastCard(xiaoming), domain.ActionApprove))
	mustContain(t, h.lastText(xiaoming), "已收到您的核准")
	if s := h.task(id).Status; s != domain.StatusApproved || h.bus.pending() != 0 {
		t.Fatalf("status %s pending %d", s, h.bus.pending())
	}
	h.clock.Advance(time.Second)
	if n, err := h.o.Reconcile(h.ctx); err != nil || n != 1 {
		t.Fatalf("reconcile: %d %v", n, err)
	}
	h.drain()
	if s := h.task(id).Status; s != domain.StatusCompleted {
		t.Fatalf("status = %s", s)
	}
}

// brokenDirectory fails every identity lookup, like an unreachable database.
type brokenDirectory struct{ ports.EmployeeRepository }

func (brokenDirectory) FindByIdentity(context.Context, domain.ChannelType, string) (*domain.Employee, error) {
	return nil, errTest
}

func TestRepositoryFailureIsReturnedForRedelivery(t *testing.T) {
	h := newHarness(t)
	o, err := New(Config{}, Deps{
		Tasks: h.store.Tasks, Employees: brokenDirectory{h.store.Employees}, Inbox: h.store.Inbox,
		Conversations: h.store.Conversations,
		Channels:      h.channels, Bus: h.bus, Supervisor: h.sup, Employee: h.agent, Tools: h.tools, Clock: h.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = o.HandleIncoming(h.ctx, h.textEvent(boss, demoRequest))
	if !errors.Is(err, errTest) {
		t.Fatalf("err = %v", err)
	}
	if len(h.mock.All()) != 0 {
		t.Fatal("replied despite an infrastructure failure")
	}
}
