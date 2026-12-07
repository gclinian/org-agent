package mockllm

import (
	"testing"

	"github.com/gclinian/org-agent/internal/ports"
)

func TestExtractCustomer(t *testing.T) {
	tests := map[string]string{
		DemoTranscript: "大安科技",
		"大安科技的報價":      "大安科技",
		"調出宏達電子本季報價":   "宏達電子",
		"請幫我查詢 永豐精密 上個月的所有報價":    "永豐精密",
		"任務：大安科技報價查詢與檢討會安排":      "大安科技",
		"改查宏達電子的報價":              "宏達電子",
		"客戶：大安科技，請整理資料":          "大安科技",
		"跟大安科技約個時間":              "",
		"報價":                     "",
		"查一下報價":                  "",
		"幫我找一下Acme Corp上季的quote": "Acme Corp",
		"整理一下我們給大安科技的報價":         "大安科技",
		"約下週三，另外查一下國泰金屬去年的報價單":   "國泰金屬",
	}
	for in, want := range tests {
		if got := extractCustomer(in); got != want {
			t.Errorf("extractCustomer(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDetectPeriod(t *testing.T) {
	tests := []struct {
		text, want string
		ok         bool
	}{
		{"上季的報價", ports.PeriodLastQuarter, true},
		{"上一季", ports.PeriodLastQuarter, true},
		{"本季", ports.PeriodThisQuarter, true},
		{"這季", ports.PeriodThisQuarter, true},
		{"上個月", ports.PeriodLastMonth, true},
		{"上月", ports.PeriodLastMonth, true},
		{"這個月", ports.PeriodThisMonth, true},
		{"本月", ports.PeriodThisMonth, true},
		{"今年", ports.PeriodThisYear, true},
		{"所有報價", "", false},
	}
	for _, tc := range tests {
		got, ok := detectPeriod(tc.text)
		if got != tc.want || ok != tc.ok {
			t.Errorf("detectPeriod(%q) = %q, %v; want %q, %v", tc.text, got, ok, tc.want, tc.ok)
		}
	}
	if got := periodFromText("沒有期間"); got != ports.PeriodAll {
		t.Errorf("periodFromText default = %q, want %q", got, ports.PeriodAll)
	}
}

func TestMentionsMeeting(t *testing.T) {
	tests := map[string]bool{
		DemoTranscript:       true,
		"安排一個會議":             true,
		"跟他們討論一下":            true,
		"schedule a Meeting": true,
		"幫我預約下週":             true,
		"查一下合約內容":            false,
		"大約多少錢":              false,
		"查一下報價":              false,
	}
	for in, want := range tests {
		if got := mentionsMeeting(in); got != want {
			t.Errorf("mentionsMeeting(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestIsProgressQuestion(t *testing.T) {
	tests := map[string]bool{
		"目前進度如何？":     true,
		"請問那件事處理得如何了": true,
		"報價的事情怎麼樣了":   true,
		"幫我叫小明整理進度報告": false,
		"查一下大安科技的報價":  false,
		"小明那邊完成了嗎":    true,
		"麻煩美華追一下狀態":   false,
	}
	for in, want := range tests {
		if got := isProgressQuestion(in); got != want {
			t.Errorf("isProgressQuestion(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestExtractFeedback(t *testing.T) {
	tests := map[string]string{
		"改成下週四早上":                        "改成下週四早上",
		"主管退回修改。回饋：改成下週四早上":              "改成下週四早上",
		"上一版：12/16（三）14:00\n修改意見：「改到明天」": "改到明天",
	}
	for in, want := range tests {
		if got := extractFeedback(in); got != want {
			t.Errorf("extractFeedback(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("大安科技", 10); got != "大安科技" {
		t.Errorf("short string changed: %q", got)
	}
	if got := truncateRunes("大安科技股份有限公司", 4); got != "大安科技…" {
		t.Errorf("truncateRunes = %q", got)
	}
}
