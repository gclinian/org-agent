package mockllm

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// maxTitleRunes bounds a task title derived from the request text.
const maxTitleRunes = 24

// mention is one roster member found in the request text.
type mention struct {
	entry ports.RosterEntry
	// said is the name or alias exactly as it appeared.
	said string
	pos  int
}

// supervise plays the supervisor model: one dispatch_task call per roster
// member named in the last user message, or a plain answer.
func (b *Brain) supervise(req ports.ChatRequest, system string) (domain.ChatMessage, error) {
	var roster []ports.RosterEntry
	if raw, ok := ports.ExtractTag(system, ports.TagTeamRoster); ok && raw != "" {
		if err := json.Unmarshal([]byte(raw), &roster); err != nil {
			return domain.ChatMessage{}, fmt.Errorf("parse %s: %w", ports.TagTeamRoster, err)
		}
	}
	text := ""
	if i := lastUserIndex(req.Messages); i >= 0 {
		text = strings.TrimSpace(req.Messages[i].Content)
	}

	mentions := findMentions(text, roster)
	if isProgressQuestion(text) {
		return assistantText(b.progressReply(system, mentions)), nil
	}
	if len(mentions) == 0 {
		return assistantText(unknownAssigneeReply(roster)), nil
	}

	title := deriveTitle(text, mentions)
	var cb callBuilder
	for _, m := range mentions {
		err := cb.add(ports.FuncDispatchTask, ports.DispatchTaskArgs{
			AssigneeID:   m.entry.ID,
			AssigneeName: m.said,
			Title:        title,
			Instructions: text,
		})
		if err != nil {
			return domain.ChatMessage{}, err
		}
	}
	return cb.message(), nil
}

// findMentions returns the roster members named in text, in order of first
// appearance. Longer names claim their span first, so a member called 小明 is
// not matched inside another member's name 王小明.
func findMentions(text string, roster []ports.RosterEntry) []mention {
	type hit struct {
		member   int
		said     string
		from, to int
	}
	lower := strings.ToLower(text)
	var hits []hit
	for mi, e := range roster {
		for _, name := range append([]string{e.Name}, e.Aliases...) {
			n := strings.ToLower(strings.TrimSpace(name))
			if n == "" {
				continue
			}
			for start := 0; ; {
				i := strings.Index(lower[start:], n)
				if i < 0 {
					break
				}
				i += start
				hits = append(hits, hit{mi, text[i : i+len(n)], i, i + len(n)})
				start = i + len(n)
			}
		}
	}
	sort.SliceStable(hits, func(a, b int) bool {
		if la, lb := hits[a].to-hits[a].from, hits[b].to-hits[b].from; la != lb {
			return la > lb
		}
		return hits[a].from < hits[b].from
	})

	var claimed []hit
	best := map[int]hit{}
	for _, h := range hits {
		overlapsOther := false
		for _, c := range claimed {
			if h.from < c.to && c.from < h.to && c.member != h.member {
				overlapsOther = true
				break
			}
		}
		if overlapsOther {
			continue
		}
		claimed = append(claimed, h)
		if prev, ok := best[h.member]; !ok || h.from < prev.from ||
			(h.from == prev.from && len(h.said) > len(prev.said)) {
			best[h.member] = h
		}
	}

	out := make([]mention, 0, len(best))
	for mi, h := range best {
		out = append(out, mention{entry: roster[mi], said: h.said, pos: h.from})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].pos < out[b].pos })
	return out
}

// deriveTitle builds a short task title from the request.
func deriveTitle(text string, mentions []mention) string {
	customer := extractCustomer(text)
	quote, meeting := mentionsQuote(text), mentionsMeeting(text)
	switch {
	case quote && meeting:
		return customer + "報價查詢與" + meetingKind(text) + "安排"
	case quote:
		return customer + "報價查詢"
	case meeting && customer != "":
		return customer + meetingKind(text) + "安排"
	}

	t := collapseSpace(text)
	for _, p := range []string{"可以", "能不能", "麻煩", "幫我", "幫忙", "請", "叫", "讓", "要"} {
		t = strings.TrimPrefix(t, p)
	}
	for _, m := range mentions {
		if strings.HasPrefix(t, m.said) {
			t = strings.TrimPrefix(t, m.said)
			for _, p := range []string{"幫忙", "幫我", "去", "來", "負責"} {
				t = strings.TrimPrefix(t, p)
			}
			break
		}
	}
	if i := strings.IndexAny(t, "，。,;；！!？?\n"); i > 0 {
		t = t[:i]
	}
	t = strings.TrimSpace(strings.TrimRight(t, "，。,.;；！!？? "))
	if t == "" {
		t = collapseSpace(text)
	}
	return truncateRunes(t, maxTitleRunes)
}

// progressReply lists recent tasks, narrowed to the mentioned members when
// the question names somebody.
func (b *Brain) progressReply(system string, mentions []mention) string {
	var tasks []ports.TaskBrief
	if raw, ok := ports.ExtractTag(system, ports.TagRecentTasks); ok && raw != "" {
		if err := json.Unmarshal([]byte(raw), &tasks); err != nil {
			b.log.Warn("mockllm: malformed recent_tasks in system prompt", "error", err)
		}
	}
	if len(mentions) > 0 {
		filtered := tasks[:0:0]
		for _, t := range tasks {
			for _, m := range mentions {
				if employeeMatches(m.entry, t.Assignee) {
					filtered = append(filtered, t)
					break
				}
			}
		}
		tasks = filtered
	}
	if len(tasks) == 0 {
		return "目前沒有找到相關的任務紀錄喔。如需交辦新工作，請直接告訴我要請誰處理什麼事。"
	}

	var sb strings.Builder
	sb.WriteString("以下是最近的任務進度：")
	for _, t := range tasks {
		id := t.ShortID
		if id == "" {
			id = domain.ShortID(t.ID)
		}
		label := t.StatusLabel
		if label == "" {
			label = domain.TaskStatus(t.Status).Label()
		}
		fmt.Fprintf(&sb, "\n・#%s %s（%s）：%s", id, t.Title, t.Assignee, label)
	}
	return sb.String()
}

// employeeMatches reports whether a task's assignee string refers to e.
func employeeMatches(e ports.RosterEntry, assignee string) bool {
	return domain.Employee{Name: e.Name, Aliases: e.Aliases}.MatchesName(assignee)
}

// unknownAssigneeReply explains that no assignee could be identified.
func unknownAssigneeReply(roster []ports.RosterEntry) string {
	if len(roster) == 0 {
		return "抱歉，我無法判斷這件事要交給誰處理，而且目前沒有可以交辦的團隊成員。"
	}
	names := make([]string, 0, len(roster))
	for _, e := range roster {
		names = append(names, e.Name)
	}
	return "抱歉，我無法判斷這件事要交給誰處理。目前可以交辦的成員有：" +
		strings.Join(names, "、") + "。請在訊息中指明承辦人，例如「請" + roster[0].Name + "…」。"
}
