package mockllm

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// maxTitleRunes bounds a task title derived from the request text.
const maxTitleRunes = 24

// mention is one roster member found in the request text.
type mention struct {
	entry ports.RosterEntry
	// said is the name or alias exactly as it appeared.
	said     string
	pos, end int
	// others are further members known by exactly the same words, e.g. two
	// colleagues whose alias is 美玲. Such a mention is ambiguous.
	others []ports.RosterEntry
}

// ambiguous reports whether the words name more than one member.
func (m mention) ambiguous() bool { return len(m.others) > 0 }

// knows reports whether the mention may refer to the member with id.
func (m mention) knows(id string) bool {
	if m.entry.ID == id {
		return true
	}
	for _, o := range m.others {
		if o.ID == id {
			return true
		}
	}
	return false
}

// supervise plays the supervisor model on the last user message: one
// dispatch_task call per roster member it names, each with that member's
// own part of the request, or a plain answer. Earlier turns matter only
// when the agent's last turn asked a question that this message answers.
func (b *Brain) supervise(req ports.ChatRequest, system string) (domain.ChatMessage, error) {
	var roster []ports.RosterEntry
	if raw, ok := ports.ExtractTag(system, ports.TagTeamRoster); ok && raw != "" {
		if err := json.Unmarshal([]byte(raw), &roster); err != nil {
			return domain.ChatMessage{}, fmt.Errorf("parse %s: %w", ports.TagTeamRoster, err)
		}
	}
	cur := lastUserIndex(req.Messages)
	text := ""
	if cur >= 0 {
		text = strings.TrimSpace(req.Messages[cur].Content)
	}

	mentions := findMentions(text, roster)
	bare := isBareAnswer(text, mentions)
	if original, ok := pendingQuestion(req.Messages, cur); ok {
		named := findMentions(original, roster)
		originalBare := isBareAnswer(original, named)
		switch {
		case bare && !originalBare && looksLikeWork(original):
			// "Who should do it?" answered with a name.
			return dispatchAnswer(original, mentions, roster)
		case len(mentions) == 0 && isCancellation(text):
			return assistantText(cancelledReply), nil
		case len(mentions) == 0 && originalBare && !isProgressQuestion(text) && !isCourtesy(text):
			// "What should 小明 do?" answered with the work.
			return dispatchWork(text, named)
		}
	}
	if isProgressQuestion(text) {
		return assistantText(b.progressReply(system, mentions)), nil
	}
	if bare {
		return assistantText(askWhatReply(mentions)), nil
	}
	assignees := addressees(text, mentions)
	if len(assignees) == 0 {
		switch {
		case isCourtesy(text):
			return assistantText(courtesyReply(text)), nil
		case looksLikeWork(text):
			return assistantText(unknownAssigneeReply(roster)), nil
		default:
			return assistantText(notedReply(roster)), nil
		}
	}

	var cb callBuilder
	for _, seg := range splitInstructions(text, assignees) {
		title := deriveTitle(seg.text, seg.mentions)
		for _, m := range seg.mentions {
			if err := cb.add(ports.FuncDispatchTask, dispatchArgs(m, title, seg.text)); err != nil {
				return domain.ChatMessage{}, err
			}
		}
	}
	return cb.message(), nil
}

// dispatchArgs addresses an unambiguous mention by ID. An ambiguous one is
// passed by the words used and without an ID, so the supervisor agent asks
// the boss which colleague is meant, as it would for a real model.
func dispatchArgs(m mention, title, instructions string) ports.DispatchTaskArgs {
	args := ports.DispatchTaskArgs{AssigneeName: m.said, Title: title, Instructions: instructions}
	if !m.ambiguous() {
		args.AssigneeID = m.entry.ID
	}
	return args
}

// pendingQuestion returns the user request that the agent answered with a
// question, when that exchange immediately precedes the current message:
// [..., user: original, assistant: "…？", user: current]. Acknowledgements
// and other statements do not count, so an earlier request that was already
// handled is never planned again.
func pendingQuestion(msgs []domain.ChatMessage, cur int) (string, bool) {
	if cur < 2 || msgs[cur-1].Role != domain.ChatRoleAssistant || msgs[cur-2].Role != domain.ChatRoleUser {
		return "", false
	}
	if !asksQuestion(msgs[cur-1].Content) {
		return "", false
	}
	original := strings.TrimSpace(msgs[cur-2].Content)
	return original, original != ""
}

// asksQuestion reports whether a line of the agent's turn ends with a
// question mark, as its disambiguation questions do.
func asksQuestion(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, "？") || strings.HasSuffix(line, "?") {
			return true
		}
	}
	return false
}

// answerFillers are the words around a name in a short answer such as
// 「是張美玲喔」 or 「交給小明吧，謝謝」.
var answerFillers = strings.NewReplacer(
	"我是說", "", "我說的是", "", "就是", "", "交給", "", "麻煩", "", "那位", "", "這位", "",
	"謝謝", "", "感謝", "", "還有", "", "是", "", "給", "", "請", "", "找", "", "讓", "", "叫", "",
	"和", "", "跟", "", "的", "", "吧", "", "喔", "", "哦", "", "啦", "", "呀", "", "囉", "", "就", "",
)

// isBareAnswer reports whether text only names team members (a reply to
// "which one do you mean?") rather than making a request of its own.
func isBareAnswer(text string, mentions []mention) bool {
	if len(mentions) == 0 {
		return false
	}
	rest := text
	for i := len(mentions) - 1; i >= 0; i-- {
		m := mentions[i]
		rest = rest[:m.pos] + " " + rest[m.end:]
	}
	rest = answerFillers.Replace(rest)
	return strings.TrimFunc(rest, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) }) == ""
}

// dispatchWork hands text, the answer to "what should they do?", to the
// people the previous message named on its own.
func dispatchWork(text string, people []mention) (domain.ChatMessage, error) {
	title := deriveTitle(text, nil)
	var cb callBuilder
	for _, m := range people {
		if err := cb.add(ports.FuncDispatchTask, dispatchArgs(m, title, text)); err != nil {
			return domain.ChatMessage{}, err
		}
	}
	return cb.message(), nil
}

// askWhatReply answers a message that only names people: it asks what to
// hand them, as a question the next message can answer.
func askWhatReply(people []mention) string {
	names := make([]string, 0, len(people))
	for _, m := range people {
		name := m.entry.Name
		if m.ambiguous() {
			name = m.said
		}
		names = append(names, name)
	}
	return "好的，請問要交給" + strings.Join(names, "、") + "處理什麼事？"
}

// cancelledReply acknowledges that a pending request is dropped.
const cancelledReply = "好的，這件事先不交辦。有需要時再告訴我要請誰處理什麼事。"

// cancelAnswers are whole answers that drop the pending request.
var cancelAnswers = []string{"不用", "不用了", "先不用", "先不用了", "取消", "沒事", "沒事了", "不必", "不必了", "先這樣"}

// isCancellation reports whether an answer drops the pending request:
// 「算了」, 「先不用了，謝謝」 and the like, but not a task such as
// 「取消明天的會議」.
func isCancellation(text string) bool {
	t := strings.TrimFunc(strings.ReplaceAll(text, "謝謝", ""), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	return strings.HasPrefix(t, "算了") || slices.Contains(cancelAnswers, t)
}

// dispatchAnswer plans the original request for the members named in the
// answer. Each gets the part of the request that was addressed to the
// ambiguous name they resolve; when the request had no such part (the
// question was about something else) they get the whole request.
func dispatchAnswer(original string, answer []mention, roster []ports.RosterEntry) (domain.ChatMessage, error) {
	var open []segment // the parts addressed to an ambiguous name
	for _, seg := range splitInstructions(original, findMentions(original, roster)) {
		if seg.hasAmbiguous() {
			open = append(open, seg)
		}
	}
	var cb callBuilder
	for _, m := range answer {
		instructions := original
		for _, seg := range open {
			if seg.mayMean(m.entry.ID) {
				instructions = seg.text
				break
			}
		}
		if instructions == original && len(open) == 1 {
			instructions = open[0].text
		}
		title := deriveTitle(instructions, findMentions(instructions, roster))
		if err := cb.add(ports.FuncDispatchTask, ports.DispatchTaskArgs{
			AssigneeID:   m.entry.ID,
			AssigneeName: m.entry.Name,
			Title:        title,
			Instructions: instructions,
		}); err != nil {
			return domain.ChatMessage{}, err
		}
	}
	return cb.message(), nil
}

// segment is the part of a request meant for some of the people it names.
type segment struct {
	text     string
	mentions []mention
}

func (s segment) hasAmbiguous() bool {
	for _, m := range s.mentions {
		if m.ambiguous() {
			return true
		}
	}
	return false
}

func (s segment) mayMean(id string) bool {
	for _, m := range s.mentions {
		if m.ambiguous() && m.knows(id) {
			return true
		}
	}
	return false
}

// instructionSeparators end one person's part of a request:
// 「叫小明查報價，再叫小華約宏遠電子開會」 splits at the comma. 「、」 and 「和」
// do not, so 「請美華和小明一起整理名單」 stays one shared instruction.
const instructionSeparators = "，,。；;！!\n"

// splitInstructions cuts text into one segment per group of mentions: a new
// segment starts after the last clause separator in front of a mention.
// Mentions without a separator between them share a segment. A request that
// names one group is returned verbatim.
func splitInstructions(text string, mentions []mention) []segment {
	if len(mentions) == 0 {
		return []segment{{text: text}}
	}
	var (
		out   []segment
		start = 0
		group = []mention{mentions[0]}
	)
	for i := 1; i < len(mentions); i++ {
		gap := text[mentions[i-1].end:mentions[i].pos]
		k := strings.LastIndexAny(gap, instructionSeparators)
		if k < 0 {
			group = append(group, mentions[i])
			continue
		}
		_, size := utf8.DecodeRuneInString(gap[k:])
		cut := mentions[i-1].end + k + size
		out = append(out, segment{text: text[start:cut], mentions: group})
		start, group = cut, []mention{mentions[i]}
	}
	out = append(out, segment{text: text[start:], mentions: group})
	if len(out) == 1 {
		out[0].text = text
		return out
	}
	for i := range out {
		out[i].text = strings.Trim(strings.TrimSpace(out[i].text), "，,；; \n")
	}
	return out
}

// findMentions returns the roster members named in text, in order of first
// appearance. Longer names claim their span first, so a member called 小明 is
// not matched inside another member's name 王小明. Latin names match whole
// words only. Members named by exactly the same words are reported together
// as one ambiguous mention.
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
				start = i + len(n)
				if !wordBoundaries(lower, i, i+len(n)) {
					continue
				}
				hits = append(hits, hit{mi, text[i : i+len(n)], i, i + len(n)})
			}
		}
	}
	sort.SliceStable(hits, func(a, b int) bool {
		if la, lb := hits[a].to-hits[a].from, hits[b].to-hits[b].from; la != lb {
			return la > lb
		}
		return hits[a].from < hits[b].from
	})

	type span struct{ from, to int }
	var claimed []hit
	best := map[int]hit{}
	sharers := map[span][]int{} // members named by exactly the same words
	for _, h := range hits {
		overlapsOther := false
		for _, c := range claimed {
			if h.from < c.to && c.from < h.to && c.member != h.member {
				overlapsOther = true
				if c.from == h.from && c.to == h.to && !slices.Contains(sharers[span{c.from, c.to}], h.member) {
					sharers[span{c.from, c.to}] = append(sharers[span{c.from, c.to}], h.member)
				}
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
		m := mention{entry: roster[mi], said: h.said, pos: h.from, end: h.to}
		for _, other := range sharers[span{h.from, h.to}] {
			m.others = append(m.others, roster[other])
		}
		out = append(out, m)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].pos < out[b].pos })
	return out
}

// wordBoundaries reports whether text[from:to] is not glued to Latin
// letters or digits on either side, so the alias "Ming" is found in
// 「叫Ming查」 and 「Ming, please」 but not in "Mingda" or "Timing". CJK names
// need no boundary.
func wordBoundaries(text string, from, to int) bool {
	if isASCIIAlnum(text[from]) && from > 0 && isASCIIAlnum(text[from-1]) {
		return false
	}
	if isASCIIAlnum(text[to-1]) && to < len(text) && isASCIIAlnum(text[to]) {
		return false
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// titleLeadTrim is what may separate a name from the words addressed to
// that person, e.g. the comma in 「小華，約宏遠電子開會」.
const titleLeadTrim = "，,、：: \t\u3000"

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
	case meeting:
		if party, _ := extractMeetingParty(text); party != "" {
			return party + meetingKind(text) + "安排"
		}
	}

	t := collapseSpace(text)
	for _, p := range []string{"另外", "然後", "並且", "並", "再", "也", "可以", "能不能", "麻煩", "幫我", "幫忙", "請", "叫", "讓", "要"} {
		t = strings.TrimPrefix(t, p)
	}
	for _, m := range mentions {
		if strings.HasPrefix(t, m.said) {
			t = strings.TrimLeft(strings.TrimPrefix(t, m.said), titleLeadTrim)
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

// addressMarkers, at the end of the words in front of a name, hand the
// work to that person: 「請小明…」, 「幫我叫小明…」, 「交給美玲…」.
var addressMarkers = []string{"請", "叫", "讓", "麻煩", "拜託", "交給", "交代", "派"}

// handOverMarkers in front of a name hand over the work only when the name
// is followed by a handling verb: 「給美玲處理」 but not 「寄給美玲」.
var handOverMarkers = []string{"給", "找"}

// handlingVerbs follow the name in 「給美玲處理」, 「找阿傑負責」.
var handlingVerbs = []string{"處理", "負責", "辦", "去", "來", "幫忙", "跟進"}

// addressFillers may open a clause in front of the addressed name:
// 「另外小明…」, 「然後美華…」.
var addressFillers = []string{"另外", "然後", "接著", "還有", "以及", "最後", "那", "再", "也", "並", "好", "嗯"}

// contextWords after a name in its clause make it the subject of a remark,
// not the person asked: 「小華今天請假」, 「美華也一起出席」.
var contextWords = []string{"請假", "休假", "放假", "不在", "出差", "生病", "病假", "出席", "參加", "列席", "與會"}

// conjunctions link a name to the addressed name before it: 「請美華和小明…」.
var conjunctions = []string{"和", "、", "及", "與", "以及"}

// addresseeSeparators end the clause around a name.
const addresseeSeparators = "，,。；;！!？?\n：:"

// addressees returns the mentions the request addresses: a name right after
// 請/叫/讓/麻煩/交給 …, after 給/找 when a handling verb follows, at the start
// of a clause (「小明，查一下…」), or joined by 和/、 to an addressed name. A
// name mentioned as context, such as someone on leave (「小華今天請假」), a
// recipient (「寄給美玲」), someone to meet or work with (「約小華」, 「跟小華一起」,
// 「幫小華」) or an attendee (「美華也一起出席」), gets no task.
func addressees(text string, mentions []mention) []mention {
	var out []mention
	addressed := make([]bool, len(mentions))
	for i, m := range mentions {
		clauseStart := 0
		if k := strings.LastIndexAny(text[:m.pos], addresseeSeparators); k >= 0 {
			_, size := utf8.DecodeRuneInString(text[k:])
			clauseStart = k + size
		}
		prefix := strings.TrimSpace(text[clauseStart:m.pos])
		rest := text[m.end:]
		if k := strings.IndexAny(rest, addresseeSeparators); k >= 0 {
			rest = rest[:k]
		}
		rest = strings.TrimSpace(rest)
		context := containsAny(rest, contextWords)

		switch {
		case i > 0 && addressed[i-1] && slices.Contains(conjunctions, strings.TrimSpace(text[mentions[i-1].end:m.pos])):
			addressed[i] = !context
		case hasAnySuffix(prefix, addressMarkers):
			addressed[i] = !context
		case hasAnySuffix(prefix, handOverMarkers):
			addressed[i] = hasAnyPrefix(rest, handlingVerbs)
		case trimFillers(prefix) == "":
			addressed[i] = !context
		}
		if addressed[i] {
			out = append(out, m)
		}
	}
	return out
}

func trimFillers(s string) string {
	for changed := true; changed; {
		changed = false
		s = strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
		for _, f := range addressFillers {
			if strings.HasPrefix(s, f) {
				s, changed = strings.TrimPrefix(s, f), true
			}
		}
	}
	return s
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func hasAnySuffix(s string, words []string) bool {
	for _, w := range words {
		if strings.HasSuffix(s, w) {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, words []string) bool {
	for _, w := range words {
		if strings.HasPrefix(s, w) {
			return true
		}
	}
	return false
}

// courtesyWords are whole messages of thanks, acknowledgement or greeting.
var courtesyWords = []string{
	"麻煩你了", "麻煩了", "辛苦你了", "辛苦了", "辛苦", "謝謝你", "謝謝您", "謝謝", "感謝", "多謝", "謝啦", "謝了", "3q", "thanks", "thank you", "thx",
	"不客氣", "沒問題", "知道了", "了解", "瞭解", "收到", "好的", "好喔", "好哦", "好啊", "好滴", "好", "ok", "okay", "讚", "太好了", "很好",
	"嗯嗯", "嗯", "對", "是的", "你好", "您好", "哈囉", "嗨", "hi", "hello", "早安", "午安", "晚安", "👍", "🙏",
}

// isCourtesy reports whether text is only courtesy or chit-chat such as
// 「好，謝謝」, 「OK 收到」 or 「辛苦了！」.
func isCourtesy(text string) bool {
	t := strings.ToLower(text)
	for _, w := range courtesyWords {
		t = strings.ReplaceAll(t, w, " ")
	}
	t = strings.TrimFunc(t, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || r == '～' || r == '~'
	})
	return t == "" && strings.TrimSpace(text) != ""
}

// workKeywords mark a work request even when nobody is named.
var workKeywords = []string{
	"報價", "开会", "開會", "會議", "檢討", "查", "整理", "安排", "寄", "準備", "處理", "聯絡", "聯繫", "回覆",
	"確認", "拜訪", "提供", "統計", "彙整", "製作", "規劃", "追蹤", "跟進", "通知", "預約", "訂",
}

// looksLikeWork reports whether text asks for work to be done: it has a
// dispatch verb (請假 and 請問 do not count) or a task keyword such as 報價,
// 開會, 查, 整理 or 約.
func looksLikeWork(text string) bool {
	t := strings.NewReplacer("請假", "", "請問", "", "謝謝", "").Replace(text)
	return containsAny(t, dispatchVerbs) || containsAny(t, workKeywords) || mentionsMeeting(t)
}

// courtesyReply answers thanks or an acknowledgement briefly. It never ends
// in a question, so the next message is not read as an answer.
func courtesyReply(text string) string {
	if containsAny(strings.ToLower(text), []string{"謝", "感謝", "辛苦", "麻煩", "3q", "thank", "thx"}) {
		return "不客氣！有新的工作要交辦時，直接告訴我要請誰處理什麼事就可以了。"
	}
	return "好的！有新的工作要交辦時，直接告訴我要請誰處理什麼事就可以了。"
}

// notedReply answers a remark that is neither a request nor a courtesy. It
// does not ask anything either.
func notedReply(roster []ports.RosterEntry) string {
	if len(roster) == 0 {
		return "了解。目前沒有可以交辦的團隊成員。"
	}
	return "了解。需要交辦工作時，請告訴我要請誰處理什麼事，例如「請" + roster[0].Name + "…」。"
}

// unknownAssigneeReply explains that no assignee could be identified and,
// when somebody could be, ends with a question, so a reply that only names
// a member is understood as the assignee of this request.
func unknownAssigneeReply(roster []ports.RosterEntry) string {
	if len(roster) == 0 {
		return "抱歉，我無法判斷這件事要交給誰處理，而且目前沒有可以交辦的團隊成員。"
	}
	names := make([]string, 0, len(roster))
	for _, e := range roster {
		names = append(names, e.Name)
	}
	return "抱歉，我無法判斷這件事要交給誰處理。目前可以交辦的成員有：" +
		strings.Join(names, "、") + "。請在訊息中指明承辦人，例如「請" + roster[0].Name + "…」。\n請問要交給哪一位？"
}
