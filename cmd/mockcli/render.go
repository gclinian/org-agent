package main

import (
	"fmt"
	"io"
	"strings"
)

func shortID(id string) string {
	id = strings.ReplaceAll(id, "-", "")
	if len(id) > 6 {
		id = id[:6]
	}
	return "#" + strings.ToUpper(id)
}

func indent(text, prefix string) string {
	return prefix + strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\n"+prefix)
}

func kindLabel(kind string) string {
	switch kind {
	case kindApprovalCard:
		return "審批卡片"
	case kindTaskReport:
		return "結構化回報"
	default:
		return "文字"
	}
}

// printOutgoing shows a message a (simulated) person sent to the bot.
func printOutgoing(out io.Writer, user, text string, voice bool) {
	how := "傳送"
	if voice {
		how = "語音"
	}
	fmt.Fprintf(out, "\n▶ %s %s：\n%s\n", user, how, indent(text, "    "))
}

// printIncoming shows a message the bot sent to a person.
func printIncoming(out io.Writer, m outboxMessage) {
	fmt.Fprintf(out, "\n◀ Bot → %s  [%s・seq %d]\n", m.Recipient, kindLabel(m.Kind), m.Seq)
	frame := "    │ "
	if m.Kind == kindText {
		frame = "    "
	}
	fmt.Fprintln(out, indent(m.Text, frame))
}

func banner(out io.Writer, step int, title string) {
	fmt.Fprintf(out, "\n━━━ 步驟 %d｜%s %s\n", step, title, strings.Repeat("━", max(4, 56-len([]rune(title))*2)))
}
