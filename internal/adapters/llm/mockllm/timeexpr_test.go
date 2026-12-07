package mockllm

import (
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// demoNow is Tuesday 2026-12-08 10:00 in Taipei.
var demoNow = time.Date(2026, 12, 8, 10, 0, 0, 0, time.FixedZone("Asia/Taipei", 8*3600))

func TestParseTimeExpression(t *testing.T) {
	tests := []struct {
		text       string
		from, to   string
		dateFound  bool
		part       string
		partFound  bool
		hourFound  bool
		hour, mins int
	}{
		{text: "下週三下午", from: "2026-12-16", to: "2026-12-16", dateFound: true, part: ports.PartOfDayAfternoon, partFound: true},
		{text: "改成下週四早上", from: "2026-12-17", to: "2026-12-17", dateFound: true, part: ports.PartOfDayMorning, partFound: true},
		{text: "下星期五", from: "2026-12-18", to: "2026-12-18", dateFound: true, part: ports.PartOfDayAny},
		{text: "下禮拜一上午", from: "2026-12-14", to: "2026-12-14", dateFound: true, part: ports.PartOfDayMorning, partFound: true},
		{text: "禮拜天", from: "2026-12-13", to: "2026-12-13", dateFound: true, part: ports.PartOfDayAny},
		{text: "星期日", from: "2026-12-13", to: "2026-12-13", dateFound: true, part: ports.PartOfDayAny},
		{text: "週三", from: "2026-12-09", to: "2026-12-09", dateFound: true, part: ports.PartOfDayAny},
		{text: "這週二", from: "2026-12-08", to: "2026-12-08", dateFound: true, part: ports.PartOfDayAny},
		{text: "本週一", from: "2026-12-14", to: "2026-12-14", dateFound: true, part: ports.PartOfDayAny},
		{text: "這禮拜五下午", from: "2026-12-11", to: "2026-12-11", dateFound: true, part: ports.PartOfDayAfternoon, partFound: true},
		{text: "下下週二", from: "2026-12-22", to: "2026-12-22", dateFound: true, part: ports.PartOfDayAny},
		{text: "下週", from: "2026-12-14", to: "2026-12-18", dateFound: true, part: ports.PartOfDayAny},
		{text: "這週找時間", from: "2026-12-08", to: "2026-12-11", dateFound: true, part: ports.PartOfDayAny},
		{text: "今天", from: "2026-12-08", to: "2026-12-08", dateFound: true, part: ports.PartOfDayAny},
		{text: "明天", from: "2026-12-09", to: "2026-12-09", dateFound: true, part: ports.PartOfDayAny},
		{text: "後天早上", from: "2026-12-10", to: "2026-12-10", dateFound: true, part: ports.PartOfDayMorning, partFound: true},
		{text: "12/24", from: "2026-12-24", to: "2026-12-24", dateFound: true, part: ports.PartOfDayAny},
		{text: "１２／２４", from: "2026-12-24", to: "2026-12-24", dateFound: true, part: ports.PartOfDayAny},
		{text: "12月24日下午", from: "2026-12-24", to: "2026-12-24", dateFound: true, part: ports.PartOfDayAfternoon, partFound: true},
		{text: "1/5", from: "2027-01-05", to: "2027-01-05", dateFound: true, part: ports.PartOfDayAny},
		{text: "12/1", from: "2027-12-01", to: "2027-12-01", dateFound: true, part: ports.PartOfDayAny},
		{text: "2/30", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAny},
		{text: "2027/1/4", from: "2027-01-04", to: "2027-01-04", dateFound: true, part: ports.PartOfDayAny},
		{text: "明天下午3點", from: "2026-12-09", to: "2026-12-09", dateFound: true, part: ports.PartOfDayAfternoon, partFound: true, hourFound: true, hour: 15},
		{text: "下週四上午10點", from: "2026-12-17", to: "2026-12-17", dateFound: true, part: ports.PartOfDayMorning, partFound: true, hourFound: true, hour: 10},
		{text: "改到10:00", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayMorning, hourFound: true, hour: 10},
		{text: "3點半", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAfternoon, hourFound: true, hour: 15, mins: 30},
		{text: "下午三點半", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAfternoon, partFound: true, hourFound: true, hour: 15, mins: 30},
		{text: "早上十點", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayMorning, partFound: true, hourFound: true, hour: 10},
		{text: "14點15分", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAfternoon, hourFound: true, hour: 14, mins: 15},
		{text: "快一點處理", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAny},
		{text: "下午", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAfternoon, partFound: true},
		{text: "請盡快處理", from: "2026-12-09", to: "2026-12-15", part: ports.PartOfDayAny},
		{text: "幫我叫小明查一下大安科技上季的報價，順便約下週三下午跟他們開檢討會。", from: "2026-12-16", to: "2026-12-16", dateFound: true, part: ports.PartOfDayAfternoon, partFound: true},
	}
	for _, tc := range tests {
		t.Run(tc.text, func(t *testing.T) {
			got := ParseTimeExpression(tc.text, demoNow)
			if got.DateFromString() != tc.from || got.DateToString() != tc.to {
				t.Errorf("range = %s..%s, want %s..%s", got.DateFromString(), got.DateToString(), tc.from, tc.to)
			}
			if got.DateFound != tc.dateFound {
				t.Errorf("DateFound = %v, want %v", got.DateFound, tc.dateFound)
			}
			if got.PartOfDay != tc.part || got.PartOfDayFound != tc.partFound {
				t.Errorf("part = %q (found %v), want %q (found %v)", got.PartOfDay, got.PartOfDayFound, tc.part, tc.partFound)
			}
			if got.HourFound != tc.hourFound || got.Hour != tc.hour || got.Minute != tc.mins {
				t.Errorf("hour = %v %02d:%02d, want %v %02d:%02d", got.HourFound, got.Hour, got.Minute, tc.hourFound, tc.hour, tc.mins)
			}
			wantFound := tc.dateFound || tc.partFound || tc.hourFound
			if got.Found() != wantFound {
				t.Errorf("Found() = %v, want %v", got.Found(), wantFound)
			}
			if got.From.Location() != demoNow.Location() {
				t.Errorf("From location = %v, want %v", got.From.Location(), demoNow.Location())
			}
		})
	}
}

func TestParseTimeExpressionFromWeekend(t *testing.T) {
	saturday := time.Date(2026, 12, 12, 9, 0, 0, 0, demoNow.Location())
	tests := []struct{ text, from, to string }{
		{"這週", "2026-12-14", "2026-12-18"},
		{"週一", "2026-12-14", "2026-12-14"},
		{"週日", "2026-12-13", "2026-12-13"},
		{"下週一", "2026-12-14", "2026-12-14"},
		{"沒有日期", "2026-12-14", "2026-12-18"},
	}
	for _, tc := range tests {
		got := ParseTimeExpression(tc.text, saturday)
		if got.DateFromString() != tc.from || got.DateToString() != tc.to {
			t.Errorf("%s: range = %s..%s, want %s..%s", tc.text, got.DateFromString(), got.DateToString(), tc.from, tc.to)
		}
	}
}

func TestHanziNumber(t *testing.T) {
	tests := map[string]int{"一": 1, "兩": 2, "九": 9, "十": 10, "十一": 11, "十二": 12, "二十": 20, "二十三": 23}
	for in, want := range tests {
		if got, ok := hanziNumber(in); !ok || got != want {
			t.Errorf("hanziNumber(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "一二", "十十", "百", "一十二三"} {
		if _, ok := hanziNumber(bad); ok {
			t.Errorf("hanziNumber(%q) succeeded, want failure", bad)
		}
	}
}

// TestParseTimeExpressionPastDays checks that days before the reference
// date are recognised as past instead of being rolled into the future.
func TestParseTimeExpressionPastDays(t *testing.T) {
	tests := []struct {
		text string
		day  string
		past bool
	}{
		{"昨天下午", "2026-12-07", true},
		{"昨日", "2026-12-07", true},
		{"前天", "2026-12-06", true},
		{"大前天早上", "2026-12-05", true},
		{"上週三下午", "2026-12-02", true},
		{"上星期一", "2026-11-30", true},
		{"上禮拜天", "2026-12-06", true},
		{"上上週五", "2026-11-27", true},
		// Another, current date wins over a past one wherever it appears.
		{"昨天客戶來電，約下週三下午開會", "2026-12-16", false},
		{"上週三談過，這週五再約", "2026-12-11", false},
		// Unchanged: a bare weekday is this week's or next week's.
		{"週三", "2026-12-09", false},
	}
	for _, tc := range tests {
		e := ParseTimeExpression(tc.text, demoNow)
		if !e.DateFound || e.Past != tc.past || e.DateFromString() != tc.day || e.DateToString() != tc.day {
			t.Errorf("%q: from %s to %s found %v past %v, want %s past %v",
				tc.text, e.DateFromString(), e.DateToString(), e.DateFound, e.Past, tc.day, tc.past)
		}
	}
	if e := ParseTimeExpression("下週三", demoNow); e.Past {
		t.Error("下週三 must not be past")
	}
}
