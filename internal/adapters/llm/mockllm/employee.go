package mockllm

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// meetingMinutes is the length of every meeting Brain proposes.
const meetingMinutes = 60

// maxAlternativeSlots bounds meeting.alternatives of a submitted draft.
const maxAlternativeSlots = 2

// widenWorkingDays is how many working days after the requested window a
// widened free-slot search covers.
const widenWorkingDays = 5

// sectionQuotes is the title of the quotation section of a draft.
const sectionQuotes = "報價重點"

// Markers of the employee agent's task brief. The work description sits
// between them; the boss's full original words follow the second one and,
// when the boss addressed several people, include other people's work.
const (
	briefInstructionsMarker = "工作說明："
	briefOriginalMarker     = "主管原話："
)

// conversation is an employee transcript as Brain sees it.
type conversation struct {
	// brief is this assignee's work description from the first user
	// message; instruction is the last user message (on a redraft reduced
	// to the reviewer's words; empty for a system notice).
	brief       string
	instruction string
	redraft     bool
	// notice is the service's own notice (ports.TagSystemNotice) that asked
	// for this redraft: the approved action could not be carried out. It is
	// not the reviewer's opinion.
	notice string
	// needsPlan is true when no tool result follows the last user message.
	needsPlan bool
	// latestArgs and latestResults hold, per tool name, the arguments of the
	// latest call and the content of the latest result anywhere in the
	// transcript; freshResults marks the tools whose latest result follows
	// the last user message.
	latestArgs    map[string]string
	latestResults map[string]string
	freshResults  map[string]bool
	// slotQueries are the calendar_find_free_slots calls answered after the
	// last user message, in order: the requested window and, when it was
	// full, the widened search.
	slotQueries []slotQuery
}

// slotQuery is one answered calendar_find_free_slots call.
type slotQuery struct {
	args    ports.FreeSlotsArgs
	content string
}

// widened reports whether the latest free-slot search widened an earlier
// one of this turn: the first query is the window that was asked for.
func (c conversation) widened() (requested ports.FreeSlotsArgs, ok bool) {
	if len(c.slotQueries) < 2 {
		return ports.FreeSlotsArgs{}, false
	}
	return c.slotQueries[0].args, true
}

func newConversation(msgs []domain.ChatMessage) conversation {
	c := conversation{
		latestArgs:    map[string]string{},
		latestResults: map[string]string{},
		freshResults:  map[string]bool{},
	}
	first, last := firstUserIndex(msgs), lastUserIndex(msgs)
	if first >= 0 {
		c.brief = taskInstructions(msgs[first].Content)
		c.instruction = c.brief
		c.redraft = last != first
		if c.redraft {
			c.notice, c.instruction = redraftRequest(msgs[last].Content)
		}
	}
	c.needsPlan = true
	callNames := map[string]string{}
	callArgs := map[string]string{}
	for i, m := range msgs {
		switch m.Role {
		case domain.ChatRoleAssistant:
			for _, tc := range m.ToolCalls {
				callNames[tc.ID] = tc.Name
				callArgs[tc.ID] = tc.Arguments
				c.latestArgs[tc.Name] = tc.Arguments
			}
		case domain.ChatRoleTool:
			name := m.Name
			if name == "" {
				name = callNames[m.ToolCallID]
			}
			if name != "" {
				c.latestResults[name] = m.Content
				c.freshResults[name] = i > last
			}
			if name == ports.ToolCalendarFindFreeSlots && i > last {
				var a ports.FreeSlotsArgs
				_ = json.Unmarshal([]byte(callArgs[m.ToolCallID]), &a)
				c.slotQueries = append(c.slotQueries, slotQuery{args: a, content: m.Content})
			}
			if i > last {
				c.needsPlan = false
			}
		}
	}
	return c
}

// redraftRequest splits a redraft user message into the service's notice
// (inside ports.TagSystemNotice) or the reviewer's words. A message with
// reviewer feedback is always read as feedback.
func redraftRequest(text string) (notice, feedback string) {
	if _, ok := ports.ExtractTag(text, ports.TagFeedback); !ok {
		if n, ok := ports.ExtractTag(text, ports.TagSystemNotice); ok && n != "" {
			return n, ""
		}
	}
	return "", extractFeedback(text)
}

// taskInstructions returns the work description of a task brief: the text
// after 「工作說明：」 up to 「主管原話：」, or the whole brief when it has no
// such section. Planning from the boss's full words would make an assignee
// do a colleague's part of a request that named several people.
func taskInstructions(brief string) string {
	_, rest, ok := strings.Cut(brief, briefInstructionsMarker)
	if !ok {
		return brief
	}
	if i := strings.Index(rest, briefOriginalMarker); i >= 0 {
		rest = rest[:i]
	}
	if rest = strings.TrimSpace(rest); rest == "" {
		return brief
	}
	return rest
}

// employ plays the employee model: plan read-only tool calls, then submit.
func (b *Brain) employ(req ports.ChatRequest, system string, now time.Time) (domain.ChatMessage, error) {
	conv := newConversation(req.Messages)
	if conv.needsPlan && conv.brief != "" {
		cb, err := b.plan(conv, req.Tools, now)
		if err != nil {
			return domain.ChatMessage{}, err
		}
		if len(cb.calls) > 0 {
			return cb.message(), nil
		}
	}
	if args, ok := widenSearch(conv, req.Tools, now); ok {
		var cb callBuilder
		if err := cb.add(ports.ToolCalendarFindFreeSlots, args); err != nil {
			return domain.ChatMessage{}, err
		}
		return cb.message(), nil
	}
	var cb callBuilder
	if err := cb.add(ports.FuncSubmitDraft, b.compose(conv, system, now)); err != nil {
		return domain.ChatMessage{}, err
	}
	return cb.message(), nil
}

// plan decides which offered read-only tools to call.
func (b *Brain) plan(conv conversation, tools []ports.ToolSpec, now time.Time) (callBuilder, error) {
	var cb callBuilder
	crm := offersTool(tools, ports.ToolCRMSearchQuotes)
	cal := offersTool(tools, ports.ToolCalendarFindFreeSlots)

	if !conv.redraft {
		if crm && mentionsQuote(conv.brief) {
			if customer := extractCustomer(conv.brief); customer != "" {
				if err := cb.add(ports.ToolCRMSearchQuotes, ports.QuoteSearchArgs{
					CustomerName: customer,
					Period:       periodFromText(conv.brief),
				}); err != nil {
					return cb, err
				}
			}
		}
		if cal && mentionsMeeting(conv.brief) {
			te := ParseTimeExpression(conv.brief, now)
			if te.Past {
				return cb, nil // compose explains why no meeting is proposed
			}
			if err := cb.add(ports.ToolCalendarFindFreeSlots, ports.FreeSlotsArgs{
				DateFrom:        te.DateFromString(),
				DateTo:          te.DateToString(),
				PartOfDay:       te.PartOfDay,
				DurationMinutes: meetingMinutes,
			}); err != nil {
				return cb, err
			}
		}
		return cb, nil
	}

	// The approved meeting could not be created: look for another slot in
	// the range that was asked for. The quotation stays as it was.
	if conv.notice != "" {
		if cal {
			if err := cb.add(ports.ToolCalendarFindFreeSlots, conv.previousSlotArgs(now)); err != nil {
				return cb, err
			}
		}
		return cb, nil
	}

	// Redraft: re-run only what the feedback changes.
	fb := conv.instruction
	if crm {
		prev := conv.previousQuoteArgs()
		customer := extractCustomer(fb)
		period, hasPeriod := detectPeriod(fb)
		if (customer != "" && customer != prev.CustomerName) || (hasPeriod && period != prev.Period) {
			next := prev
			if customer != "" {
				next.CustomerName = customer
			}
			if hasPeriod {
				next.Period = period
			}
			if next.CustomerName != "" {
				if err := cb.add(ports.ToolCRMSearchQuotes, next); err != nil {
					return cb, err
				}
			}
		}
	}
	if cal {
		if te := ParseTimeExpression(fb, now); te.Found() && !te.Past {
			next := conv.previousSlotArgs(now)
			if te.DateFound {
				next.DateFrom, next.DateTo = te.DateFromString(), te.DateToString()
			}
			if te.PartOfDayFound || te.HourFound {
				next.PartOfDay = te.PartOfDay
			}
			next.DurationMinutes = meetingMinutes
			if err := cb.add(ports.ToolCalendarFindFreeSlots, next); err != nil {
				return cb, err
			}
		}
	}
	return cb, nil
}

// widenSearch returns the follow-up calendar_find_free_slots query when the
// only search of this turn found the requested window full: one call
// covering the rest of the last requested day (after a morning) and the
// following widenWorkingDays working days, so the draft still fits in a few
// agent steps.
func widenSearch(conv conversation, tools []ports.ToolSpec, now time.Time) (ports.FreeSlotsArgs, bool) {
	if len(conv.slotQueries) != 1 || !offersTool(tools, ports.ToolCalendarFindFreeSlots) {
		return ports.FreeSlotsArgs{}, false
	}
	q := conv.slotQueries[0]
	res, errMsg := decodeResult[ports.FreeSlotsResult](q.content, true)
	if res == nil || errMsg != "" || len(res.FreeSlots) > 0 {
		return ports.FreeSlotsArgs{}, false
	}
	last := q.args.DateTo
	if last == "" {
		last = q.args.DateFrom
	}
	day, err := time.ParseInLocation(time.DateOnly, last, now.Location())
	if err != nil {
		return ports.FreeSlotsArgs{}, false
	}
	from := day
	if q.args.PartOfDay != ports.PartOfDayMorning {
		from = day.AddDate(0, 0, 1)
	}
	to := day
	for n := 0; n < widenWorkingDays; {
		to = to.AddDate(0, 0, 1)
		if wd := to.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n++
		}
	}
	minutes := q.args.DurationMinutes
	if minutes == 0 {
		minutes = meetingMinutes
	}
	return ports.FreeSlotsArgs{
		DateFrom:        from.Format(time.DateOnly),
		DateTo:          to.Format(time.DateOnly),
		PartOfDay:       ports.PartOfDayAny,
		DurationMinutes: minutes,
	}, true
}

// windowEnd is the end of the requested search window on its last day:
// 12:00 for a morning, otherwise the end of that day.
func windowEnd(q ports.FreeSlotsArgs, loc *time.Location) (time.Time, bool) {
	last := q.DateTo
	if last == "" {
		last = q.DateFrom
	}
	day, err := time.ParseInLocation(time.DateOnly, last, loc)
	if err != nil {
		return time.Time{}, false
	}
	if q.PartOfDay == ports.PartOfDayMorning {
		return day.Add(12 * time.Hour), true
	}
	return day.AddDate(0, 0, 1), true
}

// previousQuoteArgs returns the latest crm_search_quotes arguments, or the
// ones the brief implies.
func (c conversation) previousQuoteArgs() ports.QuoteSearchArgs {
	var a ports.QuoteSearchArgs
	if raw, ok := c.latestArgs[ports.ToolCRMSearchQuotes]; ok && json.Unmarshal([]byte(raw), &a) == nil {
		return a
	}
	return ports.QuoteSearchArgs{CustomerName: extractCustomer(c.brief), Period: periodFromText(c.brief)}
}

// previousSlotArgs returns the latest calendar_find_free_slots arguments, or
// the ones the brief implies.
func (c conversation) previousSlotArgs(now time.Time) ports.FreeSlotsArgs {
	var a ports.FreeSlotsArgs
	if raw, ok := c.latestArgs[ports.ToolCalendarFindFreeSlots]; ok && json.Unmarshal([]byte(raw), &a) == nil && a.DateFrom != "" {
		if a.DurationMinutes == 0 {
			a.DurationMinutes = meetingMinutes
		}
		return a
	}
	te := ParseTimeExpression(c.brief, now)
	return ports.FreeSlotsArgs{
		DateFrom:        te.DateFromString(),
		DateTo:          te.DateToString(),
		PartOfDay:       te.PartOfDay,
		DurationMinutes: meetingMinutes,
	}
}

// decodeResult parses a tool result. It returns (nil, "") when the tool was
// never run and (nil, reason) when the result is an error or unreadable.
func decodeResult[T any](content string, ran bool) (*T, string) {
	if !ran {
		return nil, ""
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &probe); err != nil {
		reason := strings.TrimSpace(content)
		if reason == "" {
			reason = "工具沒有回傳內容"
		}
		return nil, truncateRunes(reason, 60)
	}
	if raw, ok := probe["error"]; ok {
		var msg string
		if json.Unmarshal(raw, &msg) != nil {
			msg = string(raw)
		}
		return nil, truncateRunes(msg, 60)
	}
	var v T
	if err := json.Unmarshal([]byte(content), &v); err != nil {
		return nil, "工具回傳格式無法解析"
	}
	return &v, ""
}

// compose builds the submit_draft arguments from the latest tool results.
func (b *Brain) compose(conv conversation, system string, now time.Time) ports.SubmitDraftArgs {
	var assignee ports.RosterEntry
	if raw, ok := ports.ExtractTag(system, ports.TagAssignee); ok && raw != "" {
		if err := json.Unmarshal([]byte(raw), &assignee); err != nil {
			b.log.Warn("mockllm: malformed assignee in system prompt", "error", err)
		}
	}

	quoteContent, quoteRan := conv.latestResults[ports.ToolCRMSearchQuotes]
	slotContent, slotRan := conv.latestResults[ports.ToolCalendarFindFreeSlots]
	quotes, quoteErr := decodeResult[ports.QuoteSearchResult](quoteContent, quoteRan)
	if conv.notice != "" && !conv.freshResults[ports.ToolCalendarFindFreeSlots] {
		// The only slots known are the ones from before the notice, which
		// include the slot that just failed.
		slotContent, slotRan = "", false
	}
	slots, slotErr := decodeResult[ports.FreeSlotsResult](slotContent, slotRan)

	qargs := conv.previousQuoteArgs()
	customer := qargs.CustomerName
	if customer == "" && quotes != nil {
		customer = quotes.CustomerQuery
	}
	period := periodLabel(qargs.Period)
	if period == "" && quotes != nil && qargs.Period == "" {
		period = quotes.Period.Label
	}

	var (
		out     ports.SubmitDraftArgs
		summary []string
		notes   []string
	)

	if quotes != nil {
		out.Sections = append(out.Sections, quoteSection(*quotes, customer, period))
		if len(quotes.Quotes) > 0 {
			summary = append(summary, fmt.Sprintf("已查到%s%s共 %d 份報價（合計 %s）",
				customer, period, len(quotes.Quotes), domain.FormatTWD(quoteTotal(*quotes))))
		} else {
			summary = append(summary, fmt.Sprintf("查無%s%s的報價紀錄", customer, period))
		}
	} else if quoteErr != "" {
		summary = append(summary, "報價查詢失敗")
		notes = append(notes, "報價查詢失敗："+quoteErr)
	}

	asked := ParseTimeExpression(conv.instruction, now)
	if conv.notice != "" {
		asked = TimeExpression{} // the earliest viable slot of the range
	}
	if asked.Past {
		day := dateRangeLabel(asked.DateFromString(), asked.DateToString())
		if conv.redraft {
			notes = append(notes, fmt.Sprintf("回饋提到的 %s 已經過去，無法改到過去的時段，沿用上一版的時段；如需改期，請提供新的日期。", day))
		} else if mentionsMeeting(conv.brief) {
			summary = append(summary, fmt.Sprintf("交辦的開會日期 %s 已經過去，暫未安排會議", day))
			notes = append(notes, fmt.Sprintf("交辦內容提到的 %s 已經過去，無法安排在過去的時段。請向主管確認新的日期後退回修改，我會重新查詢空檔。", day))
		}
		asked = TimeExpression{} // never pick a slot by a past day's hour
	}

	if slots != nil {
		meetingCustomer, contact := customer, ""
		if meetingCustomer == "" {
			meetingCustomer, contact = extractMeetingParty(conv.brief, append([]string{assignee.Name}, assignee.Aliases...)...)
		}
		title := meetingTitle(meetingCustomer, quotes != nil, conv.brief)
		te := asked
		free := slots.FreeSlots
		rangeLabel := dateRangeLabel(slots.DateFrom, slots.DateTo) + partOfDayLabel(slots.PartOfDay)
		requested, widened := conv.widened()
		if widened {
			// The requested window was full: take the nearest slot after it.
			rangeLabel = dateRangeLabel(requested.DateFrom, requested.DateTo) + partOfDayLabel(requested.PartOfDay)
			if end, ok := windowEnd(requested, now.Location()); ok {
				later := make([]domain.TimeSlot, 0, len(free))
				for _, s := range free {
					if !s.Start.Before(end) {
						later = append(later, s)
					}
				}
				free = later
			}
			te = TimeExpression{}
		}
		chosen, hourMissed := chooseSlot(free, te)
		switch {
		case chosen < 0 && widened:
			summary = append(summary, fmt.Sprintf("%s的行事曆在 %s及之後 %d 個工作天都已排滿，暫未安排會議",
				assigneeLabel(assignee), rangeLabel, widenWorkingDays))
			if conv.notice != "" {
				notes = append(notes, fmt.Sprintf("核准後發現原定的會議無法建立：%s。", noticeReason(conv.notice)))
			}
			notes = append(notes, fmt.Sprintf("%s及之後 %d 個工作天的行事曆都已排滿，因此這次不附會議；如仍需開會，請向主管確認新的日期。",
				rangeLabel, widenWorkingDays))
		case chosen < 0 && conv.notice != "":
			summary = append(summary, fmt.Sprintf("%s的行事曆在原定的 %s 已沒有可行的時段，這次不安排會議",
				assigneeLabel(assignee), rangeLabel))
			notes = append(notes, fmt.Sprintf("核准後發現原定的會議無法建立：%s。重新查詢原定的 %s 後已沒有可行的時段，因此不安排會議；如仍需開會，請向主管確認新的日期。",
				noticeReason(conv.notice), rangeLabel))
		case chosen < 0:
			summary = append(summary, fmt.Sprintf("%s的行事曆在 %s 沒有可用的空檔，暫未安排會議",
				assigneeLabel(assignee), dateRangeLabel(slots.DateFrom, slots.DateTo)))
		default:
			slot := free[chosen]
			out.Meeting = &ports.MeetingArgs{
				Title:     title,
				Start:     slot.Start.Format(time.RFC3339),
				End:       slot.End.Format(time.RFC3339),
				Attendees: attendees(assignee, quotes, meetingCustomer, contact),
				Agenda:    agenda(customer, period, quotes != nil, title),
			}
			when := domain.FormatTimeRange(slot.Start, slot.End)
			summary = append(summary, fmt.Sprintf("會議「%s」：%s", title, when))
			switch {
			case conv.notice != "" && widened:
				notes = append(notes, fmt.Sprintf("核准後發現原定的會議無法建立：%s。", noticeReason(conv.notice)))
			case conv.notice != "":
				notes = append(notes, fmt.Sprintf("核准後發現原定的會議無法建立：%s。已重新查詢原定的 %s，改為目前最早的可行時段 %s。",
					noticeReason(conv.notice), rangeLabel, when))
			}
			if widened {
				notes = append(notes, fmt.Sprintf("%s已無空檔，改提最接近的 %s。", rangeLabel, when))
			}
			if hourMissed {
				notes = append(notes, fmt.Sprintf("指定的 %02d:%02d 沒有空檔，改提該範圍內最早的可行時段。", te.Hour, te.Minute))
			}
			out.Meeting.Alternatives = alternatives(free, chosen)
		}
	} else if slotErr != "" {
		summary = append(summary, "行事曆查詢失敗，暫未安排會議")
		notes = append(notes, "行事曆查詢失敗："+slotErr)
	} else if conv.notice != "" {
		summary = append(summary, "原定的會議無法建立，這次不安排會議")
		notes = append(notes, fmt.Sprintf("核准後發現原定的會議無法建立：%s。目前無法重新查詢行事曆，因此不安排會議。", noticeReason(conv.notice)))
	}

	// The summary states the result only: it is quoted word for word in the
	// boss's closing report, and the reviewer's feedback is shown on the card
	// by the service.
	if body := strings.Join(summary, "，"); body != "" {
		out.Summary = body + "。"
	} else {
		out.Summary = "已閱讀交辦內容，這項工作不需要查詢系統資料，請確認後回覆主管。"
	}
	if conv.redraft && conv.notice == "" && !ParseTimeExpression(conv.instruction, now).Found() &&
		extractCustomer(conv.instruction) == "" {
		if _, ok := detectPeriod(conv.instruction); !ok {
			notes = append(notes, "回饋中沒有可辨識的新時間或查詢條件，沿用上一版的查詢結果。")
		}
	}
	out.Notes = strings.Join(notes, "\n")
	return out
}

// noticeLead is how the service's notice introduces the problem; the
// noticeCutMarkers end the problem where the notice turns to instructions.
const noticeLead = "無法執行："

var noticeCutMarkers = []string{"請重新查詢", "請改選", "，無法建立會議", "，無法建立"}

// noticeReason is the problem a system notice reports, e.g. 「會議時段
// 12/16（三）14:00–15:00 已經開始或已過（現在是 12/16（三）17:31）」, without
// the notice's label and the instructions addressed to the model.
func noticeReason(notice string) string {
	r := collapseSpace(notice)
	if _, after, ok := strings.Cut(r, noticeLead); ok {
		r = after
	} else if strings.HasPrefix(r, "（") {
		if _, after, ok := strings.Cut(r, "）"); ok {
			r = after
		}
	}
	for _, m := range noticeCutMarkers {
		if i := strings.Index(r, m); i > 0 {
			r = r[:i]
		}
	}
	r = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(r), "，。,.；;"))
	if r == "" {
		return "原定方案已無法執行"
	}
	return truncateRunes(r, 120)
}

// partOfDayLabel renders a part_of_day value for summaries.
func partOfDayLabel(part string) string {
	switch part {
	case ports.PartOfDayMorning:
		return "上午"
	case ports.PartOfDayAfternoon:
		return "下午"
	default:
		return ""
	}
}

// quoteSection renders the 報價重點 section.
func quoteSection(res ports.QuoteSearchResult, customer, period string) domain.CardSection {
	sec := domain.CardSection{Title: sectionQuotes}
	if len(res.Quotes) == 0 {
		who := customer
		if who == "" {
			who = "該客戶"
		}
		when := period
		if when == "" {
			when = "查詢期間內"
		}
		sec.Items = []string{fmt.Sprintf("查無%s在%s的報價紀錄", who, when)}
		return sec
	}
	for _, q := range res.Quotes {
		var sb strings.Builder
		sb.WriteString(q.QuoteNo)
		if !q.QuoteDate.IsZero() {
			fmt.Fprintf(&sb, "（%s）", q.QuoteDate.Format("2006/01/02"))
		}
		fmt.Fprintf(&sb, "總額 %s・%s", domain.FormatTWD(q.Total), quoteStatusLabel(q.Status))
		if note := collapseSpace(q.Notes); note != "" {
			sb.WriteString("・" + truncateRunes(note, 30))
		}
		sec.Items = append(sec.Items, sb.String())
	}
	if len(res.Quotes) > 1 {
		sec.Items = append(sec.Items, fmt.Sprintf("合計 %d 份報價，總金額 %s", len(res.Quotes), domain.FormatTWD(quoteTotal(res))))
	}
	return sec
}

// quoteTotal prefers the tool's total and falls back to summing the quotes.
func quoteTotal(res ports.QuoteSearchResult) int64 {
	if res.TotalAmount != 0 {
		return res.TotalAmount
	}
	var sum int64
	for _, q := range res.Quotes {
		sum += q.Total
	}
	return sum
}

// quoteStatusLabel renders a quote status in Traditional Chinese.
func quoteStatusLabel(s domain.QuoteStatus) string {
	switch s {
	case domain.QuoteDraft:
		return "草稿"
	case domain.QuoteSent:
		return "已送出"
	case domain.QuoteNegotiating:
		return "議價中"
	case domain.QuoteWon:
		return "已成交"
	case domain.QuoteLost:
		return "未成交"
	default:
		return string(s)
	}
}

// chooseSlot returns the index of the slot to propose (-1 when none) and
// whether a requested hour could not be honoured.
func chooseSlot(slots []domain.TimeSlot, te TimeExpression) (int, bool) {
	if len(slots) == 0 {
		return -1, false
	}
	if !te.HourFound {
		return 0, false
	}
	for i, s := range slots {
		if s.Start.Hour() == te.Hour && s.Start.Minute() == te.Minute {
			return i, false
		}
	}
	return 0, true
}

// alternatives lists up to maxAlternativeSlots free slots other than
// chosen, as RFC 3339 timestamps in the slots' own (local) offset. They go
// into meeting.alternatives, which the approval card shows as 其他可行時段.
func alternatives(slots []domain.TimeSlot, chosen int) []ports.SlotArgs {
	var out []ports.SlotArgs
	for i, s := range slots {
		if i == chosen {
			continue
		}
		if len(out) == maxAlternativeSlots {
			break
		}
		out = append(out, ports.SlotArgs{Start: s.Start.Format(time.RFC3339), End: s.End.Format(time.RFC3339)})
	}
	return out
}

// meetingTitle names the proposed meeting, e.g. 大安科技報價檢討會.
func meetingTitle(customer string, aboutQuotes bool, brief string) string {
	title := customer
	if aboutQuotes {
		title += "報價"
	}
	title += meetingKind(brief)
	return title
}

// attendees lists the assignee and the customer's contact person: the one
// on the quotation, else the one the brief named (contact).
func attendees(assignee ports.RosterEntry, quotes *ports.QuoteSearchResult, customer, contact string) []string {
	var out []string
	if assignee.Name != "" {
		out = append(out, assignee.Name)
	}
	if quotes == nil {
		if contact != "" && customer != "" {
			out = append(out, fmt.Sprintf("%s（%s）", contact, customer))
		}
		return out
	}
	for _, q := range quotes.Quotes {
		if q.ContactName == "" {
			continue
		}
		company := q.CustomerName
		if company == "" {
			company = customer
		}
		if company != "" {
			out = append(out, fmt.Sprintf("%s（%s）", q.ContactName, company))
		} else {
			out = append(out, q.ContactName)
		}
		break
	}
	return out
}

// agenda is a one-line agenda for the proposed meeting.
func agenda(customer, period string, aboutQuotes bool, title string) string {
	if aboutQuotes {
		return fmt.Sprintf("檢視%s%s報價內容、討論議價空間與後續行動", customer, period)
	}
	return "討論" + title + "相關事項與後續行動"
}

// assigneeLabel names the assignee for summaries.
func assigneeLabel(a ports.RosterEntry) string {
	if a.Name != "" {
		return a.Name
	}
	return "承辦人"
}

// dateRangeLabel renders YYYY-MM-DD dates as M/D or M/D–M/D.
func dateRangeLabel(from, to string) string {
	f, err := time.Parse(time.DateOnly, from)
	if err != nil {
		return from
	}
	label := fmt.Sprintf("%d/%d（%s）", int(f.Month()), f.Day(), domain.WeekdayZH(f))
	t, err := time.Parse(time.DateOnly, to)
	if err != nil || to == from {
		return label
	}
	return label + fmt.Sprintf("–%d/%d（%s）", int(t.Month()), t.Day(), domain.WeekdayZH(t))
}
