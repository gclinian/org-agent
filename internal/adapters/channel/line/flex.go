package line

import (
	"encoding/json"
	"fmt"
	"strings"

	mapi "github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/gclinian/org-agent/internal/domain"
)

// Palette of the approval card and task report.
const (
	colorNavy          = "#1F2A44"
	colorHeaderLabel   = "#B8C2D6"
	colorWhite         = "#FFFFFF"
	colorInk           = "#1F2937"
	colorMuted         = "#6B7280"
	colorSubtle        = "#9CA3AF"
	colorSeparator     = "#E5E7EB"
	colorBullet        = "#2F6FED"
	colorApprove       = "#06C755"
	colorReportGreen   = "#0E7C5A"
	colorReportRed     = "#B42318"
	colorQuoteBg       = "#F4F6FA"
	colorQuoteBar      = "#C3CBD9"
	colorQuoteText     = "#374151"
	colorAmberBg       = "#FFF8E6"
	colorAmberBorder   = "#F5C451"
	colorAmberTitle    = "#B26B00"
	colorAmberText     = "#5C3B00"
	colorRedBg         = "#FEF3F2"
	colorRedBorder     = "#FDA29B"
	colorRedText       = "#7A271A"
	colorMeetingBg     = "#EEF2F7"
	colorMeetingHeader = "#4A5B78"
)

// Fixed captions.
const (
	feedbackFillIn  = "修改意見："
	untitledTask    = "（未命名任務）"
	defaultSection  = "重點"
	closedAtLayout  = "2006/01/02 15:04"
	maxButtonRunes  = 40
	maxHeadingRunes = 40
	// maxFlexBytes keeps the bubble JSON well under LINE's 30 KB limit.
	maxFlexBytes = 24 * 1024
)

// flexLimits bounds how much content a bubble may carry.
type flexLimits struct {
	title     int // runes of the header title
	paragraph int // runes of a summary, request or callout paragraph
	bullet    int // runes of one bullet item
	value     int // runes of a key/value row value or meeting detail line
	sections  int // sections shown
	items     int // bullets shown per section (and outcomes shown)
}

// limitLadder lists progressively tighter limits. A bubble is built with the
// first limits whose JSON fits maxFlexBytes; the last entry always fits.
func limitLadder() []flexLimits {
	return []flexLimits{
		{title: 80, paragraph: 800, bullet: 200, value: 120, sections: 6, items: 8},
		{title: 60, paragraph: 400, bullet: 120, value: 80, sections: 6, items: 6},
		{title: 40, paragraph: 200, bullet: 60, value: 60, sections: 4, items: 4},
	}
}

// BuildApprovalFlex renders an approval card as a single Flex bubble: a navy
// header band, the request details, the agent's proposal and two stacked
// buttons for the card's approve and reject actions. It is pure.
func BuildApprovalFlex(card domain.ApprovalCard) *mapi.FlexBubble {
	return fitBubble(func(l flexLimits) *mapi.FlexBubble { return approvalBubble(card, l) })
}

// BuildReportFlex renders a closing task report as a single Flex bubble:
// green for completed tasks, red for failed ones, without buttons. It is pure.
func BuildReportFlex(report domain.TaskReport) *mapi.FlexBubble {
	return fitBubble(func(l flexLimits) *mapi.FlexBubble { return reportBubble(report, l) })
}

func fitBubble(build func(flexLimits) *mapi.FlexBubble) *mapi.FlexBubble {
	ladder := limitLadder()
	for _, l := range ladder[:len(ladder)-1] {
		b := build(l)
		if data, err := json.Marshal(b); err == nil && len(data) <= maxFlexBytes {
			return b
		}
	}
	return build(ladder[len(ladder)-1])
}

// revisionNoteTitle titles the callout that quotes what a revision responds
// to: the assignee's feedback, or a notice from the system.
func revisionNoteTitle(card domain.ApprovalCard) string {
	if card.RevisionNoteFromSystem {
		return domain.RevisionNoteHeadingSystem
	}
	return "本次" + domain.RevisionNoteHeadingFeedback
}

func approvalBubble(card domain.ApprovalCard, l flexLimits) *mapi.FlexBubble {
	label := fmt.Sprintf("待審批 ・ 第 %d 版 ・ #%s", card.Revision, domain.ShortID(card.TaskID))

	var top []mapi.FlexComponentInterface
	top = appendIf(top, kvRows(l,
		kv{key: "交辦主管", value: card.Assigner},
		kv{key: "承辦人", value: card.Assignee},
	))
	top = appendIf(top, quoteBlock("交辦內容", card.Request, l))
	top = appendIf(top, calloutBlock(revisionNoteTitle(card), card.RevisionNote, colorAmberBg, colorAmberBorder, colorAmberTitle, colorAmberText, l))

	var main []mapi.FlexComponentInterface
	main = appendIf(main, paragraphBlock("任務摘要", card.Summary, l))
	main = append(main, sectionBlocks(card.Sections, l)...)
	main = appendIf(main, meetingBlock("建議會議時段", card.Meeting, l))
	main = appendIf(main, slotsBlock("其他可行時段", card.AlternativeSlots, l))
	main = appendIf(main, notesBlock(card.Notes, l))

	bubble := &mapi.FlexBubble{
		Size:   mapi.FlexBubbleSIZE_GIGA,
		Header: headerBox(colorNavy, label, card.Title, l),
		Body:   bodyBox(top, main),
	}
	if footer := approvalFooter(card); footer != nil {
		bubble.Footer = footer
		bubble.Styles = &mapi.FlexBubbleStyles{
			Footer: &mapi.FlexBlockStyle{Separator: true, SeparatorColor: colorSeparator},
		}
	}
	return bubble
}

func reportBubble(report domain.TaskReport, l flexLimits) *mapi.FlexBubble {
	failed := report.Status == domain.StatusFailed
	band, head, statusColor := colorReportGreen, "結案回報", colorReportGreen
	if failed {
		band, head, statusColor = colorReportRed, "任務失敗", colorReportRed
	}
	label := fmt.Sprintf("%s ・ #%s", head, domain.ShortID(report.TaskID))

	closedAt := ""
	if !report.ClosedAt.IsZero() {
		closedAt = report.ClosedAt.Format(closedAtLayout)
	}
	var top []mapi.FlexComponentInterface
	top = appendIf(top, kvRows(l,
		kv{key: "承辦人", value: report.Assignee},
		kv{key: "狀態", value: report.Status.Label(), color: statusColor, bold: true},
		kv{key: "結案時間", value: closedAt},
	))
	top = appendIf(top, quoteBlock("交辦內容", report.Request, l))
	top = appendIf(top, calloutBlock("失敗原因", report.FailureReason, colorRedBg, colorRedBorder, colorReportRed, colorRedText, l))

	var main []mapi.FlexComponentInterface
	main = appendIf(main, paragraphBlock("處理摘要", report.Summary, l))
	main = append(main, sectionBlocks(report.Sections, l)...)
	main = appendIf(main, meetingBlock("已排定會議", report.Meeting, l))
	main = appendIf(main, listBlock("執行結果", report.Outcomes, "✓", colorReportGreen, l))
	main = appendIf(main, changesBlock(report.Changes, l))
	main = appendIf(main, notesBlock(report.Notes, l))

	return &mapi.FlexBubble{
		Size:   mapi.FlexBubbleSIZE_GIGA,
		Header: headerBox(band, label, report.Title, l),
		Body:   bodyBox(top, main),
	}
}

// appendIf appends c unless it is a nil box.
func appendIf(list []mapi.FlexComponentInterface, c *mapi.FlexBox) []mapi.FlexComponentInterface {
	if c == nil {
		return list
	}
	return append(list, c)
}

func headerBox(background, label, title string, l flexLimits) *mapi.FlexBox {
	title = truncateRunes(title, l.title)
	if title == "" {
		title = untitledTask
	}
	return &mapi.FlexBox{
		Layout:          mapi.FlexBoxLAYOUT_VERTICAL,
		BackgroundColor: background,
		PaddingAll:      "20px",
		Spacing:         "sm",
		Contents: []mapi.FlexComponentInterface{
			&mapi.FlexText{Text: label, Size: "xs", Color: colorHeaderLabel, Wrap: true},
			&mapi.FlexText{Text: title, Size: "lg", Weight: mapi.FlexTextWEIGHT_BOLD, Color: colorWhite, Wrap: true, MaxLines: 3},
		},
	}
}

// bodyBox stacks the detail blocks (top) and the content blocks (main),
// separated by a hairline when both are present.
func bodyBox(top, main []mapi.FlexComponentInterface) *mapi.FlexBox {
	contents := make([]mapi.FlexComponentInterface, 0, len(top)+len(main)+1)
	contents = append(contents, top...)
	if len(top) > 0 && len(main) > 0 {
		contents = append(contents, &mapi.FlexSeparator{Color: colorSeparator})
	}
	contents = append(contents, main...)
	return &mapi.FlexBox{
		Layout:     mapi.FlexBoxLAYOUT_VERTICAL,
		PaddingAll: "20px",
		Spacing:    "lg",
		Contents:   contents,
	}
}

// kv is one key/value row.
type kv struct {
	key, value string
	color      string
	bold       bool
}

// kvRows renders compact key/value rows, skipping empty values. It returns
// nil when no row remains.
func kvRows(l flexLimits, rows ...kv) *mapi.FlexBox {
	var contents []mapi.FlexComponentInterface
	for _, r := range rows {
		value := truncateRunes(r.value, l.value)
		if value == "" {
			continue
		}
		color := r.color
		if color == "" {
			color = colorInk
		}
		weight := mapi.FlexTextWEIGHT_REGULAR
		if r.bold {
			weight = mapi.FlexTextWEIGHT_BOLD
		}
		contents = append(contents, &mapi.FlexBox{
			Layout:  mapi.FlexBoxLAYOUT_HORIZONTAL,
			Spacing: "md",
			Contents: []mapi.FlexComponentInterface{
				&mapi.FlexText{Text: r.key, Size: "sm", Color: colorMuted, Flex: 2},
				&mapi.FlexText{Text: value, Size: "sm", Color: color, Weight: weight, Flex: 5, Wrap: true},
			},
		})
	}
	if len(contents) == 0 {
		return nil
	}
	return &mapi.FlexBox{Layout: mapi.FlexBoxLAYOUT_VERTICAL, Spacing: "sm", Contents: contents}
}

func heading(text string) *mapi.FlexText {
	return &mapi.FlexText{
		Text:   truncateRunes(text, maxHeadingRunes),
		Size:   "sm",
		Weight: mapi.FlexTextWEIGHT_BOLD,
		Color:  colorNavy,
		Wrap:   true,
	}
}

func smallLabel(text, color string) *mapi.FlexText {
	return &mapi.FlexText{Text: text, Size: "xs", Weight: mapi.FlexTextWEIGHT_BOLD, Color: color, Wrap: true}
}

func paragraph(text, color string) *mapi.FlexText {
	return &mapi.FlexText{Text: text, Size: "sm", Color: color, Wrap: true, LineSpacing: "4px"}
}

// quoteBlock renders a caption above a light box with a vertical bar, the
// way a quoted message looks.
func quoteBlock(caption, text string, l flexLimits) *mapi.FlexBox {
	text = truncateRunes(text, l.paragraph)
	if text == "" {
		return nil
	}
	return &mapi.FlexBox{
		Layout:  mapi.FlexBoxLAYOUT_VERTICAL,
		Spacing: "sm",
		Contents: []mapi.FlexComponentInterface{
			smallLabel(caption, colorMuted),
			&mapi.FlexBox{
				Layout:          mapi.FlexBoxLAYOUT_HORIZONTAL,
				BackgroundColor: colorQuoteBg,
				CornerRadius:    "md",
				PaddingAll:      "12px",
				Spacing:         "md",
				Contents: []mapi.FlexComponentInterface{
					&mapi.FlexBox{
						Layout:          mapi.FlexBoxLAYOUT_VERTICAL,
						Width:           "3px",
						BackgroundColor: colorQuoteBar,
						Contents:        []mapi.FlexComponentInterface{},
					},
					&mapi.FlexText{Text: text, Size: "sm", Color: colorQuoteText, Wrap: true, Flex: 1, LineSpacing: "4px"},
				},
			},
		},
	}
}

// calloutBlock renders a tinted, bordered box with a title and a paragraph.
func calloutBlock(title, text, background, border, titleColor, textColor string, l flexLimits) *mapi.FlexBox {
	text = truncateRunes(text, l.paragraph)
	if text == "" {
		return nil
	}
	return &mapi.FlexBox{
		Layout:          mapi.FlexBoxLAYOUT_VERTICAL,
		BackgroundColor: background,
		BorderColor:     border,
		BorderWidth:     "1px",
		CornerRadius:    "md",
		PaddingAll:      "12px",
		Spacing:         "xs",
		Contents: []mapi.FlexComponentInterface{
			smallLabel(title, titleColor),
			paragraph(text, textColor),
		},
	}
}

func paragraphBlock(title, text string, l flexLimits) *mapi.FlexBox {
	text = truncateRunes(text, l.paragraph)
	if text == "" {
		return nil
	}
	return &mapi.FlexBox{
		Layout:   mapi.FlexBoxLAYOUT_VERTICAL,
		Spacing:  "sm",
		Contents: []mapi.FlexComponentInterface{heading(title), paragraph(text, colorInk)},
	}
}

// sectionBlocks renders up to l.sections non-empty sections.
func sectionBlocks(sections []domain.CardSection, l flexLimits) []mapi.FlexComponentInterface {
	var out []mapi.FlexComponentInterface
	hidden := 0
	for _, s := range sections {
		title := strings.TrimSpace(s.Title)
		if title == "" {
			title = defaultSection
		}
		block := listBlock(title, s.Items, "●", colorBullet, l)
		if block == nil {
			continue
		}
		if len(out) == l.sections {
			hidden++
			continue
		}
		out = append(out, block)
	}
	if hidden > 0 {
		out = append(out, moreNote(fmt.Sprintf("另有 %d 個段落未顯示", hidden)))
	}
	return out
}

// listBlock renders a heading and up to l.items bullet rows. It returns nil
// when there are no non-blank items.
func listBlock(title string, items []string, bullet, bulletColor string, l flexLimits) *mapi.FlexBox {
	contents := []mapi.FlexComponentInterface{heading(title)}
	shown, hidden := 0, 0
	for _, it := range items {
		it = truncateRunes(it, l.bullet)
		if it == "" {
			continue
		}
		if shown == l.items {
			hidden++
			continue
		}
		contents = append(contents, bulletRow(bullet, bulletColor, it))
		shown++
	}
	if shown == 0 {
		return nil
	}
	if hidden > 0 {
		contents = append(contents, moreNote(fmt.Sprintf("另有 %d 項未顯示", hidden)))
	}
	return &mapi.FlexBox{Layout: mapi.FlexBoxLAYOUT_VERTICAL, Spacing: "sm", Contents: contents}
}

func bulletRow(bullet, color, text string) *mapi.FlexBox {
	return &mapi.FlexBox{
		Layout:  mapi.FlexBoxLAYOUT_HORIZONTAL,
		Spacing: "sm",
		Contents: []mapi.FlexComponentInterface{
			&mapi.FlexText{Text: bullet, Size: "xxs", Color: color, Flex: 0, OffsetTop: "3px"},
			&mapi.FlexText{Text: text, Size: "sm", Color: colorInk, Wrap: true, Flex: 1},
		},
	}
}

func moreNote(text string) *mapi.FlexText {
	return &mapi.FlexText{Text: text, Size: "xs", Color: colorSubtle, Wrap: true}
}

// meetingBlock renders a meeting as a highlighted rounded box.
func meetingBlock(title string, m *domain.MeetingProposal, l flexLimits) *mapi.FlexBox {
	if m == nil {
		return nil
	}
	contents := []mapi.FlexComponentInterface{smallLabel(title, colorMeetingHeader)}
	if t := truncateRunes(m.Title, l.value); t != "" {
		contents = append(contents, &mapi.FlexText{Text: t, Size: "sm", Color: colorInk, Wrap: true})
	}
	if !m.Start.IsZero() && !m.End.IsZero() {
		contents = append(contents, &mapi.FlexText{
			Text:   domain.FormatTimeRange(m.Start, m.End),
			Size:   "md",
			Weight: mapi.FlexTextWEIGHT_BOLD,
			Color:  colorNavy,
			Wrap:   true,
		})
	}
	if len(m.Attendees) > 0 {
		if a := truncateRunes(strings.Join(m.Attendees, "、"), l.value); a != "" {
			contents = append(contents, &mapi.FlexText{Text: "與會者：" + a, Size: "xs", Color: colorMuted, Wrap: true})
		}
	}
	if loc := truncateRunes(m.Location, l.value); loc != "" {
		contents = append(contents, &mapi.FlexText{Text: "地點：" + loc, Size: "xs", Color: colorMuted, Wrap: true})
	}
	return &mapi.FlexBox{
		Layout:          mapi.FlexBoxLAYOUT_VERTICAL,
		BackgroundColor: colorMeetingBg,
		CornerRadius:    "md",
		PaddingAll:      "14px",
		Spacing:         "sm",
		Contents:        contents,
	}
}

// slotsBlock lists alternative meeting slots under a heading, in the same
// muted, compact style as a section, right after the proposed meeting.
// Slots without both ends are skipped; it returns nil when none remains.
func slotsBlock(title string, slots []domain.TimeSlot, l flexLimits) *mapi.FlexBox {
	items := make([]string, 0, len(slots))
	for _, s := range slots {
		if s.Start.IsZero() || s.End.IsZero() {
			continue
		}
		items = append(items, domain.FormatTimeRange(s.Start, s.End))
	}
	return listBlock(title, items, "○", colorMeetingHeader, l)
}

// changesBlock lists why each redone draft was redone, one bullet row per
// change in the colours of the revision-note callout, clipped like any other
// list. It returns nil when there is no change.
func changesBlock(changes []domain.ReportChange, l flexLimits) *mapi.FlexBox {
	lines := make([]string, 0, len(changes))
	for _, c := range changes {
		lines = append(lines, c.Line())
	}
	return listBlock(domain.ReportChangesHeading, lines, "●", colorAmberTitle, l)
}

// notesBlock renders the agent's caveats as secondary text: a small muted
// caption over a wrapped muted paragraph, truncated by runes to the
// paragraph limit so the bubble stays within LINE's size limit.
func notesBlock(notes string, l flexLimits) *mapi.FlexBox {
	notes = truncateRunes(notes, l.paragraph)
	if notes == "" {
		return nil
	}
	return &mapi.FlexBox{
		Layout:  mapi.FlexBoxLAYOUT_VERTICAL,
		Spacing: "xs",
		Contents: []mapi.FlexComponentInterface{
			smallLabel("備註", colorMuted),
			paragraph(notes, colorMuted),
		},
	}
}

// approvalFooter renders the card's approve and reject actions as stacked
// buttons (approve on top). It returns nil when the card has neither.
func approvalFooter(card domain.ApprovalCard) *mapi.FlexBox {
	var buttons []mapi.FlexComponentInterface
	if a, ok := card.Action(domain.ActionApprove); ok {
		label := buttonLabel(a.Label, domain.LabelApprove)
		buttons = append(buttons, &mapi.FlexButton{
			Style:  mapi.FlexButtonSTYLE_PRIMARY,
			Color:  colorApprove,
			Height: mapi.FlexButtonHEIGHT_MD,
			Action: &mapi.PostbackAction{Label: label, Data: a.Encode(), DisplayText: label},
		})
	}
	if a, ok := card.Action(domain.ActionReject); ok {
		label := buttonLabel(a.Label, domain.LabelReject)
		buttons = append(buttons, &mapi.FlexButton{
			Style:  mapi.FlexButtonSTYLE_SECONDARY,
			Height: mapi.FlexButtonHEIGHT_MD,
			Action: &mapi.PostbackAction{
				Label:       label,
				Data:        a.Encode(),
				DisplayText: label,
				InputOption: mapi.PostbackActionINPUT_OPTION_OPEN_KEYBOARD,
				FillInText:  feedbackFillIn,
			},
		})
	}
	if len(buttons) == 0 {
		return nil
	}
	return &mapi.FlexBox{
		Layout:     mapi.FlexBoxLAYOUT_VERTICAL,
		Spacing:    "sm",
		PaddingAll: "16px",
		Contents:   buttons,
	}
}

func buttonLabel(label, fallback string) string {
	if label = truncateRunes(label, maxButtonRunes); label != "" {
		return label
	}
	return fallback
}
