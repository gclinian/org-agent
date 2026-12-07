package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func slot(start, end time.Time) domain.TimeSlot { return domain.TimeSlot{Start: start, End: end} }

func starts(slots []domain.TimeSlot) []string {
	out := make([]string, 0, len(slots))
	for _, s := range slots {
		out = append(out, s.Start.In(taipei).Format("01-02 15:04")+"-"+s.End.In(taipei).Format("15:04"))
	}
	return out
}

func TestFindFreeSlots(t *testing.T) {
	wed := at(2026, 12, 16, 0, 0) // a Wednesday
	exampleBusy := []domain.TimeSlot{
		slot(at(2026, 12, 16, 10, 0), at(2026, 12, 16, 11, 30)),
		slot(at(2026, 12, 16, 13, 0), at(2026, 12, 16, 14, 0)),
		slot(at(2026, 12, 16, 16, 0), at(2026, 12, 16, 17, 0)),
	}
	tests := []struct {
		name      string
		busy      []domain.TimeSlot
		from, to  time.Time
		part      string
		duration  time.Duration
		notBefore time.Time
		want      []string
	}{
		{
			name: "worked example: afternoon, 60 minutes",
			busy: exampleBusy, from: wed, to: wed, part: ports.PartOfDayAfternoon, duration: time.Hour,
			// 15:30–16:30 overlaps the 16:00 meeting and must not qualify.
			want: []string{"12-16 14:00-15:00", "12-16 14:30-15:30", "12-16 15:00-16:00", "12-16 17:00-18:00"},
		},
		{
			name: "morning after a 09:00–10:00 meeting",
			busy: []domain.TimeSlot{slot(at(2026, 12, 16, 9, 0), at(2026, 12, 16, 10, 0))},
			from: wed, to: wed, part: ports.PartOfDayMorning, duration: time.Hour,
			want: []string{"12-16 10:00-11:00", "12-16 10:30-11:30", "12-16 11:00-12:00"},
		},
		{
			name: "any never spans lunch",
			from: wed, to: wed, part: ports.PartOfDayAny, duration: 2 * time.Hour,
			want: []string{
				"12-16 09:00-11:00", "12-16 09:30-11:30", "12-16 10:00-12:00",
				"12-16 13:00-15:00", "12-16 13:30-15:30", "12-16 14:00-16:00",
				"12-16 14:30-16:30", "12-16 15:00-17:00", "12-16 15:30-17:30", "12-16 16:00-18:00",
			},
		},
		{
			name: "empty part of day means any",
			busy: []domain.TimeSlot{slot(at(2026, 12, 16, 9, 0), at(2026, 12, 16, 17, 0))},
			from: wed, to: wed, part: "", duration: time.Hour,
			want: []string{"12-16 17:00-18:00"},
		},
		{
			name: "notBefore skips past candidates",
			busy: exampleBusy, from: wed, to: wed, part: ports.PartOfDayAfternoon, duration: time.Hour,
			notBefore: at(2026, 12, 16, 14, 10),
			want:      []string{"12-16 14:30-15:30", "12-16 15:00-16:00", "12-16 17:00-18:00"},
		},
		{
			name: "notBefore exactly on a candidate skips it",
			from: wed, to: wed, part: ports.PartOfDayAfternoon, duration: 4 * time.Hour,
			notBefore: at(2026, 12, 16, 13, 30),
			want:      []string{"12-16 14:00-18:00"},
		},
		{
			name: "weekend is skipped",
			from: at(2026, 12, 18, 0, 0), to: at(2026, 12, 21, 0, 0), part: ports.PartOfDayMorning, duration: 3 * time.Hour,
			want: []string{"12-18 09:00-12:00", "12-21 09:00-12:00"},
		},
		{
			name: "weekend only",
			from: at(2026, 12, 19, 0, 0), to: at(2026, 12, 20, 0, 0), part: ports.PartOfDayAny, duration: time.Hour,
			want: []string{},
		},
		{
			name: "back-to-back with busy is fine; partial overlap is not",
			busy: []domain.TimeSlot{slot(at(2026, 12, 16, 9, 45), at(2026, 12, 16, 10, 0)), slot(at(2026, 12, 16, 11, 0), at(2026, 12, 16, 11, 1))},
			from: wed, to: wed, part: ports.PartOfDayMorning, duration: time.Hour,
			want: []string{"12-16 10:00-11:00"},
		},
		{
			name: "busy given in UTC is honoured",
			busy: []domain.TimeSlot{slot(time.Date(2026, 12, 16, 5, 0, 0, 0, time.UTC), time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC))},
			from: wed, to: wed, part: ports.PartOfDayAny, duration: time.Hour,
			// 13:00–18:00 local is 05:00–10:00 UTC: the whole afternoon is busy.
			want: []string{"12-16 09:00-10:00", "12-16 09:30-10:30", "12-16 10:00-11:00", "12-16 10:30-11:30", "12-16 11:00-12:00"},
		},
		{
			name: "duration longer than any window",
			from: wed, to: wed, part: ports.PartOfDayAny, duration: 6 * time.Hour,
			want: []string{},
		},
		{
			name: "unknown part of day",
			from: wed, to: wed, part: "evening", duration: time.Hour,
			want: []string{},
		},
		{
			name: "non-positive duration",
			from: wed, to: wed, part: ports.PartOfDayAny, duration: 0,
			want: []string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FindFreeSlots(tc.busy, tc.from, tc.to, tc.part, tc.duration, tc.notBefore, taipei)
			if got == nil {
				t.Fatal("result must never be nil")
			}
			if g := starts(got); strings.Join(g, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("slots =\n%v\nwant\n%v", g, tc.want)
			}
			for _, s := range got {
				if s.Start.Location() != taipei {
					t.Fatalf("slot not in loc: %v", s.Start)
				}
			}
		})
	}
}

func TestFindFreeSlotsCap(t *testing.T) {
	// Mon 12/14 .. Fri 12/18 with 30-minute slots: 16 per day, 80 in total.
	got := FindFreeSlots(nil, at(2026, 12, 14, 0, 0), at(2026, 12, 18, 0, 0), ports.PartOfDayAny, 30*time.Minute, time.Time{}, taipei)
	if len(got) != MaxFreeSlots {
		t.Fatalf("len = %d, want %d", len(got), MaxFreeSlots)
	}
	for i := 1; i < len(got); i++ {
		if !got[i-1].Start.Before(got[i].Start) {
			t.Fatalf("not chronological at %d: %v then %v", i, got[i-1].Start, got[i].Start)
		}
	}
	if last := got[len(got)-1].Start; !last.Equal(at(2026, 12, 15, 13, 30)) {
		t.Fatalf("last slot = %v, want 12/15 13:30", last)
	}
}

var xiaoming = domain.Employee{ID: "emp-xiaoming", Name: "王小明", Role: domain.RoleStaff, Active: true}

func newCalendarFixture() *fakeCalendar {
	utc := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	return &fakeCalendar{meetings: []domain.Meeting{
		// Stored in UTC; the tool must present them in +08:00.
		{ID: "m3", OwnerID: xiaoming.ID, Title: "產品週會", Start: utc(16, 8, 0), End: utc(16, 9, 0)},
		{ID: "m1", OwnerID: xiaoming.ID, Title: "晨會", Start: utc(16, 2, 0), End: utc(16, 3, 30)},
		{ID: "m2", OwnerID: xiaoming.ID, Title: "客戶電話", Start: utc(16, 5, 0), End: utc(16, 6, 0)},
		{ID: "other", OwnerID: "emp-boss", Title: "董事會", Start: utc(16, 6, 0), End: utc(16, 10, 0)},
		{ID: "m0", OwnerID: xiaoming.ID, Title: "前一天", Start: utc(15, 2, 0), End: utc(15, 3, 0)},
	}}
}

func newFreeSlotsTool(cal ports.CalendarGateway, now time.Time) ports.Tool {
	return NewCalendarFindFreeSlots(cal, fixedClock{now}, taipei)
}

func TestCalendarFindFreeSlotsEndToEnd(t *testing.T) {
	cal := newCalendarFixture()
	tool := newFreeSlotsTool(cal, at(2026, 12, 8, 10, 0))

	res, err := tool.Execute(context.Background(), ports.ToolInput{
		Actor:     xiaoming,
		Arguments: json.RawMessage(`{"date_from":"2026-12-16","part_of_day":"afternoon"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(cal.lists) != 1 {
		t.Fatalf("ListMeetings calls = %d", len(cal.lists))
	}
	lc := cal.lists[0]
	if lc.owner != xiaoming.ID || !lc.from.Equal(at(2026, 12, 16, 0, 0)) || !lc.to.Equal(at(2026, 12, 17, 0, 0)) {
		t.Fatalf("ListMeetings(%q, %v, %v)", lc.owner, lc.from, lc.to)
	}

	if want := "12/16（三）下午有 4 個可用時段，最早 14:00"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
	got := decodeContent[ports.FreeSlotsResult](t, res)
	if got.Owner != "王小明" || got.Timezone != "Asia/Taipei" || got.DateFrom != "2026-12-16" || got.DateTo != "2026-12-16" ||
		got.PartOfDay != ports.PartOfDayAfternoon || got.DurationMinutes != 60 {
		t.Fatalf("result header = %+v", got)
	}
	var titles []string
	for _, b := range got.Busy {
		titles = append(titles, b.Title)
	}
	if strings.Join(titles, ",") != "晨會,客戶電話,產品週會" {
		t.Fatalf("busy = %v (must be own meetings, chronological)", titles)
	}
	if want := []string{"12-16 14:00-15:00", "12-16 14:30-15:30", "12-16 15:00-16:00", "12-16 17:00-18:00"}; strings.Join(starts(got.FreeSlots), ",") != strings.Join(want, ",") {
		t.Fatalf("free = %v, want %v", starts(got.FreeSlots), want)
	}

	raw := string(res.Content)
	for _, want := range []string{
		`"start":"2026-12-16T10:00:00+08:00"`, // 晨會 converted from 02:00Z
		`"start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("content lacks %s: %s", want, raw)
		}
	}
	if strings.Contains(raw, "Z\"") {
		t.Fatalf("content still has UTC times: %s", raw)
	}
}

func TestCalendarFindFreeSlotsEmptyIsArrays(t *testing.T) {
	cal := &fakeCalendar{}
	// "Now" is after the end of the requested day: nothing can qualify.
	tool := newFreeSlotsTool(cal, at(2026, 12, 16, 18, 30))
	res, err := tool.Execute(context.Background(), ports.ToolInput{
		Actor:     domain.Employee{ID: "emp-x"},
		Arguments: json.RawMessage(`{"date_from":"2026-12-16","part_of_day":"afternoon"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "12/16（三）下午沒有可用時段"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
	raw := string(res.Content)
	if !strings.Contains(raw, `"busy":[]`) || !strings.Contains(raw, `"free_slots":[]`) {
		t.Fatalf("empty lists must be []: %s", raw)
	}
	if got := decodeContent[ports.FreeSlotsResult](t, res); got.Owner != "emp-x" {
		t.Fatalf("owner falls back to the ID, got %q", got.Owner)
	}
}

func TestCalendarFindFreeSlotsMultiDaySummary(t *testing.T) {
	tool := newFreeSlotsTool(&fakeCalendar{}, at(2026, 12, 8, 10, 0))
	res, err := tool.Execute(context.Background(), ports.ToolInput{
		Actor:     xiaoming,
		Arguments: json.RawMessage(`{"date_from":"2026-12-19","date_to":"2026-12-21","part_of_day":"MORNING","duration_minutes":180}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "12/19（六）–12/21（一）上午有 1 個可用時段，最早 12/21（一）09:00"; res.Summary != want {
		t.Fatalf("summary = %q, want %q", res.Summary, want)
	}
	got := decodeContent[ports.FreeSlotsResult](t, res)
	if got.PartOfDay != ports.PartOfDayMorning || got.DurationMinutes != 180 || got.DateTo != "2026-12-21" {
		t.Fatalf("result = %+v", got)
	}

	capped, err := tool.Execute(context.Background(), ports.ToolInput{
		Actor:     xiaoming,
		Arguments: json.RawMessage(`{"date_from":"2026-12-14","date_to":"2026-12-18","duration_minutes":30}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "12/14（一）–12/18（五）至少有 24 個可用時段，最早 12/14（一）09:00"; capped.Summary != want {
		t.Fatalf("summary = %q, want %q", capped.Summary, want)
	}
}

func TestCalendarFindFreeSlotsArgumentErrors(t *testing.T) {
	tests := []struct {
		name, args, wantInMsg string
		actor                 domain.Employee
	}{
		{"no actor", `{"date_from":"2026-12-16"}`, "承辦人", domain.Employee{}},
		{"missing date_from", `{}`, "date_from", xiaoming},
		{"bad date_from", `{"date_from":"12/16"}`, "YYYY-MM-DD", xiaoming},
		{"bad date_to", `{"date_from":"2026-12-16","date_to":"tomorrow"}`, "date_to", xiaoming},
		{"date_to before date_from", `{"date_from":"2026-12-16","date_to":"2026-12-15"}`, "不可早於", xiaoming},
		{"range too long", `{"date_from":"2026-12-01","date_to":"2027-01-01"}`, "31", xiaoming},
		{"bad part_of_day", `{"date_from":"2026-12-16","part_of_day":"evening"}`, "morning", xiaoming},
		{"duration too short", `{"date_from":"2026-12-16","duration_minutes":10}`, "15", xiaoming},
		{"duration too long", `{"date_from":"2026-12-16","duration_minutes":481}`, "480", xiaoming},
		{"negative duration", `{"date_from":"2026-12-16","duration_minutes":-30}`, "duration_minutes", xiaoming},
		{"duration not an integer", `{"date_from":"2026-12-16","duration_minutes":"60"}`, "duration_minutes", xiaoming},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cal := &fakeCalendar{}
			_, err := newFreeSlotsTool(cal, at(2026, 12, 8, 10, 0)).Execute(context.Background(), ports.ToolInput{
				Actor: tc.actor, Arguments: json.RawMessage(tc.args),
			})
			requireArgErr(t, err)
			if !strings.Contains(err.Error(), tc.wantInMsg) {
				t.Fatalf("message %q does not mention %q", err, tc.wantInMsg)
			}
			if len(cal.lists) != 0 {
				t.Fatal("gateway must not be called with invalid arguments")
			}
		})
	}

	// Exactly 31 days is allowed.
	_, err := newFreeSlotsTool(&fakeCalendar{}, at(2026, 12, 8, 10, 0)).Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: json.RawMessage(`{"date_from":"2026-12-01","date_to":"2026-12-31"}`),
	})
	if err != nil {
		t.Fatalf("31-day range rejected: %v", err)
	}
}

func TestCalendarFindFreeSlotsGatewayError(t *testing.T) {
	down := errors.New("calendar down")
	_, err := newFreeSlotsTool(&fakeCalendar{listErr: down}, at(2026, 12, 8, 10, 0)).Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: json.RawMessage(`{"date_from":"2026-12-16"}`),
	})
	if !errors.Is(err, down) || ports.IsToolArgumentError(err) {
		t.Fatalf("err = %v, want wrapped non-argument gateway error", err)
	}
}

func newCreateTool(cal ports.CalendarGateway) ports.Tool {
	return NewCalendarCreateMeeting(cal, fixedClock{at(2026, 12, 8, 10, 0)}, taipei)
}

const meetingArgs = `{"title":" 大安科技報價討論 ","start":"2026-12-16T06:00:00Z","end":"2026-12-16T07:00:00Z","attendees":["王小明","陳經理"],"location":"3F 會議室","agenda":"確認 Q3 報價"}`

func TestCalendarCreateMeetingIsIdempotent(t *testing.T) {
	cal := &fakeCalendar{}
	tool := newCreateTool(cal)
	if !tool.Spec().Mutating || tool.Spec().Name != ports.ToolCalendarCreateMeeting {
		t.Fatalf("spec = %+v", tool.Spec())
	}
	in := ports.ToolInput{
		Actor:          xiaoming,
		Arguments:      json.RawMessage(meetingArgs),
		TaskID:         "task-1",
		IdempotencyKey: "task-1:r1:0",
	}

	first, err := tool.Execute(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if want := "已建立會議「大安科技報價討論」12/16（三）14:00–15:00"; first.Summary != want {
		t.Fatalf("summary = %q, want %q", first.Summary, want)
	}
	got := decodeContent[ports.CreateMeetingResult](t, first)
	m := got.Meeting
	if !got.Created || m.ID == "" || m.OwnerID != xiaoming.ID || m.Title != "大安科技報價討論" ||
		m.Source != domain.MeetingSourceAgent || m.TaskID != "task-1" || m.IdempotencyKey != "task-1:r1:0" ||
		m.Location != "3F 會議室" || m.Agenda != "確認 Q3 報價" || strings.Join(m.Attendees, ",") != "王小明,陳經理" {
		t.Fatalf("result = %+v", got)
	}
	raw := string(first.Content)
	for _, want := range []string{
		`"start":"2026-12-16T14:00:00+08:00"`,
		`"end":"2026-12-16T15:00:00+08:00"`,
		`"created_at":"2026-12-08T10:00:00+08:00"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("content lacks %s: %s", want, raw)
		}
	}

	second, err := tool.Execute(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	// A retry reads exactly like the first run: the summary reaches the
	// closing report, where "already created earlier" would mislead.
	if second.Summary != first.Summary {
		t.Fatalf("retry summary = %q, want the first run's %q", second.Summary, first.Summary)
	}
	again := decodeContent[ports.CreateMeetingResult](t, second)
	if again.Created || again.Meeting.ID != m.ID {
		t.Fatalf("second call = %+v", again)
	}
	if cal.creates != 1 || len(cal.meetings) != 1 {
		t.Fatalf("meetings written = %d (stored %d), want 1", cal.creates, len(cal.meetings))
	}
}

func TestCalendarCreateMeetingArgumentErrors(t *testing.T) {
	tests := []struct {
		name, args, wantInMsg string
		actor                 domain.Employee
	}{
		{"no actor", meetingArgs, "承辦人", domain.Employee{}},
		{"missing title", `{"start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00"}`, "title", xiaoming},
		{"blank title", `{"title":"  ","start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00"}`, "title", xiaoming},
		{"missing start", `{"title":"會議","end":"2026-12-16T15:00:00+08:00"}`, "start", xiaoming},
		{"missing end", `{"title":"會議","start":"2026-12-16T14:00:00+08:00"}`, "end", xiaoming},
		{"end before start", `{"title":"會議","start":"2026-12-16T15:00:00+08:00","end":"2026-12-16T14:00:00+08:00"}`, "必須晚於", xiaoming},
		{"end equals start", `{"title":"會議","start":"2026-12-16T15:00:00+08:00","end":"2026-12-16T15:00:00+08:00"}`, "必須晚於", xiaoming},
		{"too long", `{"title":"會議","start":"2026-12-16T09:00:00+08:00","end":"2026-12-16T17:01:00+08:00"}`, "8 小時", xiaoming},
		{"time without zone", `{"title":"會議","start":"2026-12-16 14:00","end":"2026-12-16 15:00"}`, "RFC 3339", xiaoming},
		{"attendees wrong type", `{"title":"會議","start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00","attendees":"王小明"}`, "attendees", xiaoming},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cal := &fakeCalendar{}
			_, err := newCreateTool(cal).Execute(context.Background(), ports.ToolInput{Actor: tc.actor, Arguments: json.RawMessage(tc.args)})
			requireArgErr(t, err)
			if !strings.Contains(err.Error(), tc.wantInMsg) {
				t.Fatalf("message %q does not mention %q", err, tc.wantInMsg)
			}
			if cal.creates != 0 {
				t.Fatal("gateway must not be called with invalid arguments")
			}
		})
	}

	// Exactly eight hours is allowed.
	_, err := newCreateTool(&fakeCalendar{}).Execute(context.Background(), ports.ToolInput{
		Actor:     xiaoming,
		Arguments: json.RawMessage(`{"title":"教育訓練","start":"2026-12-16T09:00:00+08:00","end":"2026-12-16T17:00:00+08:00"}`),
	})
	if err != nil {
		t.Fatalf("8-hour meeting rejected: %v", err)
	}
}

func createToolAt(cal ports.CalendarGateway, now time.Time) ports.Tool {
	return NewCalendarCreateMeeting(cal, fixedClock{now}, taipei)
}

func TestCalendarCreateMeetingRetryAfterSlotPassedStillSucceeds(t *testing.T) {
	cal := &fakeCalendar{}
	in := ports.ToolInput{Actor: xiaoming, Arguments: json.RawMessage(meetingArgs), TaskID: "task-1", IdempotencyKey: "task-1:r1:a0"}
	first, err := createToolAt(cal, at(2026, 12, 8, 10, 0)).Execute(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	// The completion is retried after the meeting has started: the meeting
	// exists, so this is still the same successful action, not a past slot
	// and not a conflict with itself.
	second, err := createToolAt(cal, at(2026, 12, 16, 14, 30)).Execute(context.Background(), in)
	if err != nil {
		t.Fatalf("retry rejected: %v", err)
	}
	if second.Summary != first.Summary || cal.creates != 1 {
		t.Fatalf("retry summary %q (first %q), creates %d", second.Summary, first.Summary, cal.creates)
	}
}

func TestCalendarCreateMeetingRejectsPastStart(t *testing.T) {
	for name, args := range map[string]string{
		"past":         `{"title":"檢討會","start":"2026-12-01T09:00:00+08:00","end":"2026-12-01T10:00:00+08:00"}`,
		"starting now": `{"title":"檢討會","start":"2026-12-08T10:00:00+08:00","end":"2026-12-08T11:00:00+08:00"}`,
	} {
		t.Run(name, func(t *testing.T) {
			cal := &fakeCalendar{}
			_, err := newCreateTool(cal).Execute(context.Background(), ports.ToolInput{
				Actor: xiaoming, Arguments: json.RawMessage(args), IdempotencyKey: "k",
			})
			requireArgErr(t, err)
			var ae *ports.ToolArgumentError
			errors.As(err, &ae)
			for _, want := range []string{"已經開始或已過", "（現在是 12/8（二）10:00），無法建立會議。"} {
				if !strings.Contains(ae.Message, want) {
					t.Errorf("message %q lacks %q", ae.Message, want)
				}
			}
			if !strings.HasSuffix(ae.Message, "無法建立會議。") || strings.Contains(ae.Message, "請") {
				t.Errorf("message %q must end after the fact, without telling anyone what to do", ae.Message)
			}
			if cal.creates != 0 {
				t.Fatal("a past meeting must not be written")
			}
		})
	}
}

func TestCalendarCreateMeetingRejectsConflict(t *testing.T) {
	cal := &fakeCalendar{meetings: []domain.Meeting{
		{ID: "m1", OwnerID: xiaoming.ID, Title: "週會", Start: at(2026, 12, 16, 13, 30), End: at(2026, 12, 16, 14, 30)},
		{ID: "m2", OwnerID: "emp-other", Title: "別人的會", Start: at(2026, 12, 16, 15, 0), End: at(2026, 12, 16, 16, 0)},
	}}
	tool := newCreateTool(cal)
	_, err := tool.Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: json.RawMessage(meetingArgs), TaskID: "task-2", IdempotencyKey: "task-2:r1:a0",
	})
	requireArgErr(t, err)
	var ae *ports.ToolArgumentError
	errors.As(err, &ae)
	want := "會議時段 12/16（三）14:00–15:00 與行事曆上的「週會」12/16（三）13:30–14:30 時間重疊，無法建立會議。"
	if ae.Message != want {
		t.Fatalf("message = %q\nwant      %q", ae.Message, want)
	}
	if cal.creates != 0 {
		t.Fatal("a conflicting meeting must not be written")
	}

	// Back-to-back is fine, and another person's meeting is no conflict.
	_, err = tool.Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: json.RawMessage(`{"title":"接續","start":"2026-12-16T14:30:00+08:00","end":"2026-12-16T15:30:00+08:00"}`), IdempotencyKey: "k2",
	})
	if err != nil || cal.creates != 1 {
		t.Fatalf("adjacent meeting: err %v, creates %d", err, cal.creates)
	}
}

func TestCalendarCreateMeetingListError(t *testing.T) {
	down := errors.New("calendar unreachable")
	cal := &fakeCalendar{listErr: down}
	_, err := newCreateTool(cal).Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: json.RawMessage(meetingArgs), IdempotencyKey: "k",
	})
	if !errors.Is(err, down) || ports.IsToolArgumentError(err) || cal.creates != 0 {
		t.Fatalf("err = %v (creates %d), want wrapped non-argument gateway error and no write", err, cal.creates)
	}
}

func TestCalendarCreateMeetingGatewayError(t *testing.T) {
	down := errors.New("insert failed")
	_, err := newCreateTool(&fakeCalendar{createErr: down}).Execute(context.Background(), ports.ToolInput{
		Actor: xiaoming, Arguments: json.RawMessage(meetingArgs), IdempotencyKey: "k",
	})
	if !errors.Is(err, down) || ports.IsToolArgumentError(err) {
		t.Fatalf("err = %v, want wrapped non-argument gateway error", err)
	}
}

func TestConstructorsPanicOnNilDependencies(t *testing.T) {
	clock := fixedClock{}
	for name, build := range map[string]func(){
		"crm nil gateway":      func() { NewCRMSearchQuotes(nil, clock, taipei) },
		"crm nil clock":        func() { NewCRMSearchQuotes(&fakeCRM{}, nil, taipei) },
		"free slots nil cal":   func() { NewCalendarFindFreeSlots(nil, clock, taipei) },
		"create nil cal":       func() { NewCalendarCreateMeeting(nil, clock, taipei) },
		"create nil clock":     func() { NewCalendarCreateMeeting(&fakeCalendar{}, nil, taipei) },
		"free slots nil clock": func() { NewCalendarFindFreeSlots(&fakeCalendar{}, nil, taipei) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected a panic")
				}
			}()
			build()
		})
	}
}
