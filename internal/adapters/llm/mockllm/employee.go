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

// maxAlternativeSlots bounds the 其他可行時段 section.
const maxAlternativeSlots = 2

// Section titles of a submitted draft.
const (
	sectionQuotes       = "報價重點"
	sectionAlternatives = "其他可行時段"
)

// conversation is an employee transcript as Brain sees it.
type conversation struct {
	// brief is the first user message; instruction is the last one (on a
	// redraft reduced to the reviewer's words).
	brief       string
	instruction string
	redraft     bool
	// needsPlan is true when no tool result follows the last user message.
	needsPlan bool
	// latestArgs and latestResults hold, per tool name, the arguments of the
	// latest call and the content of the latest result anywhere in the
	// transcript.
	latestArgs    map[string]string
	latestResults map[string]string
}

func newConversation(msgs []domain.ChatMessage) conversation {
	c := conversation{
		latestArgs:    map[string]string{},
		latestResults: map[string]string{},
	}
	first, last := firstUserIndex(msgs), lastUserIndex(msgs)
	if first >= 0 {
		c.brief = msgs[first].Content
		c.instruction = msgs[last].Content
		c.redraft = last != first
		if c.redraft {
			c.instruction = extractFeedback(c.instruction)
		}
	}
	c.needsPlan = true
	callNames := map[string]string{}
	for i, m := range msgs {
		switch m.Role {
		case domain.ChatRoleAssistant:
			for _, tc := range m.ToolCalls {
				callNames[tc.ID] = tc.Name
				c.latestArgs[tc.Name] = tc.Arguments
			}
		case domain.ChatRoleTool:
			name := m.Name
			if name == "" {
				name = callNames[m.ToolCallID]
			}
			if name != "" {
				c.latestResults[name] = m.Content
			}
			if i > last {
				c.needsPlan = false
			}
		}
	}
	return c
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
		if te := ParseTimeExpression(fb, now); te.Found() {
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

	if slots != nil {
		title := meetingTitle(customer, quotes != nil, conv.brief)
		te := ParseTimeExpression(conv.instruction, now)
		chosen, hourMissed := chooseSlot(slots.FreeSlots, te)
		if chosen < 0 {
			summary = append(summary, fmt.Sprintf("%s的行事曆在 %s 沒有可用的空檔，暫未安排會議",
				assigneeLabel(assignee), dateRangeLabel(slots.DateFrom, slots.DateTo)))
		} else {
			slot := slots.FreeSlots[chosen]
			out.Meeting = &ports.MeetingArgs{
				Title:     title,
				Start:     slot.Start.Format(time.RFC3339),
				End:       slot.End.Format(time.RFC3339),
				Attendees: attendees(assignee, quotes, customer),
				Agenda:    agenda(customer, period, quotes != nil, title),
			}
			summary = append(summary, fmt.Sprintf("建議於 %s 召開「%s」",
				domain.FormatTimeRange(slot.Start, slot.End), title))
			if hourMissed {
				notes = append(notes, fmt.Sprintf("指定的 %02d:%02d 沒有空檔，改提該範圍內最早的可行時段。", te.Hour, te.Minute))
			}
			if alt := alternatives(slots.FreeSlots, chosen); len(alt) > 0 {
				out.Sections = append(out.Sections, domain.CardSection{Title: sectionAlternatives, Items: alt})
			}
		}
	} else if slotErr != "" {
		summary = append(summary, "行事曆查詢失敗，暫未安排會議")
		notes = append(notes, "行事曆查詢失敗："+slotErr)
	}

	body := strings.Join(summary, "，")
	switch {
	case conv.redraft && body != "":
		out.Summary = fmt.Sprintf("已依回饋「%s」調整草稿：%s。", truncateRunes(conv.instruction, 40), body)
	case conv.redraft:
		out.Summary = fmt.Sprintf("已依回饋「%s」調整草稿，請確認。", truncateRunes(conv.instruction, 40))
	case body != "":
		out.Summary = body + "。"
	default:
		out.Summary = "已閱讀交辦內容，這項工作不需要查詢系統資料，請確認後回覆主管。"
	}
	if conv.redraft && !ParseTimeExpression(conv.instruction, now).Found() &&
		extractCustomer(conv.instruction) == "" {
		if _, ok := detectPeriod(conv.instruction); !ok {
			notes = append(notes, "回饋中沒有可辨識的新時間或查詢條件，沿用上一版的查詢結果。")
		}
	}
	out.Notes = strings.Join(notes, "\n")
	return out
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

// alternatives lists up to maxAlternativeSlots free slots other than chosen.
func alternatives(slots []domain.TimeSlot, chosen int) []string {
	var out []string
	for i, s := range slots {
		if i == chosen {
			continue
		}
		if len(out) == maxAlternativeSlots {
			break
		}
		out = append(out, domain.FormatTimeRange(s.Start, s.End))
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

// attendees lists the assignee and the customer's contact person.
func attendees(assignee ports.RosterEntry, quotes *ports.QuoteSearchResult, customer string) []string {
	var out []string
	if assignee.Name != "" {
		out = append(out, assignee.Name)
	}
	if quotes == nil {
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
