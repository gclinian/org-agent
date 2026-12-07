package storagetest

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// poison is user or model text that PostgreSQL cannot store as it is (a NUL
// character, or invalid UTF-8) and the text every backend must store
// instead: domain.CleanText of it.
type poison struct {
	name, raw, clean string
	// stray is one offending character or byte on its own.
	stray string
}

var poisons = []poison{
	{"NUL", "請小明\x00準備報價", "請小明準備報價", "\x00"},
	{"InvalidUTF8", "改成\xff\xfe下週四\xc3", "改成下週四", "\xff"},
}

// runUnstorableText specifies that text no backend can take as it is never
// makes one backend fail where another succeeds: every backend stores it
// cleaned by domain.CleanText, so all of them return the same.
func runUnstorableText(t *testing.T, factory Factory) {
	for _, p := range poisons {
		t.Run(p.name, func(t *testing.T) { runPoison(t, factory, p) })
	}

	t.Run("JSONEscapes", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusWaitingApproval, Today)
		task.Revision = 1
		task.Draft = &domain.Draft{Summary: "草稿", PlannedActions: []domain.PlannedAction{{
			Tool:      "calendar_create_meeting",
			Arguments: json.RawMessage(`{"title":"會議\u0000","attendees":["王\u0000小明"],"n":1.50,"ok":true}`),
		}}}
		task.Transcript = []domain.ChatMessage{{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{{
			ID: "c1", Name: "crm_search_quotes", Arguments: `{"customer_name":"大安"}`,
			Extra: json.RawMessage(`{"sig":"x\ud800y","k\u0000":"v"}`),
		}}}}
		mustCreate(t, b, task)
		got := mustGet(t, b, task.ID)
		if args := got.Draft.PlannedActions[0].Arguments; !jsonEqual(args, json.RawMessage(`{"title":"會議","attendees":["王小明"],"n":1.5,"ok":true}`)) {
			t.Errorf("planned action arguments = %s", args)
		}
		// A lone surrogate becomes U+FFFD, as Go decodes it.
		if extra := got.Transcript[0].ToolCalls[0].Extra; !jsonEqual(extra, json.RawMessage(`{"sig":"x�y","k":"v"}`)) {
			t.Errorf("tool call extra = %s", extra)
		}

		out, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusCompleted, Now: Today,
			Patch: ports.TaskPatch{Result: &domain.TaskResult{Actions: []domain.ActionResult{{
				Tool: "calendar_create_meeting", Summary: "已建立", Output: json.RawMessage("{\"m\":\"a\\u0000b\xff\"}"), ExecutedAt: Today,
			}}}},
			Event: &domain.TaskEvent{Type: domain.TaskEventStatusChanged, Actor: domain.ActorSystem,
				Payload: json.RawMessage(`{"note":"\u0000結案"}`)},
		})
		if err != nil {
			t.Fatalf("Transition with escaped NULs: %v", err)
		}
		if o := out.Result.Actions[0].Output; !jsonEqual(o, json.RawMessage(`{"m":"ab"}`)) {
			t.Errorf("action output = %s", o)
		}
		if err := b.Tasks.AppendEvent(t.Context(), domain.TaskEvent{
			TaskID: task.ID, Type: domain.TaskEventNotified, Actor: domain.ActorSystem, CreatedAt: Today.Add(time.Second),
			Payload: json.RawMessage("{\"to\":\"boss\x00\",\"bad\":\"\xfe\"}"),
		}); err != nil {
			t.Fatalf("AppendEvent with NUL and invalid UTF-8 in the payload: %v", err)
		}
		events, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil || len(events) != 2 {
			t.Fatalf("ListEvents = %d events, %v; want 2", len(events), err)
		}
		if !jsonEqual(events[0].Payload, json.RawMessage(`{"note":"結案"}`)) ||
			!jsonEqual(events[1].Payload, json.RawMessage(`{"to":"boss","bad":""}`)) {
			t.Errorf("event payloads = %s / %s", events[0].Payload, events[1].Payload)
		}
	})
}

func runPoison(t *testing.T, factory Factory, p poison) {
	t.Run("InboxEvent", func(t *testing.T) {
		b := factory(t)
		events := []domain.IncomingEvent{
			{ID: "evt-text", Channel: domain.ChannelLINE, ExternalUserID: "U-boss", Kind: domain.EventText,
				Text: p.raw, OccurredAt: Today},
			{ID: "evt-notice", Channel: domain.ChannelMock, ExternalUserID: "mock-boss", Kind: domain.EventUnsupported,
				Notice: p.raw, OccurredAt: Today},
			{ID: "evt-action", Channel: domain.ChannelLINE, ExternalUserID: "U-xiaoming", Kind: domain.EventAction,
				Action:     &domain.CardAction{Type: domain.ActionReject, TaskID: domain.NewID(), Revision: 1, Comment: p.raw},
				OccurredAt: Today},
			// The ID itself (a platform's, or one a mock client chose).
			{ID: "evt-id-" + p.raw, Channel: domain.ChannelMock, ExternalUserID: "mock-boss", Kind: domain.EventText,
				Text: "ok", OccurredAt: Today},
		}
		for i, ev := range events {
			first, err := b.Inbox.Record(t.Context(), ev, Today.Add(time.Duration(i)*time.Second))
			if err != nil || !first {
				t.Fatalf("Record(%q) = %v, %v; want stored", ev.ID, first, err)
			}
		}
		got, err := b.Inbox.ClaimStale(t.Context(), Today.Add(time.Hour), time.Minute, 0)
		if err != nil || len(got) != len(events) {
			t.Fatalf("ClaimStale = %d events, %v; want %d", len(got), err, len(events))
		}
		for i, ev := range events {
			want := ev.Sanitized()
			want.ID = domain.CleanText(want.ID)
			if !eventEqual(got[i].Event, want) {
				t.Errorf("event %q came back as\n%s\nwant\n%s", ev.ID, dump(got[i].Event), dump(want))
			}
		}
		if got[0].Event.Text != p.clean || got[1].Event.Notice != p.clean || got[2].Event.Action.Comment != p.clean {
			t.Errorf("cleaned text = %q / %q / %q, want %q", got[0].Event.Text, got[1].Event.Notice, got[2].Event.Action.Comment, p.clean)
		}

		// The event is found under its original ID and its cleaned one.
		idEvent := events[3]
		if first, err := b.Inbox.Record(t.Context(), domain.IncomingEvent{
			ID: domain.CleanText(idEvent.ID), Channel: idEvent.Channel, Kind: domain.EventText,
		}, Today.Add(2*time.Hour)); err != nil || first {
			t.Fatalf("Record(cleaned ID) = %v, %v; want a duplicate", first, err)
		}
		if err := b.Inbox.MarkProcessed(t.Context(), idEvent.Channel, idEvent.ID, Today.Add(2*time.Hour)); err != nil {
			t.Fatalf("MarkProcessed(original ID): %v", err)
		}
		if proceed, err := b.Inbox.StartProcessing(t.Context(), idEvent.Channel, domain.CleanText(idEvent.ID), 1, Today.Add(2*time.Hour), time.Minute); err != nil || proceed {
			t.Fatalf("StartProcessing(processed) = %v, %v; want false", proceed, err)
		}
		if err := b.Inbox.Release(t.Context(), idEvent.Channel, idEvent.ID); err != nil {
			t.Fatalf("Release(original ID): %v", err)
		}
		if err := b.Inbox.StopProcessing(t.Context(), idEvent.Channel, idEvent.ID, 1); err != nil {
			t.Fatalf("StopProcessing(original ID): %v", err)
		}
	})

	t.Run("ConversationTurn", func(t *testing.T) {
		b := factory(t)
		if err := b.Conversations.AppendTurns(t.Context(),
			turn(demodata.EmpBoss, domain.ChatRoleUser, p.raw, Today),
			turn(demodata.EmpBoss, domain.ChatRoleAssistant, "收到："+p.raw, Today),
		); err != nil {
			t.Fatalf("AppendTurns: %v", err)
		}
		got, err := b.Conversations.RecentTurns(t.Context(), demodata.EmpBoss, time.Time{}, 0)
		if err != nil || len(got) != 2 || got[0].Content != p.clean || got[1].Content != "收到："+p.clean {
			t.Fatalf("RecentTurns = %s, %v; want %q", dump(got), err, p.clean)
		}
	})

	t.Run("TaskFeedback", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusRevisionRequested, Today)
		task.Revision = 1
		mustCreate(t, b, task)
		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusRevisionRequested}, To: domain.StatusRevising,
			Now: Today.Add(time.Minute),
			Patch: ports.TaskPatch{AppendFeedback: &domain.Feedback{
				Revision: 1, Text: p.raw, At: Today.Add(time.Minute),
			}},
			Event: &domain.TaskEvent{Type: domain.TaskEventFeedbackReceived, Actor: demodata.EmpXiaoming,
				Payload: rawJSON("text", p.raw)},
		})
		if err != nil {
			t.Fatalf("Transition with feedback %q: %v", p.raw, err)
		}
		want := []domain.Feedback{{Revision: 1, Text: p.clean, At: Today.Add(time.Minute)}}
		if !feedbackEqual(got.Feedback, want) || !feedbackEqual(mustGet(t, b, task.ID).Feedback, want) {
			t.Fatalf("feedback = %s, want %s", dump(got.Feedback), dump(want))
		}
		events, err := b.Tasks.ListEvents(t.Context(), task.ID)
		if err != nil || len(events) != 1 || !jsonEqual(events[0].Payload, rawJSON("text", p.clean)) {
			t.Fatalf("events = %s, %v", dump(events), err)
		}
	})

	t.Run("TaskText", func(t *testing.T) {
		b := factory(t)
		task := newTask(domain.StatusInProgress, Today)
		task.DedupKey = "mock:evt-" + p.raw + ":0"
		task.Title = p.raw
		task.Instructions = "請處理：" + p.raw
		task.OriginalRequest = p.raw
		task.Attempt = 1
		task.LeaseExpiresAt = ptr(Today.Add(time.Minute))
		task.Transcript = []domain.ChatMessage{
			{Role: domain.ChatRoleUser, Content: p.raw},
			{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{{ID: "c1", Name: "crm_search_quotes",
				Arguments: `{"customer_name":"` + p.raw + `"}`}}},
		}
		mustCreate(t, b, task)
		want := *task
		want.DedupKey = "mock:evt-" + p.clean + ":0"
		want.Title, want.Instructions, want.OriginalRequest = p.clean, "請處理："+p.clean, p.clean
		want.Transcript = []domain.ChatMessage{
			{Role: domain.ChatRoleUser, Content: p.clean},
			{Role: domain.ChatRoleAssistant, ToolCalls: []domain.ToolCall{{ID: "c1", Name: "crm_search_quotes",
				Arguments: `{"customer_name":"` + p.clean + `"}`}}},
		}
		assertTask(t, &want, task) // Create writes the stored values back
		assertTask(t, &want, mustGet(t, b, task.ID))

		// A redelivery of the same request finds the task by its dedup key.
		dup := newTask(domain.StatusDispatched, Today)
		dup.DedupKey = "mock:evt-" + p.raw + ":0"
		if created, err := b.Tasks.Create(t.Context(), dup); err != nil || created || dup.ID != task.ID {
			t.Fatalf("Create(duplicate) = %v, %v (id %s); want task %s", created, err, dup.ID, task.ID)
		}

		draft := &domain.Draft{
			Summary:  p.raw,
			Sections: []domain.CardSection{{Title: p.raw, Items: []string{p.raw, "ok"}}},
			Meeting: &domain.MeetingProposal{Title: p.raw, Start: Today, End: Today.Add(time.Hour),
				Attendees: []string{p.raw}, Location: p.raw, Agenda: p.raw},
			Notes:          p.raw,
			PlannedActions: []domain.PlannedAction{{Tool: "calendar_create_meeting", Description: p.raw, Arguments: rawJSON("title", p.raw)}},
		}
		got, err := b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusInProgress}, To: domain.StatusWaitingApproval,
			Now: Today.Add(time.Minute),
			Patch: ports.TaskPatch{Draft: draft, BumpRevision: true, SetTranscript: true,
				Transcript: []domain.ChatMessage{{Role: domain.ChatRoleAssistant, Content: p.raw}}},
		})
		if err != nil {
			t.Fatalf("Transition with a draft: %v", err)
		}
		wantDraft := &domain.Draft{
			Summary:  p.clean,
			Sections: []domain.CardSection{{Title: p.clean, Items: []string{p.clean, "ok"}}},
			Meeting: &domain.MeetingProposal{Title: p.clean, Start: Today, End: Today.Add(time.Hour),
				Attendees: []string{p.clean}, Location: p.clean, Agenda: p.clean},
			Notes:          p.clean,
			PlannedActions: []domain.PlannedAction{{Tool: "calendar_create_meeting", Description: p.clean, Arguments: rawJSON("title", p.clean)}},
		}
		if !draftEqual(got.Draft, wantDraft) {
			t.Errorf("draft = %s\nwant %s", dump(got.Draft), dump(wantDraft))
		}
		if !transcriptEqual(got.Transcript, []domain.ChatMessage{{Role: domain.ChatRoleAssistant, Content: p.clean}}) {
			t.Errorf("transcript = %s", dump(got.Transcript))
		}

		got, err = b.Tasks.Transition(t.Context(), ports.TaskTransition{
			TaskID: task.ID, From: []domain.TaskStatus{domain.StatusWaitingApproval}, To: domain.StatusFailed,
			Now:   Today.Add(2 * time.Minute),
			Patch: ports.TaskPatch{FailureReason: ptr(p.raw)},
		})
		if err != nil {
			t.Fatalf("Transition with a failure reason: %v", err)
		}
		if got.FailureReason != p.clean || mustGet(t, b, task.ID).FailureReason != p.clean {
			t.Errorf("failure reason = %q, want %q", got.FailureReason, p.clean)
		}
	})

	t.Run("Meeting", func(t *testing.T) {
		b := factory(t)
		start := demodata.At(demodata.NextWeekStart(Today).AddDate(0, 0, 4), "16:00")
		m, created, err := b.Calendar.CreateMeeting(t.Context(), domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: p.raw, Start: start, End: start.Add(time.Hour),
			Attendees: []string{p.raw}, Location: p.raw, Agenda: p.raw, IdempotencyKey: "task:" + p.raw,
		})
		if err != nil || !created {
			t.Fatalf("CreateMeeting = %v, %v", created, err)
		}
		if m.Title != p.clean || m.Location != p.clean || m.Agenda != p.clean || !stringsEqual(m.Attendees, []string{p.clean}) {
			t.Fatalf("meeting = %s", dump(m))
		}
		again, created, err := b.Calendar.CreateMeeting(t.Context(), domain.Meeting{
			OwnerID: demodata.EmpXiaoming, Title: "retry", Start: start, End: start.Add(time.Hour),
			IdempotencyKey: "task:" + p.raw,
		})
		if err != nil || created || again.ID != m.ID {
			t.Fatalf("CreateMeeting(retry) = %v, %v (id %s); want meeting %s", created, err, again.ID, m.ID)
		}
	})

	t.Run("QuoteSearch", func(t *testing.T) {
		b := factory(t)
		plain, err := b.CRM.SearchQuotes(t.Context(), domain.QuoteQuery{Customer: "大安科技"})
		if err != nil || len(plain) == 0 {
			t.Fatalf("SearchQuotes(大安科技) = %d, %v", len(plain), err)
		}
		dirty := "大安" + p.stray + "科技"
		got, err := b.CRM.SearchQuotes(t.Context(), domain.QuoteQuery{Customer: dirty})
		if err != nil || len(got) != len(plain) {
			t.Fatalf("SearchQuotes(%q) = %d quotes, %v; want %d", dirty, len(got), err, len(plain))
		}
	})
}

// rawJSON spells {"key":"value"} with value copied byte for byte, the way a
// model's tool arguments or a provider's metadata may arrive (json.Marshal
// would already have replaced invalid UTF-8). key and value must not need
// escaping.
func rawJSON(key, value string) json.RawMessage {
	return json.RawMessage(`{"` + key + `":"` + value + `"}`)
}
