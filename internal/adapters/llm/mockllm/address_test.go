package mockllm

import (
	"strings"
	"testing"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// officeRoster is the demo team the offline server runs with.
var officeRoster = []ports.RosterEntry{
	{ID: "emp-xiaoming", Name: "王小明", Aliases: []string{"小明", "Ming"}},
	{ID: "emp-xiaohua", Name: "陳小華", Aliases: []string{"小華"}},
	{ID: "emp-meiling", Name: "張美玲", Aliases: []string{"美玲", "小美"}},
	{ID: "emp-ajie", Name: "李志傑", Aliases: []string{"阿傑"}},
}

// Only the person a sentence addresses gets a task; colleagues mentioned as
// context (on leave, a recipient, someone to meet) get none.
func TestBrainSupervisorDispatchesOnlyTheAddressee(t *testing.T) {
	for _, tc := range []struct {
		text, title string
	}{
		{"小華今天請假，請小明幫她查一下宏遠電子上季的報價", "宏遠電子報價查詢"},
		{"請小明把大安科技上季的報價寄給美玲", "大安科技報價查詢"},
		{"叫小明約小華下週三下午一起跟大安科技開檢討會", "大安科技檢討會安排"},
		{"請小明幫小華查一下大安科技的報價", "大安科技報價查詢"},
		{"請小明約下週三跟宏遠電子開會，美華也一起出席", "宏遠電子會議安排"},
		{"請小明跟阿傑一起整理年終客戶名單", "跟阿傑一起整理年終客戶名單"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			_, got := superviseTurns(t, officeRoster, tc.text)
			if len(got) != 1 {
				t.Fatalf("dispatches = %+v, want one for 王小明", got)
			}
			if got[0].AssigneeID != "emp-xiaoming" || got[0].Instructions != tc.text || got[0].Title != tc.title {
				t.Errorf("dispatch = %+v, want 王小明 with the whole sentence and title %q", got[0], tc.title)
			}
		})
	}
}

func TestBrainSupervisorStillDispatchesEveryAddressee(t *testing.T) {
	for _, tc := range []struct {
		text string
		ids  []string
	}{
		{"請小明和小華一起整理年終客戶名單", []string{"emp-xiaoming", "emp-xiaohua"}},
		{"叫小明查大安科技上季報價，再叫美玲約宏遠電子下週二下午開會", []string{"emp-xiaoming", "emp-meiling"}},
		{"小明，幫我查一下大安科技上季報價；阿傑：整理年終客戶名單", []string{"emp-xiaoming", "emp-ajie"}},
		{"另外小華幫我整理出貨排程", []string{"emp-xiaohua"}},
		{"這件事交給阿傑處理：整理年終客戶名單", []string{"emp-ajie"}},
		{"把年終客戶名單給阿傑處理", []string{"emp-ajie"}},
		{"麻煩美玲確認大安科技的付款條件", []string{"emp-meiling"}},
	} {
		t.Run(tc.text, func(t *testing.T) {
			_, got := superviseTurns(t, officeRoster, tc.text)
			var ids []string
			for _, d := range got {
				ids = append(ids, d.AssigneeID)
			}
			if strings.Join(ids, ",") != strings.Join(tc.ids, ",") {
				t.Fatalf("assignees = %v, want %v (%+v)", ids, tc.ids, got)
			}
		})
	}
}

// Courtesy and chit-chat get a short acknowledgement that is not a
// question, so a name sent next is not taken as the assignee of 「好，謝謝」.
func TestBrainSupervisorCourtesyIsNotAQuestion(t *testing.T) {
	ack := "收到！\n・已交辦給王小明的助理處理：#7F3A2B\n助理整理好後會先請承辦人確認，確認後再向您回報結果。"
	for _, text := range []string{"謝謝", "好，謝謝", "OK", "ok 收到", "收到", "辛苦了！", "了解", "好的👍", "麻煩你了"} {
		t.Run(text, func(t *testing.T) {
			resp, got := superviseTurns(t, officeRoster, DemoTranscript, ack, text)
			reply := resp.Message.Content
			if len(got) != 0 || reply == "" || endsWithQuestion(reply) || strings.Contains(reply, "無法判斷") {
				t.Fatalf("dispatches = %+v reply = %q, want a short acknowledgement without a question", got, reply)
			}
			// The name typed next is not an answer to anything.
			resp, got = superviseTurns(t, officeRoster, DemoTranscript, ack, text, reply, "小華")
			if len(got) != 0 {
				t.Fatalf("「%s」 then 「小華」 dispatched %+v", text, got)
			}
			if !strings.Contains(resp.Message.Content, "陳小華") || !strings.Contains(resp.Message.Content, "什麼事") {
				t.Errorf("reply to a bare name = %q, want the what-question", resp.Message.Content)
			}
		})
	}
}

func TestBrainSupervisorAsksWhoOnlyForWork(t *testing.T) {
	for _, text := range []string{"幫我查一下大安科技上季的報價", "下週三下午跟宏遠電子開會", "整理一下年終客戶名單", "幫我叫阿德處理"} {
		resp, got := superviseTurns(t, officeRoster, text)
		if len(got) != 0 || !strings.HasSuffix(resp.Message.Content, "請問要交給哪一位？") {
			t.Errorf("%q: dispatches = %+v reply = %q, want the who-question", text, got, resp.Message.Content)
		}
	}
	for _, text := range []string{"今天天氣不錯", "小華今天請假", "改成下週四早上"} {
		resp, got := superviseTurns(t, officeRoster, text)
		if len(got) != 0 || endsWithQuestion(resp.Message.Content) {
			t.Errorf("%q: dispatches = %+v reply = %q, want a remark without a question", text, got, resp.Message.Content)
		}
	}
	// 「好，謝謝」 after 「小明」 → 「what should 王小明 do?」 is not the work.
	resp, got := superviseTurns(t, officeRoster, "小明", "好的，請問要交給王小明處理什麼事？", "好，謝謝")
	if len(got) != 0 || endsWithQuestion(resp.Message.Content) {
		t.Errorf("dispatches = %+v reply = %q", got, resp.Message.Content)
	}
}

// The supervisor recognises courtesy by the domain's one word list: 「明白」
// is an acknowledgement, punctuation alone is not.
func TestBrainSupervisorUsesTheDomainCourtesyList(t *testing.T) {
	for text, courtesy := range map[string]bool{"明白": true, "明白，謝謝": true, "，": false} {
		resp, got := superviseTurns(t, officeRoster, text)
		isReply := strings.HasPrefix(resp.Message.Content, "好的！") || strings.HasPrefix(resp.Message.Content, "不客氣！")
		if len(got) != 0 || isReply != courtesy {
			t.Errorf("%q: dispatches = %+v reply = %q, courtesy reply want %v", text, got, resp.Message.Content, courtesy)
		}
	}
}

func TestIsCourtesyAndLooksLikeWork(t *testing.T) {
	for text, want := range map[string]bool{
		"謝謝": true, "好，謝謝！": true, "OK": true, "收到～": true, "辛苦了": true, "": false,
		"謝謝，請小明查報價": false, "好，改成下週四": false, "取消明天的會議": false, "，": false, "！？": false,
	} {
		if got := domain.IsCourtesy(text); got != want {
			t.Errorf("domain.IsCourtesy(%q) = %v, want %v", text, got, want)
		}
	}
	for text, want := range map[string]bool{
		"幫我查報價": true, "約宏遠電子": true, "請安排會議": true, "小華今天請假": false, "請問": false, "今天好冷": false,
	} {
		if got := looksLikeWork(text); got != want {
			t.Errorf("looksLikeWork(%q) = %v, want %v", text, got, want)
		}
	}
}
