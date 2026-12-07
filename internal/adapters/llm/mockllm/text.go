package mockllm

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/ports"
)

// clauseSeparators end a clause when looking for the customer in front of
// a quotation keyword.
const clauseSeparators = "，。,.;；！!？?\n、：:（）()「」"

// customerVerbs precede the customer name ("查一下大安科技…"). The marker that
// ends furthest to the right wins, so 「查一下」 beats 「查」.
var customerVerbs = []string{
	"查一下", "查詢", "查查", "查看", "查", "調出", "調閱", "調一下", "找一下", "找出", "找",
	"整理一下", "整理", "看一下", "看看", "彙整", "拉出", "拉一下", "提供", "確認一下", "確認",
	"給我", "給", "改成", "改為", "換成", "改查", "改看", "需要", "要",
}

// customerPrefixes are fillers trimmed from the front of a candidate name.
var customerPrefixes = []string{
	"一下", "跟", "和", "與", "对", "對", "關於", "有關", "針對", "把", "給", "幫我", "請", "客戶", "廠商",
}

// customerSuffixes are fillers and period words trimmed from the end.
var customerSuffixes = []string{
	"的", "之", "這份", "那份", "最新", "最近", "近期", "過去", "所有", "全部", "歷史", "相關",
	"上一季", "上季", "本季", "這一季", "這季", "上個月", "上月", "這個月", "本月", "今年度", "本年度",
	"今年", "去年", "上半年", "下半年", "第一季", "第二季", "第三季", "第四季",
}

// quoteKeywords mark a quotation request.
var quoteKeywords = []string{"報價", "报价", "quotation", "quote"}

// extractCustomer finds the customer named in front of a quotation keyword
// (「查一下大安科技上季的報價」, 「大安科技的報價」, 「調出大安科技本季報價」) or after
// 「客戶」. It returns "" when no plausible name is found.
func extractCustomer(text string) string {
	lower := strings.ToLower(text)
	for _, kw := range quoteKeywords {
		for start := 0; ; {
			i := strings.Index(lower[start:], kw)
			if i < 0 {
				break
			}
			i += start
			if c := cleanCustomer(lastClause(text[:i])); c != "" {
				return c
			}
			start = i + len(kw)
		}
	}
	if i := strings.Index(text, "客戶"); i >= 0 {
		rest := strings.TrimLeft(text[i+len("客戶"):], " ：:「")
		if c := cleanCustomer(firstClause(rest)); c != "" {
			return c
		}
	}
	return ""
}

func lastClause(s string) string {
	if i := strings.LastIndexAny(s, clauseSeparators); i >= 0 {
		_, size := utf8.DecodeRuneInString(s[i:])
		return s[i+size:]
	}
	return s
}

func firstClause(s string) string {
	if i := strings.IndexAny(s, clauseSeparators); i >= 0 {
		return s[:i]
	}
	return s
}

// cleanCustomer strips verbs, prepositions and period words around a name.
func cleanCustomer(s string) string {
	s = strings.TrimSpace(s)
	for changed := true; changed; {
		changed = false
		for _, suf := range customerSuffixes {
			if strings.HasSuffix(s, suf) {
				s, changed = strings.TrimSpace(strings.TrimSuffix(s, suf)), true
			}
		}
	}
	cut := -1
	for _, v := range customerVerbs {
		if i := strings.LastIndex(s, v); i >= 0 && i+len(v) > cut {
			cut = i + len(v)
		}
	}
	if cut >= 0 {
		s = s[cut:]
	}
	for changed := true; changed; {
		changed = false
		s = strings.TrimSpace(s)
		for _, p := range customerPrefixes {
			if strings.HasPrefix(s, p) {
				s, changed = strings.TrimPrefix(s, p), true
			}
		}
	}
	s = strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	if n := utf8.RuneCountInString(s); n < 2 || n > 20 {
		return ""
	}
	return s
}

// periodKeywords maps period words to QuoteSearchArgs.Period values, longest
// spelling first.
var periodKeywords = []struct{ word, period string }{
	{"上一季", ports.PeriodLastQuarter},
	{"上季", ports.PeriodLastQuarter},
	{"這一季", ports.PeriodThisQuarter},
	{"本季", ports.PeriodThisQuarter},
	{"這季", ports.PeriodThisQuarter},
	{"上個月", ports.PeriodLastMonth},
	{"上月", ports.PeriodLastMonth},
	{"這個月", ports.PeriodThisMonth},
	{"本月", ports.PeriodThisMonth},
	{"今年", ports.PeriodThisYear},
	{"本年度", ports.PeriodThisYear},
}

// detectPeriod returns the quotation period named in text, if any.
func detectPeriod(text string) (string, bool) {
	for _, k := range periodKeywords {
		if strings.Contains(text, k.word) {
			return k.period, true
		}
	}
	return "", false
}

// periodFromText is detectPeriod defaulting to "all".
func periodFromText(text string) string {
	if p, ok := detectPeriod(text); ok {
		return p
	}
	return ports.PeriodAll
}

// periodLabel renders a period value in Traditional Chinese; "" for all.
func periodLabel(period string) string {
	switch period {
	case ports.PeriodLastQuarter:
		return "上一季"
	case ports.PeriodThisQuarter:
		return "本季"
	case ports.PeriodLastMonth:
		return "上個月"
	case ports.PeriodThisMonth:
		return "本月"
	case ports.PeriodThisYear:
		return "今年"
	case ports.PeriodAll, "":
		return ""
	default:
		return period
	}
}

// mentionsQuote reports whether text asks about quotations.
func mentionsQuote(text string) bool {
	lower := strings.ToLower(text)
	for _, kw := range quoteKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// meetingKeywords mark a meeting request (「約」 is checked separately).
var meetingKeywords = []string{"會議", "开会", "開會", "檢討會", "討論", "碰面", "見面", "meeting"}

// notAppointment are words containing 約 that are not about meeting someone.
var notAppointment = []string{"合約", "契約", "大約", "約略", "節約", "條約", "簽約", "約定"}

// mentionsMeeting reports whether text asks for a meeting to be arranged.
func mentionsMeeting(text string) bool {
	lower := strings.ToLower(text)
	for _, kw := range meetingKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	cleaned := text
	for _, w := range notAppointment {
		cleaned = strings.ReplaceAll(cleaned, w, "")
	}
	return strings.Contains(cleaned, "約")
}

// meetingKind is the noun for the requested meeting.
func meetingKind(text string) string {
	switch {
	case strings.Contains(text, "檢討"):
		return "檢討會"
	case strings.Contains(text, "討論"):
		return "討論會議"
	default:
		return "會議"
	}
}

// feedbackMarkers introduce the reviewer's words in a redraft message.
var feedbackMarkers = []string{"回饋：", "回饋:", "修改意見：", "修改意見:", "意見：", "意見:", "feedback:", "Feedback:"}

// extractFeedback returns the reviewer's words from a redraft user message.
// The employee agent wraps them in ports.TagFeedback; inside that block (or,
// for messages without one, in the whole text) anything up to the last
// feedback marker is dropped.
func extractFeedback(text string) string {
	if tagged, ok := ports.ExtractTag(text, ports.TagFeedback); ok {
		text = tagged
	}
	best := -1
	for _, m := range feedbackMarkers {
		if i := strings.LastIndex(text, m); i >= 0 && i+len(m) > best {
			best = i + len(m)
		}
	}
	if best >= 0 {
		text = text[best:]
	}
	return strings.Trim(strings.TrimSpace(text), "「」\"")
}

// truncateRunes shortens s to at most n runes, adding an ellipsis when cut.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// collapseSpace joins all whitespace runs into single spaces.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// progressKeywords mark a question about the state of earlier tasks.
var progressKeywords = []string{
	"進度", "进度", "狀態", "状态", "怎麼樣了", "怎樣了", "如何了", "完成了嗎", "做完了嗎", "好了嗎",
	"處理得如何", "處理得怎樣", "處理好了", "到哪了", "辦好了",
}

// dispatchVerbs signal a new request rather than a progress question.
var dispatchVerbs = []string{"幫我", "叫", "請", "麻煩", "交給", "讓", "安排"}

// isProgressQuestion reports whether text asks how earlier tasks are going.
func isProgressQuestion(text string) bool {
	text = strings.ReplaceAll(text, "請問", "")
	found := false
	for _, k := range progressKeywords {
		if strings.Contains(text, k) {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	for _, v := range dispatchVerbs {
		if strings.Contains(text, v) {
			return false
		}
	}
	return true
}
