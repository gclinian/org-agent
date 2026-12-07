package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Limits of calendar_find_free_slots.
const (
	// MaxFreeSlots caps the number of free slots returned.
	MaxFreeSlots = 24
	// MaxSearchDays is the longest date range, in days, one search may cover.
	MaxSearchDays = 31
	// DefaultMeetingMinutes is the meeting length assumed when none is given.
	DefaultMeetingMinutes = 60
	// MinMeetingMinutes and MaxMeetingMinutes bound duration_minutes.
	MinMeetingMinutes = 15
	MaxMeetingMinutes = 480
	// SlotAlignment is the granularity of candidate start times.
	SlotAlignment = 30 * time.Minute
	// MinSlotLeadTime is how far after now an offered slot must start. A
	// slot starting now, or a few minutes from now, is refused by the draft
	// validator or has passed by the time the assignee approves the card,
	// so it is never offered.
	MinSlotLeadTime = 15 * time.Minute
)

// MaxMeetingDuration is the longest meeting calendar_create_meeting accepts.
const MaxMeetingDuration = 8 * time.Hour

// workWindow is a working-hours window within a day, as offsets from 00:00.
type workWindow struct{ start, end time.Duration }

var (
	morningWindow   = workWindow{9 * time.Hour, 12 * time.Hour}
	afternoonWindow = workWindow{13 * time.Hour, 18 * time.Hour}
)

// windowsFor returns the working windows of a part of day; "" means any.
// Unknown values have no windows.
func windowsFor(partOfDay string) []workWindow {
	switch partOfDay {
	case ports.PartOfDayMorning:
		return []workWindow{morningWindow}
	case ports.PartOfDayAfternoon:
		return []workWindow{afternoonWindow}
	case ports.PartOfDayAny, "":
		return []workWindow{morningWindow, afternoonWindow}
	default:
		return nil
	}
}

// FindFreeSlots computes the free meeting slots between the calendar days of
// from and to (inclusive, both read in loc).
//
// Rules: only Monday to Friday; working windows are 09:00–12:00 (morning)
// and 13:00–18:00 (afternoon), and "any" (or "") means both but a slot never
// spans the lunch break; candidate starts are aligned to 30 minutes from the
// window start; a candidate [start, start+duration) qualifies when it lies
// entirely inside one window, overlaps no busy interval (intervals are
// half-open, so back-to-back meetings are fine) and starts strictly after
// notBefore (ignored when zero). Slots are chronological, carry loc, and at
// most MaxFreeSlots are returned. An unknown partOfDay or a non-positive
// duration yields no slots. The result is never nil. loc nil means UTC.
func FindFreeSlots(busy []domain.TimeSlot, from, to time.Time, partOfDay string, duration time.Duration, notBefore time.Time, loc *time.Location) []domain.TimeSlot {
	slots := make([]domain.TimeSlot, 0)
	windows := windowsFor(partOfDay)
	if duration <= 0 || len(windows) == 0 {
		return slots
	}
	loc = mustLocation(loc)
	fy, fm, fd := from.In(loc).Date()
	ty, tm, td := to.In(loc).Date()
	last := time.Date(ty, tm, td, 0, 0, 0, 0, loc)

	for i := 0; ; i++ {
		// time.Date normalises the day overflow and stays correct across DST.
		day := time.Date(fy, fm, fd+i, 0, 0, 0, 0, loc)
		if day.After(last) {
			break
		}
		if wd := day.Weekday(); wd == time.Saturday || wd == time.Sunday {
			continue
		}
		y, m, d := day.Date()
		for _, w := range windows {
			wStart := time.Date(y, m, d, 0, 0, 0, 0, loc).Add(w.start)
			wEnd := time.Date(y, m, d, 0, 0, 0, 0, loc).Add(w.end)
			for start := wStart; !start.Add(duration).After(wEnd); start = start.Add(SlotAlignment) {
				if !notBefore.IsZero() && !start.After(notBefore) {
					continue
				}
				cand := domain.TimeSlot{Start: start, End: start.Add(duration)}
				if overlapsAny(cand, busy) {
					continue
				}
				slots = append(slots, cand)
				if len(slots) == MaxFreeSlots {
					return slots
				}
			}
		}
	}
	return slots
}

func overlapsAny(s domain.TimeSlot, busy []domain.TimeSlot) bool {
	for _, b := range busy {
		if s.Overlaps(b) {
			return true
		}
	}
	return false
}

// ---- calendar_find_free_slots ---------------------------------------------

const freeSlotsArgHint = `正確範例：{"date_from":"2026-12-16","date_to":"2026-12-18","part_of_day":"afternoon","duration_minutes":60}。`

const freeSlotsDescription = `查詢「目前承辦人本人」行事曆在指定日期範圍內的空檔，用於安排或建議會議時間；只能讀取，不會建立會議。` +
	`只會回傳週一至週五、上班時段內的時段：上午 09:00–12:00、下午 13:00–18:00（不跨午休），開始時間以 30 分鐘為單位，且至少在現在時間 15 分鐘之後，最多 24 筆。` +
	`date_from 為必填的起始日期（YYYY-MM-DD）；date_to 為結束日期（含當日，預設等於 date_from，範圍最多 31 天）；` +
	`part_of_day 為 morning（上午）、afternoon（下午）或 any（全天，預設）；duration_minutes 為會議長度（分鐘，15–480，預設 60）。` +
	`回傳的 busy 是範圍內既有的會議，free_slots 是可用時段，時間皆含公司時區的 UTC 偏移。`

var freeSlotsParameters = json.RawMessage(`{
  "type": "object",
  "properties": {
    "date_from": {
      "type": "string",
      "description": "起始日期 YYYY-MM-DD（公司當地日期），例如 2026-12-16。"
    },
    "date_to": {
      "type": "string",
      "description": "結束日期 YYYY-MM-DD（含當日）。省略時只查 date_from 當天；與 date_from 相距最多 31 天。"
    },
    "part_of_day": {
      "type": "string",
      "enum": ["morning", "afternoon", "any"],
      "description": "時段：morning=上午 09:00–12:00、afternoon=下午 13:00–18:00、any=兩者皆可（預設）。"
    },
    "duration_minutes": {
      "type": "integer",
      "description": "會議長度（分鐘），15 到 480，預設 60。"
    }
  },
  "required": ["date_from"]
}`)

type calendarFindFreeSlots struct {
	cal   ports.CalendarGateway
	clock ports.Clock
	loc   *time.Location
}

// NewCalendarFindFreeSlots returns the calendar_find_free_slots tool. It
// always searches the acting employee's own calendar, interprets dates in loc
// (UTC when nil) and only offers slots that start more than MinSlotLeadTime
// after clock.Now(), so every offered slot is still bookable when a human
// approves it. cal and clock must not be nil.
func NewCalendarFindFreeSlots(cal ports.CalendarGateway, clock ports.Clock, loc *time.Location) ports.Tool {
	requireNonNil(ports.ToolCalendarFindFreeSlots, "CalendarGateway", cal == nil)
	requireNonNil(ports.ToolCalendarFindFreeSlots, "Clock", clock == nil)
	return &calendarFindFreeSlots{cal: cal, clock: clock, loc: mustLocation(loc)}
}

// Spec implements ports.Tool.
func (t *calendarFindFreeSlots) Spec() ports.ToolSpec {
	return ports.ToolSpec{
		Name:        ports.ToolCalendarFindFreeSlots,
		Description: freeSlotsDescription,
		Parameters:  freeSlotsParameters,
	}
}

// Execute implements ports.Tool.
func (t *calendarFindFreeSlots) Execute(ctx context.Context, in ports.ToolInput) (ports.ToolResult, error) {
	const name = ports.ToolCalendarFindFreeSlots
	if in.Actor.ID == "" {
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "無法判斷要查詢誰的行事曆：此工具只能查詢目前承辦人本人的行事曆，但目前沒有承辦人身分。")
	}
	var args ports.FreeSlotsArgs
	if err := decodeArgs(name, in.Arguments, &args, freeSlotsArgHint); err != nil {
		return ports.ToolResult{}, err
	}
	from, to, part, minutes, err := t.validate(args)
	if err != nil {
		return ports.ToolResult{}, err
	}

	rangeStart := from
	rangeEnd := time.Date(to.Year(), to.Month(), to.Day()+1, 0, 0, 0, 0, t.loc)
	meetings, err := t.cal.ListMeetings(ctx, in.Actor.ID, rangeStart, rangeEnd)
	if err != nil {
		return ports.ToolResult{}, fmt.Errorf("%s: list meetings: %w", name, err)
	}
	slices.SortStableFunc(meetings, func(a, b domain.Meeting) int { return a.Start.Compare(b.Start) })

	busy := make([]domain.TimeSlot, 0, len(meetings))
	busyOut := make([]ports.BusySlot, 0, len(meetings))
	for _, m := range meetings {
		slot := domain.TimeSlot{Start: m.Start.In(t.loc), End: m.End.In(t.loc)}
		busy = append(busy, slot)
		busyOut = append(busyOut, ports.BusySlot{Title: m.Title, Slot: slot})
	}

	free := FindFreeSlots(busy, from, to, part, time.Duration(minutes)*time.Minute, t.clock.Now().Add(MinSlotLeadTime), t.loc)

	owner := in.Actor.Name
	if owner == "" {
		owner = in.Actor.ID
	}
	res := ports.FreeSlotsResult{
		Owner:           owner,
		Timezone:        t.loc.String(),
		DateFrom:        from.Format(dateLayout),
		DateTo:          to.Format(dateLayout),
		PartOfDay:       part,
		DurationMinutes: minutes,
		Busy:            busyOut,
		FreeSlots:       free,
	}
	content, err := marshalResult(name, res)
	if err != nil {
		return ports.ToolResult{}, err
	}
	return ports.ToolResult{Content: content, Summary: freeSlotsSummary(from, to, part, free)}, nil
}

// validate checks and normalises the arguments, applying defaults.
func (t *calendarFindFreeSlots) validate(args ports.FreeSlotsArgs) (from, to time.Time, part string, minutes int, err error) {
	const name = ports.ToolCalendarFindFreeSlots
	fail := func(format string, a ...any) (time.Time, time.Time, string, int, error) {
		return time.Time{}, time.Time{}, "", 0, ports.NewToolArgumentError(name, format, a...)
	}

	if strings.TrimSpace(args.DateFrom) == "" {
		return fail("缺少必填參數 date_from（起始日期，格式 YYYY-MM-DD）。%s", freeSlotsArgHint)
	}
	if from, err = parseDate(args.DateFrom, t.loc); err != nil {
		return fail("date_from「%s」不是有效日期，請使用 YYYY-MM-DD 格式，例如 2026-12-16。", args.DateFrom)
	}
	to = from
	if strings.TrimSpace(args.DateTo) != "" {
		if to, err = parseDate(args.DateTo, t.loc); err != nil {
			return fail("date_to「%s」不是有效日期，請使用 YYYY-MM-DD 格式，例如 2026-12-18。", args.DateTo)
		}
	}
	if to.Before(from) {
		return fail("date_to（%s）不可早於 date_from（%s），請修正日期範圍。", to.Format(dateLayout), from.Format(dateLayout))
	}
	// Count calendar days with time.Date so DST transitions do not skew it.
	days := 1
	for d := from; d.Before(to); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, t.loc) {
		days++
		if days > MaxSearchDays {
			return fail("日期範圍最多 %d 天（目前為 %s 至 %s），請縮小範圍後分次查詢。", MaxSearchDays, from.Format(dateLayout), to.Format(dateLayout))
		}
	}

	part = strings.ToLower(strings.TrimSpace(args.PartOfDay))
	if part == "" {
		part = ports.PartOfDayAny
	}
	if windowsFor(part) == nil {
		return fail("part_of_day「%s」無效，只能是 morning（上午）、afternoon（下午）或 any（全天）。", args.PartOfDay)
	}

	minutes = args.DurationMinutes
	if minutes == 0 {
		minutes = DefaultMeetingMinutes
	}
	if minutes < MinMeetingMinutes || minutes > MaxMeetingMinutes {
		return fail("duration_minutes 必須介於 %d 到 %d 分鐘之間（目前為 %d），例如 60 代表一小時。", MinMeetingMinutes, MaxMeetingMinutes, args.DurationMinutes)
	}
	return from, to, part, minutes, nil
}

// freeSlotsSummary renders e.g. "12/16（三）下午有 5 個可用時段，最早 14:00".
func freeSlotsSummary(from, to time.Time, part string, free []domain.TimeSlot) string {
	sameDay := from.Equal(to)
	scope := formatDay(from)
	if !sameDay {
		scope += "–" + formatDay(to)
	}
	switch part {
	case ports.PartOfDayMorning:
		scope += "上午"
	case ports.PartOfDayAfternoon:
		scope += "下午"
	}
	if len(free) == 0 {
		return scope + "沒有可用時段"
	}
	count := fmt.Sprintf("有 %d 個", len(free))
	if len(free) >= MaxFreeSlots {
		count = fmt.Sprintf("至少有 %d 個", len(free))
	}
	earliest := free[0].Start.Format("15:04")
	if !sameDay {
		earliest = formatDay(free[0].Start) + earliest
	}
	return fmt.Sprintf("%s%s可用時段，最早 %s", scope, count, earliest)
}

// ---- calendar_create_meeting ----------------------------------------------

const createMeetingArgHint = `start 與 end 必須是含時區的 RFC 3339 時間字串。正確範例：{"title":"大安科技報價討論","start":"2026-12-16T14:00:00+08:00","end":"2026-12-16T15:00:00+08:00","attendees":["王小明"],"location":"3F 會議室"}。`

const createMeetingDescription = `在「目前承辦人本人」的行事曆上建立一場會議（會寫入行事曆，屬於有副作用的動作，須經承辦人核准後才會執行）。` +
	`請先用 calendar_find_free_slots 確認時段空檔再使用。` +
	`title 為必填的會議主題；start、end 為必填的開始與結束時間，須為含時區的 RFC 3339 格式（例如 2026-12-16T14:00:00+08:00），end 必須晚於 start，會議最長 8 小時；` +
	`attendees 為與會者姓名清單；location 為地點；agenda 為議程說明。` +
	`開始時間必須晚於現在，且不可與承辦人既有的會議重疊，否則不會建立。同一任務重複執行不會重複建立會議。`

var createMeetingParameters = json.RawMessage(`{
  "type": "object",
  "properties": {
    "title": {
      "type": "string",
      "description": "會議主題，例如「大安科技報價討論」。"
    },
    "start": {
      "type": "string",
      "description": "開始時間，含時區的 RFC 3339 格式，例如 2026-12-16T14:00:00+08:00。"
    },
    "end": {
      "type": "string",
      "description": "結束時間，含時區的 RFC 3339 格式，必須晚於 start，且會議長度不超過 8 小時。"
    },
    "attendees": {
      "type": "array",
      "items": {"type": "string"},
      "description": "與會者姓名清單，例如 [\"王小明\", \"大安科技 陳經理\"]。"
    },
    "location": {
      "type": "string",
      "description": "會議地點或線上會議連結。"
    },
    "agenda": {
      "type": "string",
      "description": "議程或會議目的說明。"
    }
  },
  "required": ["title", "start", "end"]
}`)

type calendarCreateMeeting struct {
	cal   ports.CalendarGateway
	clock ports.Clock
	loc   *time.Location
}

// NewCalendarCreateMeeting returns the mutating calendar_create_meeting tool.
// Its arguments are a domain.MeetingProposal; the meeting is created on the
// acting employee's calendar with the input's TaskID and IdempotencyKey, so
// running it again with the same key returns the existing meeting instead of
// creating a second one, with the same summary as the first run. A new
// meeting whose start is not after clock.Now(), or that overlaps another of
// the actor's meetings, is refused with a *ports.ToolArgumentError whose
// message is written for the assignee. New meetings are stamped with
// clock.Now() as CreatedAt. Times in the result carry loc (UTC when nil).
// cal and clock must not be nil.
func NewCalendarCreateMeeting(cal ports.CalendarGateway, clock ports.Clock, loc *time.Location) ports.Tool {
	requireNonNil(ports.ToolCalendarCreateMeeting, "CalendarGateway", cal == nil)
	requireNonNil(ports.ToolCalendarCreateMeeting, "Clock", clock == nil)
	return &calendarCreateMeeting{cal: cal, clock: clock, loc: mustLocation(loc)}
}

// Spec implements ports.Tool.
func (t *calendarCreateMeeting) Spec() ports.ToolSpec {
	return ports.ToolSpec{
		Name:        ports.ToolCalendarCreateMeeting,
		Description: createMeetingDescription,
		Parameters:  createMeetingParameters,
		Mutating:    true,
	}
}

// Execute implements ports.Tool.
func (t *calendarCreateMeeting) Execute(ctx context.Context, in ports.ToolInput) (ports.ToolResult, error) {
	const name = ports.ToolCalendarCreateMeeting
	if in.Actor.ID == "" {
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "無法判斷要在誰的行事曆建立會議：此工具只能寫入目前承辦人本人的行事曆，但目前沒有承辦人身分。")
	}
	var p domain.MeetingProposal
	if err := decodeArgs(name, in.Arguments, &p, createMeetingArgHint); err != nil {
		return ports.ToolResult{}, err
	}
	p.Title = strings.TrimSpace(p.Title)
	switch {
	case p.Title == "":
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "缺少必填參數 title（會議主題）。%s", createMeetingArgHint)
	case p.Start.IsZero():
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "缺少必填參數 start（開始時間）。%s", createMeetingArgHint)
	case p.End.IsZero():
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "缺少必填參數 end（結束時間）。%s", createMeetingArgHint)
	case !p.End.After(p.Start):
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "end（%s）必須晚於 start（%s），請修正會議時間。",
			p.End.In(t.loc).Format(time.RFC3339), p.Start.In(t.loc).Format(time.RFC3339))
	case p.End.Sub(p.Start) > MaxMeetingDuration:
		return ports.ToolResult{}, ports.NewToolArgumentError(name, "會議長度不可超過 8 小時（目前為 %s 至 %s），請縮短會議或拆成多場。",
			p.Start.In(t.loc).Format(time.RFC3339), p.End.In(t.loc).Format(time.RFC3339))
	}

	// One listing serves both the retry check and the conflict check.
	existing, err := t.cal.ListMeetings(ctx, in.Actor.ID, p.Start, p.End)
	if err != nil {
		return ports.ToolResult{}, fmt.Errorf("%s: list meetings: %w", name, err)
	}
	// A meeting with this idempotency key already in the slot means this is
	// a retry of an execution that got as far as writing the meeting (a
	// later step failed). It must succeed exactly as the first run did, even
	// when the slot has started since, and must not conflict with itself.
	if prev, ok := meetingWithKey(existing, in.IdempotencyKey); ok {
		return t.result(prev, false)
	}
	if err := t.checkSlot(p, existing); err != nil {
		return ports.ToolResult{}, err
	}

	m := domain.Meeting{
		OwnerID:        in.Actor.ID,
		Title:          p.Title,
		Start:          p.Start,
		End:            p.End,
		Attendees:      slices.Clone(p.Attendees),
		Location:       strings.TrimSpace(p.Location),
		Agenda:         strings.TrimSpace(p.Agenda),
		Source:         domain.MeetingSourceAgent,
		TaskID:         in.TaskID,
		IdempotencyKey: in.IdempotencyKey,
		CreatedAt:      t.clock.Now(),
	}
	saved, created, err := t.cal.CreateMeeting(ctx, m)
	if err != nil {
		return ports.ToolResult{}, fmt.Errorf("%s: create meeting: %w", name, err)
	}
	return t.result(saved, created)
}

// checkSlot rejects a meeting that would start in the past (a card approved
// after its slot went by) or overlap one of existing, the actor's meetings in
// the slot (two open drafts proposing the same free slot). The messages are
// written for the assignee: the orchestrator shows them when an approved
// meeting can no longer be created and the task is redrafted.
func (t *calendarCreateMeeting) checkSlot(p domain.MeetingProposal, existing []domain.Meeting) error {
	const name = ports.ToolCalendarCreateMeeting
	slot := domain.TimeSlot{Start: p.Start, End: p.End}
	when := domain.FormatTimeRange(p.Start.In(t.loc), p.End.In(t.loc))
	if now := t.clock.Now(); !p.Start.After(now) {
		now = now.In(t.loc)
		return ports.NewToolArgumentError(name, "會議時段 %s 已經開始或已過（現在是 %s%s），無法建立會議，請改選之後的時段。",
			when, formatDay(now), now.Format("15:04"))
	}
	for _, e := range existing {
		if slot.Overlaps(domain.TimeSlot{Start: e.Start, End: e.End}) {
			return ports.NewToolArgumentError(name, "會議時段 %s 與行事曆上的「%s」%s 時間重疊，無法建立會議，請改選其他時段。",
				when, e.Title, domain.FormatTimeRange(e.Start.In(t.loc), e.End.In(t.loc)))
		}
	}
	return nil
}

// meetingWithKey returns the meeting carrying the non-empty key, if any.
func meetingWithKey(meetings []domain.Meeting, key string) (domain.Meeting, bool) {
	if key == "" {
		return domain.Meeting{}, false
	}
	for _, m := range meetings {
		if m.IdempotencyKey == key {
			return m, true
		}
	}
	return domain.Meeting{}, false
}

// result renders the tool result for a meeting on the calendar. The summary
// is the same whether this run wrote the meeting or an earlier run with the
// same idempotency key did: it ends up in the closing report, where "already
// created earlier" would only confuse the reader. Content.Created still
// tells the two apart, as ports.CreateMeetingResult documents.
func (t *calendarCreateMeeting) result(saved domain.Meeting, created bool) (ports.ToolResult, error) {
	saved.Start = inLoc(saved.Start, t.loc)
	saved.End = inLoc(saved.End, t.loc)
	saved.CreatedAt = inLoc(saved.CreatedAt, t.loc)
	content, err := marshalResult(ports.ToolCalendarCreateMeeting, ports.CreateMeetingResult{Meeting: saved, Created: created})
	if err != nil {
		return ports.ToolResult{}, err
	}
	summary := fmt.Sprintf("已建立會議「%s」%s", saved.Title, domain.FormatTimeRange(saved.Start, saved.End))
	return ports.ToolResult{Content: content, Summary: summary}, nil
}
