package sanitize

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

func TestJSON(t *testing.T) {
	cases := []struct {
		name, in, want string
		// same reports that the input must come back untouched.
		same bool
	}{
		{name: "Empty", in: "", want: "", same: true},
		{name: "Clean", in: `{"b": 1, "a": "王小明"}`, want: `{"b": 1, "a": "王小明"}`, same: true},
		{name: "HarmlessEscapes", in: `{"s":"a=b\n"}`, want: `{"s":"a=b\n"}`, same: true},
		{name: "EscapedNUL", in: `{"t":"會議\u0000","n":1.50,"big":12345678901234567890}`,
			want: `{"big":12345678901234567890,"n":1.50,"t":"會議"}`},
		{name: "EscapedNULInKey", in: `{"k\u0000":["x\u0000y",null,true]}`, want: `{"k":["xy",null,true]}`},
		{name: "UpperCaseEscape", in: `["😀","\ud800"]`, want: `["😀","` + "�" + `"]`},
		{name: "RawNULAndInvalidUTF8", in: "{\"t\":\"a\x00b\xffc\"}", want: `{"t":"abc"}`},
		{name: "NotJSON", in: "not json \\u0000 \x00", want: `not json \u0000 `},
		{name: "TrailingData", in: `{"a":"\u0000"} {}`, want: `{"a":"\u0000"} {}`},
		{name: "HTMLIsNotEscaped", in: `{"s":"<b>\u0000&</b>"}`, want: `{"s":"<b>&</b>"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := json.RawMessage(c.in)
			got := JSON(in)
			if string(got) != c.want {
				t.Fatalf("JSON(%q) = %q, want %q", c.in, got, c.want)
			}
			if string(in) != c.in {
				t.Fatalf("JSON modified its input to %q", in)
			}
			if c.same && len(in) > 0 && &got[0] != &in[0] {
				t.Fatal("a clean document was copied")
			}
		})
	}
}

func TestEvent(t *testing.T) {
	in := domain.IncomingEvent{
		ID: "e\x001", Channel: "li\x00ne", ExternalUserID: "U\xff1", Kind: domain.EventAction,
		Text: "a\x00b", Notice: "n\xfe", ReplyToken: "r\x00",
		Action: &domain.CardAction{Type: domain.ActionReject, TaskID: "t\x00", Revision: 2, Label: "退\x00回", Comment: "改\xff期"},
	}
	got := Event(in)
	want := domain.IncomingEvent{
		ID: "e1", Channel: "line", ExternalUserID: "U1", Kind: domain.EventAction,
		Text: "ab", Notice: "n", ReplyToken: "r",
		Action: &domain.CardAction{Type: domain.ActionReject, TaskID: "t", Revision: 2, Label: "退回", Comment: "改期"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Event = %+v (%+v), want %+v (%+v)", got, got.Action, want, want.Action)
	}
	if in.Action.Comment != "改\xff期" || in.Text != "a\x00b" {
		t.Fatal("Event modified its input")
	}
}

func TestTaskCleansEveryTextAndCopies(t *testing.T) {
	now := time.Date(2026, time.December, 8, 10, 0, 0, 0, time.UTC)
	const dirty, clean = "x\x00\xffy", "xy"
	in := &domain.Task{
		ID: "id", DedupKey: dirty, Title: dirty, Instructions: dirty, OriginalRequest: dirty, FailureReason: dirty,
		Draft: &domain.Draft{
			Summary: dirty, Notes: dirty,
			Sections:         []domain.CardSection{{Title: dirty, Items: []string{dirty}}},
			Meeting:          &domain.MeetingProposal{Title: dirty, Attendees: []string{dirty}, Location: dirty, Agenda: dirty},
			AlternativeSlots: []domain.TimeSlot{{Start: now, End: now}},
			PlannedActions: []domain.PlannedAction{{Tool: dirty, Description: dirty,
				Arguments: json.RawMessage(`{"a":"\u0000"}`)}},
		},
		Feedback: []domain.Feedback{{Revision: 1, Text: dirty, At: now, Source: domain.FeedbackFromSystem}},
		Transcript: []domain.ChatMessage{{Role: domain.ChatRoleAssistant, Content: dirty, Name: dirty, ToolCallID: dirty,
			ToolCalls: []domain.ToolCall{{ID: dirty, Name: dirty, Arguments: dirty, Extra: json.RawMessage(`{"s":"\u0000"}`)}}}},
		Result: &domain.TaskResult{Actions: []domain.ActionResult{{Tool: dirty, Summary: dirty,
			Output: json.RawMessage(`["\u0000"]`), ExecutedAt: now}}},
		DeliveryFailures: 2, CreatedAt: now,
	}
	got := Task(in)
	want := &domain.Task{
		ID: "id", DedupKey: clean, Title: clean, Instructions: clean, OriginalRequest: clean, FailureReason: clean,
		Draft: &domain.Draft{
			Summary: clean, Notes: clean,
			Sections:         []domain.CardSection{{Title: clean, Items: []string{clean}}},
			Meeting:          &domain.MeetingProposal{Title: clean, Attendees: []string{clean}, Location: clean, Agenda: clean},
			AlternativeSlots: []domain.TimeSlot{{Start: now, End: now}},
			PlannedActions: []domain.PlannedAction{{Tool: clean, Description: clean,
				Arguments: json.RawMessage(`{"a":""}`)}},
		},
		Feedback: []domain.Feedback{{Revision: 1, Text: clean, At: now, Source: domain.FeedbackFromSystem}},
		Transcript: []domain.ChatMessage{{Role: domain.ChatRoleAssistant, Content: clean, Name: clean, ToolCallID: clean,
			ToolCalls: []domain.ToolCall{{ID: clean, Name: clean, Arguments: clean, Extra: json.RawMessage(`{"s":""}`)}}}},
		Result: &domain.TaskResult{Actions: []domain.ActionResult{{Tool: clean, Summary: clean,
			Output: json.RawMessage(`[""]`), ExecutedAt: now}}},
		DeliveryFailures: 2, CreatedAt: now,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Task =\n%+v\nwant\n%+v", got, want)
	}
	if in.Title != dirty || in.Draft.Sections[0].Items[0] != dirty || in.Feedback[0].Text != dirty ||
		in.Transcript[0].ToolCalls[0].Name != dirty || in.Result.Actions[0].Summary != dirty {
		t.Fatal("Task modified its input")
	}
	got.Draft.AlternativeSlots[0].Start = time.Time{}
	if in.Draft.AlternativeSlots[0].Start.IsZero() {
		t.Fatal("Task shares the alternative slots with its input")
	}
}

func TestNilAndEmpty(t *testing.T) {
	if Draft(nil) != nil || Result(nil) != nil || Transcript(nil) != nil || FeedbackList(nil) != nil || Texts(nil) != nil {
		t.Fatal("nil did not stay nil")
	}
	if got := TaskEvent(domain.TaskEvent{Type: "t\x00", Actor: "a\xff"}); got.Type != "t" || got.Actor != "a" || got.Payload != nil {
		t.Fatalf("TaskEvent = %+v", got)
	}
	m := Meeting(domain.Meeting{Title: "m\x00", Attendees: []string{"a\x00"}, IdempotencyKey: "k\x00", TaskID: "t\xff"})
	if m.Title != "m" || m.Attendees[0] != "a" || m.IdempotencyKey != "k" || m.TaskID != "t" {
		t.Fatalf("Meeting = %+v", m)
	}
}
