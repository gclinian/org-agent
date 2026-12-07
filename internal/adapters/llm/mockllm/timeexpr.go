package mockllm

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// TimeExpression is the result of ParseTimeExpression.
//
// From and To are inclusive local dates at midnight in the location of the
// reference time. They are always set: when DateFound is false they span the
// next five working days after the reference date.
type TimeExpression struct {
	From time.Time
	To   time.Time
	// DateFound reports whether the text named a day or a week.
	DateFound bool
	// Past reports that the only dates the text names lie before the
	// reference day (昨天, 前天, 上週三 …). From and To are then that past
	// day, which a meeting cannot be scheduled on; callers explain or ask
	// instead of moving it into the future.
	Past bool

	// PartOfDay is one of ports.PartOfDayMorning, ports.PartOfDayAfternoon
	// or ports.PartOfDayAny. Without an explicit word it is derived from the
	// hour when one was given, and is "any" otherwise.
	PartOfDay string
	// PartOfDayFound reports whether the text contained a part-of-day word
	// such as 早上, 上午 or 下午.
	PartOfDayFound bool

	// Hour (0–23) and Minute are set when HourFound is true.
	Hour      int
	Minute    int
	HourFound bool
}

// Found reports whether the text contained any date, part of day or hour.
func (e TimeExpression) Found() bool {
	return e.DateFound || e.PartOfDayFound || e.HourFound
}

// DateFromString returns From as YYYY-MM-DD.
func (e TimeExpression) DateFromString() string { return e.From.Format(time.DateOnly) }

// DateToString returns To as YYYY-MM-DD.
func (e TimeExpression) DateToString() string { return e.To.Format(time.DateOnly) }

const weekMarker = `(?:週|周|星期|禮拜|礼拜)`

var (
	reRelativeDay = regexp.MustCompile(`今天|今日|明天|明日|大後天|大后天|後天|后天`)
	rePastDay     = regexp.MustCompile(`大前天|前天|昨天|昨日`)
	rePastWeekday = regexp.MustCompile(`(上上|上)` + weekMarker + `([一二三四五六日天])`)
	reWeekday     = regexp.MustCompile(`(下下|下|這|这|本)?` + weekMarker + `([一二三四五六日天])`)
	reBareWeek    = regexp.MustCompile(`(下下|下|這|这|本)` + weekMarker)
	reFullDate    = regexp.MustCompile(`(\d{4})[/-](\d{1,2})[/-](\d{1,2})`)
	reSlashDate   = regexp.MustCompile(`(\d{1,2})/(\d{1,2})`)
	reCJKDate     = regexp.MustCompile(`(\d{1,2})月(\d{1,2})[日號号]?`)

	rePartOfDay = regexp.MustCompile(`早上|上午|早晨|中午|下午|晚上`)

	reClock      = regexp.MustCompile(`(\d{1,2}):(\d{2})`)
	reDigitHour  = regexp.MustCompile(`(\d{1,2})\s*(?:點|点)(?:\s*(半)|\s*(\d{1,2})\s*分)?`)
	reHanziHour  = regexp.MustCompile(`(?:早上|上午|中午|下午|晚上)\s*([一二兩两三四五六七八九十]{1,3})\s*(?:點|点)(半)?`)
	fullWidthMap = strings.NewReplacer(
		"０", "0", "１", "1", "２", "2", "３", "3", "４", "4",
		"５", "5", "６", "6", "７", "7", "８", "8", "９", "9",
		"／", "/", "：", ":", "－", "-",
	)
)

// ParseTimeExpression extracts a date range, a part of day and an optional
// clock time from Traditional Chinese text, relative to now (whose location
// is used for all date maths). Weeks run Monday to Sunday.
//
// Supported dates: 今天, 明天, 後天, 大後天; 下週X / 下星期X / 下禮拜X (weekday X
// of next calendar week); 這週X / 本週X / 這禮拜X / 週X / 星期X / 禮拜X (weekday
// X of this calendar week, or of next week when that day has passed), with X
// in 一二三四五六日天; a bare 下週 (Monday to Friday of next week) or 這週 (the
// remaining working days of this week); M/D, M月D日 and YYYY/M/D (this year,
// or next year when already past). When several dates appear the leftmost
// wins. Without any date the range is the next five working days.
//
// Past days (昨天, 前天, 大前天, 上週X, 上上週X) are recognised so that they are
// never mistaken for a future day: they count only when the text names no
// other date, and then set Past.
//
// Part of day: 早上 / 上午 -> morning, 下午 -> afternoon, otherwise any.
// Clock times: 10點, 10:00, 下午3點, 三點半, 10點15分. An hour from 1 to 7
// without a morning word is read as p.m., as people mean in a business day.
func ParseTimeExpression(text string, now time.Time) TimeExpression {
	text = fullWidthMap.Replace(text)
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	var e TimeExpression
	if from, to, ok := parseDate(text, today); ok {
		e.From, e.To, e.DateFound = from, to, true
	} else if day, ok := parsePastDay(text, today); ok {
		e.From, e.To, e.DateFound, e.Past = day, day, true, true
	} else {
		e.From, e.To = nextWorkingDays(today, 5)
	}

	e.PartOfDay = ports.PartOfDayAny
	pmWord := false
	amWord := false
	if w := rePartOfDay.FindString(text); w != "" {
		e.PartOfDayFound = true
		switch w {
		case "早上", "上午", "早晨":
			e.PartOfDay = ports.PartOfDayMorning
			amWord = true
		case "下午":
			e.PartOfDay = ports.PartOfDayAfternoon
			pmWord = true
		case "晚上":
			pmWord = true
		}
	}

	if h, m, ok := parseClock(text); ok {
		switch {
		case pmWord && h < 12:
			h += 12
		case !amWord && !e.PartOfDayFound && h >= 1 && h <= 7:
			h += 12
		}
		if h <= 23 {
			e.Hour, e.Minute, e.HourFound = h, m, true
			if !e.PartOfDayFound {
				switch {
				case h < 12:
					e.PartOfDay = ports.PartOfDayMorning
				case h >= 13:
					e.PartOfDay = ports.PartOfDayAfternoon
				}
			}
		}
	}
	return e
}

type dateCandidate struct {
	pos, length int
	from, to    time.Time
}

// parseDate returns the leftmost (then longest) valid date expression.
func parseDate(text string, today time.Time) (time.Time, time.Time, bool) {
	var best *dateCandidate
	consider := func(c dateCandidate) {
		if best == nil || c.pos < best.pos || (c.pos == best.pos && c.length > best.length) {
			cc := c
			best = &cc
		}
	}

	for _, loc := range reRelativeDay.FindAllStringIndex(text, -1) {
		offset := 0
		switch text[loc[0]:loc[1]] {
		case "明天", "明日":
			offset = 1
		case "後天", "后天":
			offset = 2
		case "大後天", "大后天":
			offset = 3
		}
		d := today.AddDate(0, 0, offset)
		consider(dateCandidate{loc[0], loc[1] - loc[0], d, d})
	}

	monday := today.AddDate(0, 0, -mondayIndex(today.Weekday()))
	for _, m := range reWeekday.FindAllStringSubmatchIndex(text, -1) {
		if strings.HasSuffix(text[:m[0]], "上") {
			continue // 上週三 is last week's, see parsePastDay
		}
		prefix := ""
		if m[2] >= 0 {
			prefix = text[m[2]:m[3]]
		}
		idx := weekdayCharIndex(text[m[4]:m[5]])
		var d time.Time
		switch prefix {
		case "下":
			d = monday.AddDate(0, 0, 7+idx)
		case "下下":
			d = monday.AddDate(0, 0, 14+idx)
		default:
			d = monday.AddDate(0, 0, idx)
			if d.Before(today) {
				d = d.AddDate(0, 0, 7)
			}
		}
		consider(dateCandidate{m[0], m[1] - m[0], d, d})
	}

	for _, m := range reBareWeek.FindAllStringSubmatchIndex(text, -1) {
		var from, to time.Time
		switch text[m[2]:m[3]] {
		case "下":
			from, to = monday.AddDate(0, 0, 7), monday.AddDate(0, 0, 11)
		case "下下":
			from, to = monday.AddDate(0, 0, 14), monday.AddDate(0, 0, 18)
		default: // this week: the remaining working days
			friday := monday.AddDate(0, 0, 4)
			from, to = today, friday
			if from.Before(monday) {
				from = monday
			}
			if from.After(friday) {
				from, to = monday.AddDate(0, 0, 7), monday.AddDate(0, 0, 11)
			}
			for from.Weekday() == time.Saturday || from.Weekday() == time.Sunday {
				from = from.AddDate(0, 0, 1)
			}
		}
		consider(dateCandidate{m[0], m[1] - m[0], from, to})
	}

	for _, m := range reFullDate.FindAllStringSubmatchIndex(text, -1) {
		y, _ := strconv.Atoi(text[m[2]:m[3]])
		mo, _ := strconv.Atoi(text[m[4]:m[5]])
		day, _ := strconv.Atoi(text[m[6]:m[7]])
		if d, ok := makeDate(y, mo, day, today.Location()); ok {
			consider(dateCandidate{m[0], m[1] - m[0], d, d})
		}
	}

	for _, re := range []*regexp.Regexp{reSlashDate, reCJKDate} {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			mo, _ := strconv.Atoi(text[m[2]:m[3]])
			day, _ := strconv.Atoi(text[m[4]:m[5]])
			d, ok := makeDate(today.Year(), mo, day, today.Location())
			if !ok {
				continue
			}
			if d.Before(today) {
				if d, ok = makeDate(today.Year()+1, mo, day, today.Location()); !ok {
					continue
				}
			}
			consider(dateCandidate{m[0], m[1] - m[0], d, d})
		}
	}

	if best == nil {
		return time.Time{}, time.Time{}, false
	}
	return best.from, best.to, true
}

// parsePastDay returns the leftmost day before today that text names.
func parsePastDay(text string, today time.Time) (time.Time, bool) {
	pos := -1
	var day time.Time
	consider := func(p int, d time.Time) {
		if pos < 0 || p < pos {
			pos, day = p, d
		}
	}
	for _, loc := range rePastDay.FindAllStringIndex(text, -1) {
		offset := -1
		switch text[loc[0]:loc[1]] {
		case "前天":
			offset = -2
		case "大前天":
			offset = -3
		}
		consider(loc[0], today.AddDate(0, 0, offset))
	}
	monday := today.AddDate(0, 0, -mondayIndex(today.Weekday()))
	for _, m := range rePastWeekday.FindAllStringSubmatchIndex(text, -1) {
		weeks := -7
		if text[m[2]:m[3]] == "上上" {
			weeks = -14
		}
		consider(m[0], monday.AddDate(0, 0, weeks+weekdayCharIndex(text[m[4]:m[5]])))
	}
	return day, pos >= 0
}

// makeDate builds a date and rejects impossible ones such as 2/30.
func makeDate(y, m, d int, loc *time.Location) (time.Time, bool) {
	if m < 1 || m > 12 || d < 1 || d > 31 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, loc)
	if t.Month() != time.Month(m) || t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

// nextWorkingDays returns the first and the n-th weekday after today.
func nextWorkingDays(today time.Time, n int) (time.Time, time.Time) {
	var from, to time.Time
	d := today
	for count := 0; count < n; {
		d = d.AddDate(0, 0, 1)
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			continue
		}
		if count == 0 {
			from = d
		}
		to = d
		count++
	}
	return from, to
}

// mondayIndex maps a weekday to its offset from Monday (Monday 0 … Sunday 6).
func mondayIndex(w time.Weekday) int { return (int(w) + 6) % 7 }

// weekdayCharIndex maps 一…六, 日, 天 to an offset from Monday.
func weekdayCharIndex(s string) int {
	switch s {
	case "一":
		return 0
	case "二":
		return 1
	case "三":
		return 2
	case "四":
		return 3
	case "五":
		return 4
	case "六":
		return 5
	default: // 日, 天
		return 6
	}
}

// parseClock returns the leftmost clock time in text.
func parseClock(text string) (hour, minute int, ok bool) {
	pos := -1
	set := func(p, h, m int) {
		if h < 0 || h > 23 || m < 0 || m > 59 {
			return
		}
		if pos < 0 || p < pos {
			pos, hour, minute, ok = p, h, m, true
		}
	}
	if m := reClock.FindStringSubmatchIndex(text); m != nil {
		h, _ := strconv.Atoi(text[m[2]:m[3]])
		mi, _ := strconv.Atoi(text[m[4]:m[5]])
		set(m[0], h, mi)
	}
	if m := reDigitHour.FindStringSubmatchIndex(text); m != nil {
		h, _ := strconv.Atoi(text[m[2]:m[3]])
		mi := 0
		switch {
		case m[4] >= 0:
			mi = 30
		case m[6] >= 0:
			mi, _ = strconv.Atoi(text[m[6]:m[7]])
		}
		set(m[0], h, mi)
	}
	if m := reHanziHour.FindStringSubmatchIndex(text); m != nil {
		if h, good := hanziNumber(text[m[2]:m[3]]); good {
			mi := 0
			if m[4] >= 0 {
				mi = 30
			}
			set(m[0], h, mi)
		}
	}
	return hour, minute, ok
}

// hanziNumber parses a Chinese numeral from 1 to 99 (一, 兩, 十, 十二, 二十三).
func hanziNumber(s string) (int, bool) {
	digit := map[rune]int{'一': 1, '二': 2, '兩': 2, '两': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	rs := []rune(s)
	if len(rs) == 0 {
		return 0, false
	}
	tenAt := -1
	for i, r := range rs {
		if r == '十' {
			if tenAt >= 0 {
				return 0, false
			}
			tenAt = i
		} else if _, ok := digit[r]; !ok {
			return 0, false
		}
	}
	if tenAt < 0 {
		if len(rs) != 1 {
			return 0, false
		}
		return digit[rs[0]], true
	}
	tens, units := 1, 0
	switch tenAt {
	case 0:
	case 1:
		tens = digit[rs[0]]
	default:
		return 0, false
	}
	switch len(rs) - tenAt - 1 {
	case 0:
	case 1:
		units = digit[rs[tenAt+1]]
	default:
		return 0, false
	}
	return tens*10 + units, true
}
