package line

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	mapi "github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/gclinian/org-agent/internal/domain"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden.json")

var taipei = time.FixedZone("CST", 8*3600)

const fixtureTaskID = "7f3a2b00-0000-4000-8000-000000000000"

func cardActions(revision int) []domain.CardAction {
	return []domain.CardAction{
		{Type: domain.ActionApprove, TaskID: fixtureTaskID, Revision: revision, Label: domain.LabelApprove},
		{Type: domain.ActionReject, TaskID: fixtureTaskID, Revision: revision, Label: domain.LabelReject},
	}
}

func fixtureMeeting() *domain.MeetingProposal {
	return &domain.MeetingProposal{
		Title:     "大安科技報價檢討會",
		Start:     time.Date(2026, 12, 16, 14, 0, 0, 0, taipei),
		End:       time.Date(2026, 12, 16, 15, 0, 0, 0, taipei),
		Attendees: []string{"林總", "王小明", "陳經理"},
		Location:  "台北總部 8F 第一會議室",
		Agenda:    "檢討上季報價與付款條件",
	}
}

func fullCard() domain.ApprovalCard {
	return domain.ApprovalCard{
		TaskID:   fixtureTaskID,
		Revision: 1,
		Title:    "整理大安科技上季報價並安排檢討會",
		Assigner: "林總",
		Assignee: "王小明",
		Request:  "小明，幫我整理大安科技上一季的報價，下週找時間跟我開個會檢討一下。",
		Summary:  "已從 CRM 查到大安科技上季共 3 筆報價，總金額 NT$2,380,000，其中 1 筆仍在議價中。建議下週三下午與林總開會檢討。",
		Sections: []domain.CardSection{
			{Title: "報價重點", Items: []string{
				"Q-2026-0712 伺服器維運合約 NT$1,260,000（已成交）",
				"Q-2026-0805 資安健檢 NT$680,000（議價中，客戶希望降價 8%）",
				"Q-2026-0911 教育訓練 NT$440,000（已送出）",
			}},
			{Title: "待確認事項", Items: []string{"議價中報價的底價", "付款條件是否維持月結 60 天"}},
		},
		Meeting: fixtureMeeting(),
		AlternativeSlots: []domain.TimeSlot{
			{Start: time.Date(2026, 12, 17, 10, 0, 0, 0, taipei), End: time.Date(2026, 12, 17, 11, 0, 0, 0, taipei)},
			{Start: time.Date(2026, 12, 18, 15, 30, 0, 0, taipei), End: time.Date(2026, 12, 18, 16, 30, 0, 0, taipei)},
		},
		Notes:     "林總指定的週三 10:00 已有其他會議，改提同日下午的空檔。",
		Actions:   cardActions(1),
		CreatedAt: time.Date(2026, 12, 8, 10, 0, 0, 0, taipei),
	}
}

func minimalCard() domain.ApprovalCard {
	return domain.ApprovalCard{
		TaskID:   fixtureTaskID,
		Revision: 1,
		Title:    "回覆客戶詢價",
		Assigner: "林總",
		Assignee: "王小明",
		Summary:  "已草擬回覆內容，請確認。",
		Actions: []domain.CardAction{
			{Type: domain.ActionApprove, TaskID: fixtureTaskID, Revision: 1},
			{Type: domain.ActionReject, TaskID: fixtureTaskID, Revision: 1},
		},
	}
}

func revisedCard() domain.ApprovalCard {
	c := fullCard()
	c.Revision = 2
	c.RevisionNote = "會議改到下週四早上，並請把議價中的那筆單獨列出來。"
	c.Meeting.Start = time.Date(2026, 12, 17, 10, 0, 0, 0, taipei)
	c.Meeting.End = time.Date(2026, 12, 17, 11, 0, 0, 0, taipei)
	c.AlternativeSlots = []domain.TimeSlot{
		{Start: time.Date(2026, 12, 17, 14, 0, 0, 0, taipei), End: time.Date(2026, 12, 17, 15, 0, 0, 0, taipei)},
	}
	c.Notes = ""
	c.Actions = cardActions(2)
	return c
}

func completedReport() domain.TaskReport {
	return domain.TaskReport{
		TaskID:   fixtureTaskID,
		Title:    "整理大安科技上季報價並安排檢討會",
		Status:   domain.StatusCompleted,
		Assigner: "林總",
		Assignee: "王小明",
		Request:  "小明，幫我整理大安科技上一季的報價，下週找時間跟我開個會檢討一下。",
		Summary:  "王小明已核准助理草案：上季 3 筆報價共 NT$2,380,000，檢討會已排入行事曆。",
		Sections: []domain.CardSection{
			{Title: "報價重點", Items: []string{"Q-2026-0712 NT$1,260,000（已成交）", "Q-2026-0805 NT$680,000（議價中）"}},
		},
		Meeting:   fixtureMeeting(),
		Outcomes:  []string{"已建立會議「大安科技報價檢討會」12/16（三）14:00–15:00"},
		Notes:     "議價中的報價尚待客戶回覆，結果出來後會再更新。",
		Revisions: 2,
		ClosedAt:  time.Date(2026, 12, 9, 16, 30, 0, 0, taipei),
	}
}

func failedReport() domain.TaskReport {
	return domain.TaskReport{
		TaskID:        fixtureTaskID,
		Title:         "整理大安科技上季報價並安排檢討會",
		Status:        domain.StatusFailed,
		Assigner:      "林總",
		Assignee:      "王小明",
		Request:       "小明，幫我整理大安科技上一季的報價。",
		FailureReason: "CRM 系統連線逾時，重試 3 次後仍失敗。",
		ClosedAt:      time.Date(2026, 12, 9, 16, 30, 0, 0, taipei),
	}
}

func marshalIndent(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return buf.Bytes()
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from golden file; run go test -run TestFlexGolden -update to accept.\ngot:\n%s", path, got)
	}
}

func TestFlexGolden(t *testing.T) {
	cases := []struct {
		name   string
		bubble *mapi.FlexBubble
	}{
		{"approval_full", BuildApprovalFlex(fullCard())},
		{"approval_minimal", BuildApprovalFlex(minimalCard())},
		{"approval_revised", BuildApprovalFlex(revisedCard())},
		{"report_completed", BuildReportFlex(completedReport())},
		{"report_failed", BuildReportFlex(failedReport())},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkGolden(t, tc.name, marshalIndent(t, tc.bubble))
		})
	}
}

// A note the system wrote is titled as a system notice: the assignee
// approved the previous revision and asked for no change.
func TestRevisionNoteTitleFollowsItsSource(t *testing.T) {
	feedback := string(marshalIndent(t, BuildApprovalFlex(revisedCard())))
	if !strings.Contains(feedback, `"本次依回饋修改"`) || strings.Contains(feedback, `"系統通知"`) {
		t.Errorf("assignee feedback is not titled as feedback:\n%s", feedback)
	}
	card := revisedCard()
	card.RevisionNote, card.RevisionNoteFromSystem = "原時段已被占用，請改選其他時段。", true
	notice := string(marshalIndent(t, BuildApprovalFlex(card)))
	if !strings.Contains(notice, `"系統通知"`) || strings.Contains(notice, "依回饋修改") {
		t.Errorf("a system notice is titled as feedback:\n%s", notice)
	}
}

func TestFlexBuildersArePure(t *testing.T) {
	card := fullCard()
	a := marshalIndent(t, BuildApprovalFlex(card))
	b := marshalIndent(t, BuildApprovalFlex(card))
	if !bytes.Equal(a, b) {
		t.Fatal("BuildApprovalFlex is not deterministic")
	}
	if !reflect.DeepEqual(card, fullCard()) {
		t.Fatal("BuildApprovalFlex mutated its input")
	}
}

// reparse round-trips a bubble through the SDK's flex unmarshaller.
func reparse(t *testing.T, bubble *mapi.FlexBubble) mapi.FlexBubble {
	t.Helper()
	data, err := json.Marshal(bubble)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	c, err := mapi.UnmarshalFlexContainer(data)
	if err != nil {
		t.Fatalf("UnmarshalFlexContainer: %v", err)
	}
	switch b := c.(type) {
	case mapi.FlexBubble:
		return b
	case *mapi.FlexBubble:
		return *b
	default:
		t.Fatalf("container is %T, want bubble", c)
		return mapi.FlexBubble{}
	}
}

// footerPostbacks extracts the postback actions of a re-parsed bubble's
// footer buttons, together with each button's style.
func footerPostbacks(t *testing.T, b mapi.FlexBubble) ([]mapi.PostbackAction, []mapi.FlexButtonSTYLE) {
	t.Helper()
	if b.Footer == nil {
		return nil, nil
	}
	var actions []mapi.PostbackAction
	var styles []mapi.FlexButtonSTYLE
	for _, c := range b.Footer.Contents {
		var btn mapi.FlexButton
		switch v := c.(type) {
		case mapi.FlexButton:
			btn = v
		case *mapi.FlexButton:
			btn = *v
		default:
			t.Fatalf("footer component is %T, want button", c)
		}
		switch pa := btn.Action.(type) {
		case mapi.PostbackAction:
			actions = append(actions, pa)
		case *mapi.PostbackAction:
			actions = append(actions, *pa)
		default:
			t.Fatalf("button action is %T, want postback", btn.Action)
		}
		styles = append(styles, btn.Style)
	}
	return actions, styles
}

func TestApprovalFlexButtons(t *testing.T) {
	for name, card := range map[string]domain.ApprovalCard{"full": fullCard(), "minimal": minimalCard(), "revised": revisedCard()} {
		t.Run(name, func(t *testing.T) {
			actions, styles := footerPostbacks(t, reparse(t, BuildApprovalFlex(card)))
			if len(actions) != 2 {
				t.Fatalf("got %d buttons, want 2", len(actions))
			}
			if styles[0] != mapi.FlexButtonSTYLE_PRIMARY || styles[1] != mapi.FlexButtonSTYLE_SECONDARY {
				t.Fatalf("styles = %v", styles)
			}
			wantLabels := []string{domain.LabelApprove, domain.LabelReject}
			wantTypes := []domain.ActionType{domain.ActionApprove, domain.ActionReject}
			for i, pa := range actions {
				if pa.Label != wantLabels[i] || pa.DisplayText != wantLabels[i] {
					t.Errorf("button %d label=%q displayText=%q, want %q", i, pa.Label, pa.DisplayText, wantLabels[i])
				}
				got, err := domain.ParseCardAction(pa.Data)
				if err != nil {
					t.Fatalf("button %d data %q: %v", i, pa.Data, err)
				}
				if got.Type != wantTypes[i] || got.TaskID != card.TaskID || got.Revision != card.Revision {
					t.Errorf("button %d action = %+v", i, got)
				}
				if len(pa.Data) > 300 {
					t.Errorf("postback data is %d chars, LINE allows 300", len(pa.Data))
				}
			}
			if actions[0].InputOption != "" || actions[0].FillInText != "" {
				t.Errorf("approve button must not open the keyboard: %+v", actions[0])
			}
			if actions[1].InputOption != mapi.PostbackActionINPUT_OPTION_OPEN_KEYBOARD || actions[1].FillInText != "修改意見：" {
				t.Errorf("reject button inputOption=%q fillInText=%q", actions[1].InputOption, actions[1].FillInText)
			}
		})
	}
}

func TestApprovalFlexRendersOnlyPresentActions(t *testing.T) {
	card := minimalCard()
	card.Actions = card.Actions[1:] // reject only
	actions, _ := footerPostbacks(t, reparse(t, BuildApprovalFlex(card)))
	if len(actions) != 1 || actions[0].Label != domain.LabelReject {
		t.Fatalf("actions = %+v", actions)
	}
	card.Actions = nil
	b := BuildApprovalFlex(card)
	if b.Footer != nil || b.Styles != nil {
		t.Fatal("card without actions must have no footer")
	}
}

func TestReportFlexHasNoButtonsAndStatusColours(t *testing.T) {
	for _, tc := range []struct {
		report domain.TaskReport
		color  string
		label  string
	}{
		{completedReport(), "#0E7C5A", "結案回報"},
		{failedReport(), "#B42318", "任務失敗"},
	} {
		b := BuildReportFlex(tc.report)
		if b.Footer != nil {
			t.Errorf("%s: report has a footer", tc.report.Status)
		}
		if b.Header.BackgroundColor != tc.color {
			t.Errorf("%s: header colour %s, want %s", tc.report.Status, b.Header.BackgroundColor, tc.color)
		}
		data, _ := json.Marshal(b)
		if !strings.Contains(string(data), tc.label) {
			t.Errorf("%s: missing label %s", tc.report.Status, tc.label)
		}
		reparse(t, b)
	}
}

func TestFlexReparses(t *testing.T) {
	for _, b := range []*mapi.FlexBubble{
		BuildApprovalFlex(fullCard()), BuildApprovalFlex(minimalCard()), BuildApprovalFlex(revisedCard()),
		BuildReportFlex(completedReport()), BuildReportFlex(failedReport()), BuildApprovalFlex(domain.ApprovalCard{}),
	} {
		got := reparse(t, b)
		if got.Header == nil || got.Body == nil {
			t.Fatalf("re-parsed bubble lost header/body: %+v", got)
		}
	}
	// A whole Flex Message must survive the SDK's message unmarshaller too.
	data, err := json.Marshal(flexMessage(BuildApprovalFlex(fullCard()), "alt"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := mapi.UnmarshalMessage(data)
	if err != nil {
		t.Fatalf("UnmarshalMessage: %v", err)
	}
	if m.GetType() != "flex" {
		t.Fatalf("message type %q", m.GetType())
	}
}

func hugeCard() domain.ApprovalCard {
	long := strings.Repeat("這是一段非常冗長的內容，用來測試截斷。", 100)
	c := fullCard()
	c.Title = long
	c.Request = long
	c.Summary = long
	c.RevisionNote = long
	c.Assigner = long
	c.Sections = nil
	for i := range 10 {
		s := domain.CardSection{Title: fmt.Sprintf("段落 %d %s", i, long)}
		for range 12 {
			s.Items = append(s.Items, long)
		}
		c.Sections = append(c.Sections, s)
	}
	c.Notes = long
	for i := range 20 {
		day := time.Date(2026, 12, 10+i, 9, 0, 0, 0, taipei)
		c.AlternativeSlots = append(c.AlternativeSlots, domain.TimeSlot{Start: day, End: day.Add(time.Hour)})
	}
	c.Meeting.Title = long
	c.Meeting.Location = long
	for range 50 {
		c.Meeting.Attendees = append(c.Meeting.Attendees, "與會者姓名很長")
	}
	c.Actions[0].Label = long
	return c
}

func TestFlexRespectsLimits(t *testing.T) {
	card := hugeCard()
	b := BuildApprovalFlex(card)
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxFlexBytes {
		t.Fatalf("flex JSON is %d bytes, budget %d", len(data), maxFlexBytes)
	}
	reparsed := reparse(t, b)
	actions, _ := footerPostbacks(t, reparsed)
	if n := utf8.RuneCountInString(actions[0].Label); n > maxButtonRunes {
		t.Fatalf("button label has %d runes", n)
	}
	if !strings.Contains(string(data), "另有") {
		t.Fatal("hidden sections/items are not announced")
	}
	// Every text component must be non-empty and bounded.
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["type"] == "text" {
				s, _ := x["text"].(string)
				if s == "" {
					t.Error("empty text component")
				}
				if n := utf8.RuneCountInString(s); n > 805 {
					t.Errorf("text component has %d runes", n)
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		t.Fatal(err)
	}
	walk(generic)

	report := completedReport()
	report.Summary = card.Summary
	report.Sections = card.Sections
	report.Notes = card.Notes
	for range 30 {
		report.Outcomes = append(report.Outcomes, card.Summary)
	}
	if data, _ := json.Marshal(BuildReportFlex(report)); len(data) > maxFlexBytes {
		t.Fatalf("report JSON is %d bytes", len(data))
	}
}

func TestAltText(t *testing.T) {
	for _, plain := range []string{
		domain.CardMessage(hugeCard()).PlainText(),
		strings.Repeat("😀", 1000),
		domain.CardMessage(fullCard()).PlainText(),
	} {
		alt := AltText(plain)
		if n := utf8.RuneCountInString(alt); n > MaxAltTextUnits {
			t.Fatalf("altText has %d runes", n)
		}
		if textUnits(alt) > MaxAltTextUnits {
			t.Fatalf("altText has %d UTF-16 units", textUnits(alt))
		}
		if !utf8.ValidString(alt) {
			t.Fatal("altText is not valid UTF-8")
		}
	}
	if AltText("  ") == "" {
		t.Fatal("blank altText must fall back to a default")
	}
	if got := AltText("短訊息"); got != "短訊息" {
		t.Fatalf("short altText changed: %q", got)
	}
}

// flexTexts returns every text component's text in document order.
func flexTexts(t *testing.T, b *mapi.FlexBubble) []string {
	t.Helper()
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["type"] == "text" {
				s, _ := x["text"].(string)
				out = append(out, s)
			}
			for _, k := range []string{"header", "hero", "body", "footer"} {
				if c, ok := x[k]; ok {
					walk(c)
				}
			}
			if c, ok := x["contents"]; ok {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(generic)
	return out
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

// The agent's caveats and alternative slots must reach the reviewer, with
// the alternatives right after the proposed meeting.
func TestApprovalFlexShowsAlternativesAndNotes(t *testing.T) {
	card := fullCard()
	texts := flexTexts(t, BuildApprovalFlex(card))
	meeting := indexOf(texts, domain.FormatTimeRange(card.Meeting.Start, card.Meeting.End))
	alt := indexOf(texts, "其他可行時段")
	slot0 := indexOf(texts, domain.FormatTimeRange(card.AlternativeSlots[0].Start, card.AlternativeSlots[0].End))
	slot1 := indexOf(texts, domain.FormatTimeRange(card.AlternativeSlots[1].Start, card.AlternativeSlots[1].End))
	notesLabel := indexOf(texts, "備註")
	notes := indexOf(texts, card.Notes)
	if meeting < 0 || alt < 0 || slot0 < 0 || slot1 < 0 || notesLabel < 0 || notes < 0 {
		t.Fatalf("missing content in %q", texts)
	}
	if !(meeting < alt && alt < slot0 && slot0 < slot1 && slot1 < notesLabel && notesLabel < notes) {
		t.Fatalf("unexpected order: meeting %d, alternatives %d (%d, %d), notes %d/%d", meeting, alt, slot0, slot1, notesLabel, notes)
	}
	// Slots without both ends are skipped; no slots means no heading.
	card.AlternativeSlots = []domain.TimeSlot{{Start: card.Meeting.Start}}
	card.Notes = "  "
	texts = flexTexts(t, BuildApprovalFlex(card))
	if indexOf(texts, "其他可行時段") >= 0 || indexOf(texts, "備註") >= 0 {
		t.Fatalf("empty alternatives or notes rendered: %q", texts)
	}
}

func TestReportFlexShowsNotes(t *testing.T) {
	report := completedReport()
	texts := flexTexts(t, BuildReportFlex(report))
	outcome := indexOf(texts, report.Outcomes[0])
	notes := indexOf(texts, report.Notes)
	if outcome < 0 || notes < 0 || indexOf(texts, "備註") < 0 || notes < outcome {
		t.Fatalf("notes missing or before outcomes: %q", texts)
	}
}

// Long notes are cut by runes, with an ellipsis, never mid-rune.
func TestFlexTruncatesLongNotes(t *testing.T) {
	card := minimalCard()
	card.Notes = strings.Repeat("備註內容😀", 1000)
	texts := flexTexts(t, BuildApprovalFlex(card))
	i := indexOf(texts, "備註")
	if i < 0 || i+1 >= len(texts) {
		t.Fatalf("notes missing: %q", texts)
	}
	got := texts[i+1]
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("notes not truncated safely: %q", got)
	}
	if n := utf8.RuneCountInString(got); n > limitLadder()[0].paragraph {
		t.Fatalf("notes have %d runes", n)
	}
	if !strings.HasPrefix(card.Notes, strings.TrimSuffix(got, "…")) {
		t.Fatal("truncated notes are not a prefix of the original")
	}
}

// The report's change log is shown after the outcomes and before the notes,
// one line per change; a report without changes has no such block.
func TestReportFlexShowsChanges(t *testing.T) {
	report := completedReport()
	report.Changes = []domain.ReportChange{
		{Revision: 1, Note: "改成下週四早上"},
		{Revision: 2, Note: "原時段已被占用，請改選其他時段。", FromSystem: true},
	}
	b := BuildReportFlex(report)
	texts := flexTexts(t, b)
	outcome := indexOf(texts, report.Outcomes[0])
	heading := indexOf(texts, domain.ReportChangesHeading)
	first := indexOf(texts, report.Changes[0].Line())
	second := indexOf(texts, report.Changes[1].Line())
	notes := indexOf(texts, "備註")
	if outcome < 0 || heading < 0 || first < 0 || second < 0 || notes < 0 {
		t.Fatalf("missing content in %q", texts)
	}
	if !(outcome < heading && heading < first && first < second && second < notes) {
		t.Fatalf("unexpected order: outcome %d, heading %d, changes %d/%d, notes %d", outcome, heading, first, second, notes)
	}
	if got := reparse(t, b); got.Body == nil {
		t.Fatal("re-parsed report lost its body")
	}
	if texts := flexTexts(t, BuildReportFlex(completedReport())); indexOf(texts, domain.ReportChangesHeading) >= 0 {
		t.Fatalf("a report without changes shows a change log: %q", texts)
	}
}

// A report with the most changes it may carry, each as long as allowed,
// stays within the bubble budget next to otherwise huge content.
func TestReportFlexChangesRespectLimits(t *testing.T) {
	card := hugeCard()
	report := completedReport()
	report.Summary = card.Summary
	report.Sections = card.Sections
	report.Notes = card.Notes
	for range 30 {
		report.Outcomes = append(report.Outcomes, card.Summary)
	}
	for i := range 5 {
		report.Changes = append(report.Changes, domain.ReportChange{Revision: i + 1, Note: strings.Repeat("改", 120), FromSystem: i%2 == 1})
	}
	b := BuildReportFlex(report)
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxFlexBytes {
		t.Fatalf("report JSON is %d bytes, budget %d", len(data), maxFlexBytes)
	}
	reparse(t, b)
	if texts := flexTexts(t, b); indexOf(texts, domain.ReportChangesHeading) < 0 {
		t.Fatalf("change log dropped: %q", texts)
	}
}
