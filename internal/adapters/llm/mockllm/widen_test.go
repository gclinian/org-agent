package mockllm

import (
	"reflect"
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/ports"
)

// A redraft to 「改成下週四早上」 when Thursday morning is full proposes the
// nearest later slot, and the notes say why.
func TestBrainEmployeeFullWindowProposesTheNearestLaterSlot(t *testing.T) {
	b := quietBrain()
	conv, _ := demoDraftConvo(t, b)
	conv.user("王小明看過第 1 版草稿後退回修改，回饋如下：\n" + ports.WrapTag(ports.TagFeedback, "改成下週四早上"))
	conv.step(b)
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-17", "morning")})

	calls := callsByName(t, conv.step(b))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-17", DateTo: "2026-12-24", PartOfDay: ports.PartOfDayAny, DurationMinutes: 60}
	if got := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); len(calls) != 1 || got != want {
		t.Fatalf("calls = %v, want one search over the rest of Thursday and the next 5 working days %+v", calls, want)
	}
	// The tool never offers a busy slot; an 11:30 start still lies in the
	// requested morning and is skipped as part of the full window.
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-17", "2026-12-24", "any",
		slotAt(17, 11, 30), slotAt(17, 14, 0), slotAt(17, 15, 0), slotAt(18, 9, 0))})
	draft := submitted(t, conv.step(b))
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-17T14:00:00+08:00" || draft.Meeting.End != "2026-12-17T15:00:00+08:00" {
		t.Fatalf("meeting = %+v, want 12/17 14:00–15:00", draft.Meeting)
	}
	if draft.Notes != "12/17（四）上午已無空檔，改提最接近的 12/17（四）14:00–15:00。" {
		t.Errorf("notes = %q", draft.Notes)
	}
	wantAlt := []ports.SlotArgs{
		{Start: "2026-12-17T15:00:00+08:00", End: "2026-12-17T16:00:00+08:00"},
		{Start: "2026-12-18T09:00:00+08:00", End: "2026-12-18T10:00:00+08:00"},
	}
	if !reflect.DeepEqual(draft.Meeting.Alternatives, wantAlt) {
		t.Errorf("alternatives = %+v, want %+v", draft.Meeting.Alternatives, wantAlt)
	}
	if !strings.Contains(draft.Summary, "12/17（四）14:00–15:00") || strings.Contains(draft.Summary, "回饋") {
		t.Errorf("summary = %q", draft.Summary)
	}
}

// Only a full afternoon moves the search to the following working days,
// across the weekend.
func TestBrainEmployeeFullAfternoonWidensAcrossTheWeekend(t *testing.T) {
	b := quietBrain()
	conv, _ := demoDraftConvo(t, b)
	conv.user("王小明看過第 1 版草稿後退回修改，回饋如下：\n" + ports.WrapTag(ports.TagFeedback, "改成下週五下午"))
	conv.step(b)
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-18", "2026-12-18", "afternoon")})
	calls := callsByName(t, conv.step(b))
	want := ports.FreeSlotsArgs{DateFrom: "2026-12-19", DateTo: "2026-12-25", PartOfDay: ports.PartOfDayAny, DurationMinutes: 60}
	if got := decode[ports.FreeSlotsArgs](t, calls[ports.ToolCalendarFindFreeSlots]); got != want {
		t.Fatalf("widened search = %+v, want %+v", got, want)
	}
	conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-19", "2026-12-25", "any", slotAt(21, 9, 0))})
	draft := submitted(t, conv.step(b))
	if draft.Meeting == nil || draft.Meeting.Start != "2026-12-21T09:00:00+08:00" {
		t.Fatalf("meeting = %+v", draft.Meeting)
	}
	if draft.Notes != "12/18（五）下午已無空檔，改提最接近的 12/21（一）09:00–10:00。" {
		t.Errorf("notes = %q", draft.Notes)
	}
}

// A search that found slots, or that failed, is not widened.
func TestBrainEmployeeDoesNotWidenNeedlessly(t *testing.T) {
	b := quietBrain()
	conv := newEmployeeConvo(t, DemoTranscript)
	conv.step(b)
	conv.answer(map[string]any{
		ports.ToolCRMSearchQuotes:       demoQuoteResult,
		ports.ToolCalendarFindFreeSlots: `{"error":"行事曆暫時無法連線"}`,
	})
	draft := submitted(t, conv.step(b))
	if draft.Meeting != nil || !strings.Contains(draft.Notes, "行事曆暫時無法連線") {
		t.Fatalf("draft = %+v", draft)
	}
}

func TestBrainEmployeeMeetingOnlyRequestNamesTheCustomer(t *testing.T) {
	for _, tc := range []struct {
		brief, title string
		attendees    []string
	}{
		{"幫我叫小明約下週三下午跟宏遠電子開會。", "宏遠電子會議", []string{"王小明"}},
		{"叫小明約小華下週三下午一起跟大安科技開檢討會", "大安科技檢討會", []string{"王小明"}},
		{"請小明下週三下午跟宏遠電子的陳經理開會", "宏遠電子會議", []string{"王小明", "陳經理（宏遠電子）"}},
		{"請小明下週三下午與聯合工業討論交期", "聯合工業討論會議", []string{"王小明"}},
		{"請小明下週三下午跟他們開會", "會議", []string{"王小明"}},
		{"請小明約宏遠電子下週三下午開會", "宏遠電子會議", []string{"王小明"}},
		{"叫小華約宏遠電子下週三下午開會", "宏遠電子會議", []string{"王小明"}},
		{"請小明約下週三下午開會", "會議", []string{"王小明"}},
		{"請小明約小明下週三下午開會", "會議", []string{"王小明"}},
	} {
		t.Run(tc.brief, func(t *testing.T) {
			b := quietBrain()
			conv := newEmployeeConvo(t, agentBrief("會議安排", tc.brief, tc.brief))
			calls := callsByName(t, conv.step(b))
			if _, ok := calls[ports.ToolCRMSearchQuotes]; ok || len(calls) != 1 {
				t.Fatalf("calls = %v, want only the calendar", calls)
			}
			conv.answer(map[string]any{ports.ToolCalendarFindFreeSlots: slotsResult("2026-12-16", "2026-12-16", "afternoon", slotAt(16, 14, 0))})
			draft := submitted(t, conv.step(b))
			if draft.Meeting == nil || draft.Meeting.Title != tc.title || !reflect.DeepEqual(draft.Meeting.Attendees, tc.attendees) {
				t.Fatalf("meeting = %+v, want title %q attendees %v", draft.Meeting, tc.title, tc.attendees)
			}
			if !strings.Contains(draft.Summary, "會議「"+tc.title+"」") {
				t.Errorf("summary = %q", draft.Summary)
			}
		})
	}
}

// A colleague after 約 is not the customer.
func TestExtractMeetingPartySkipsColleagues(t *testing.T) {
	for _, in := range []string{"請小明約小華下週三下午開會", "請小明約王小華下週開會"} {
		if c, p := extractMeetingParty(in, "陳小華", "小華"); c != "" || p != "" {
			t.Errorf("extractMeetingParty(%q) = %q, %q; want no party", in, c, p)
		}
	}
	if c, _ := extractMeetingParty("請小明約宏遠電子下週開會", "王小明", "小明"); c != "宏遠電子" {
		t.Errorf("customer = %q, want 宏遠電子", c)
	}
}

func TestDeriveTitleNamesTheCustomerAfterYue(t *testing.T) {
	for in, want := range map[string]string{
		"請小明約宏遠電子下週三下午開會": "宏遠電子會議安排",
		"請小明約宏遠電子下週開會":    "宏遠電子會議安排",
		"請小明約宏遠電子明天開會":    "宏遠電子會議安排",
		"請小明約宏遠電子1/2開會":   "宏遠電子會議安排",
		"約下週三下午跟聯合精密開會":   "聯合精密會議安排",
		"請小明約美華下週三下午開會":   "約美華下週三下午開會",
		"請小明約下週三下午開會":     "約下週三下午開會",
	} {
		if got := deriveTitle(in, findMentions(in, demoRoster)); got != want {
			t.Errorf("deriveTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractMeetingParty(t *testing.T) {
	for in, want := range map[string][2]string{
		"約下週三下午跟宏遠電子開會":     {"宏遠電子", ""},
		"跟宏遠電子的陳經理約明天上午開會":  {"宏遠電子", "陳經理"},
		"請小明跟大安科技約個時間開會":    {"大安科技", ""},
		"和聯合工業下週二碰面":        {"聯合工業", ""},
		"順便約下週三下午跟他們開檢討會":   {"", ""},
		"請美華和王小明一起整理年終客戶名單": {"", ""},
		"跟大安科技開會，另外和美華整理名單": {"大安科技", ""},
		"請小明約宏遠電子下週三下午開會":   {"宏遠電子", ""},
		"請小明約宏遠電子下週開會":      {"宏遠電子", ""},
		"請小明約宏遠電子明天開會":      {"宏遠電子", ""},
		"請小明約宏遠電子1/2開會":     {"宏遠電子", ""},
		"叫小華約宏遠電子下週三下午開會":   {"宏遠電子", ""},
		"請小明約宏遠電子的陳經理下週開會":  {"宏遠電子", "陳經理"},
		"請小明約下週三下午開會":       {"", ""},
		"請小明約十二月三日開會":       {"", ""},
		"請小明約個時間開會":         {"", ""},
		"請小明約一下下週開會":        {"", ""},
		"請小明約他們下週開會":        {"", ""},
		"簽約後請小明安排開會":        {"", ""},
	} {
		if c, p := extractMeetingParty(in); c != want[0] || p != want[1] {
			t.Errorf("extractMeetingParty(%q) = %q, %q; want %q, %q", in, c, p, want[0], want[1])
		}
	}
}
