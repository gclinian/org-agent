package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// titleFallbackRunes is how much of the instructions becomes the title when
// the model gives none.
const titleFallbackRunes = 24

// SupervisorConfig configures a Supervisor.
type SupervisorConfig struct {
	// LLM is the chat model (required).
	LLM ports.LLMProvider
	// Location is the organisation's time zone. Nil uses the location of
	// the input's Now.
	Location *time.Location
	// Logger receives structured logs; nil means slog.Default().
	Logger *slog.Logger
}

// Supervisor is the boss-facing agent. It implements ports.SupervisorAgent
// and is safe for concurrent use.
type Supervisor struct {
	llm ports.LLMProvider
	loc *time.Location
	log *slog.Logger
}

var _ ports.SupervisorAgent = (*Supervisor)(nil)

// NewSupervisor validates cfg and returns a Supervisor.
func NewSupervisor(cfg SupervisorConfig) (*Supervisor, error) {
	if cfg.LLM == nil {
		return nil, errors.New("agent: supervisor requires an LLM provider")
	}
	return &Supervisor{
		llm: cfg.LLM,
		loc: cfg.Location,
		log: loggerOrDefault(cfg.Logger).With("component", "supervisor_agent"),
	}, nil
}

// Plan asks the model, in a single call, whether in.Text hands work to team
// members, and turns its dispatch_task calls into a validated plan. Every
// DispatchPlan.AssigneeID is guaranteed to be a member of in.Team, whatever
// the model says, and a plan without dispatches always carries a Reply.
func (s *Supervisor) Plan(ctx context.Context, in ports.SupervisorInput) (*ports.SupervisorPlan, error) {
	loc := resolveLocation(s.loc, in.Now)
	history := conversationHistory(in.History)
	messages := make([]domain.ChatMessage, 0, len(history)+2)
	messages = append(messages, domain.ChatMessage{Role: domain.ChatRoleSystem, Content: supervisorSystemPrompt(in, loc)})
	messages = append(messages, history...)
	messages = append(messages, domain.ChatMessage{Role: domain.ChatRoleUser, Content: in.Text})
	req := ports.ChatRequest{
		Messages:   messages,
		Tools:      []ports.ToolSpec{dispatchTaskSpec()},
		ToolChoice: ports.ToolChoiceAuto,
	}
	s.log.DebugContext(ctx, "supervisor planning", "sender_id", in.Sender.ID, "text", in.Text,
		"team_size", len(in.Team), "history_turns", len(history))

	resp, err := s.llm.Chat(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("agent: supervisor chat: %w", err)
	}
	if resp == nil {
		return nil, errors.New("agent: supervisor chat: provider returned no response")
	}

	plan, unresolved := s.collectDispatches(ctx, resp.Message.ToolCalls, in)
	plan.Reply = strings.TrimSpace(resp.Message.Content)
	if len(unresolved) > 0 {
		plan.Reply = joinNonEmpty("\n\n", plan.Reply, unresolvedReply(unresolved, in.Team))
	}
	if len(plan.Dispatches) == 0 && plan.Reply == "" {
		plan.Reply = helpReply(in.Team)
	}

	s.log.InfoContext(ctx, "supervisor plan ready",
		"sender_id", in.Sender.ID,
		"tool_calls", len(resp.Message.ToolCalls),
		"dispatches", len(plan.Dispatches),
		"unresolved", len(unresolved))
	return plan, nil
}

// conversationHistory keeps the plain user and assistant turns of h, in
// order, as text only: empty turns and every other role are dropped, and so
// are tool calls, which a supervisor conversation never replays (an
// assistant message with tool calls but no tool answers is invalid).
func conversationHistory(h []domain.ChatMessage) []domain.ChatMessage {
	out := make([]domain.ChatMessage, 0, len(h))
	for _, m := range h {
		if m.Role != domain.ChatRoleUser && m.Role != domain.ChatRoleAssistant {
			continue
		}
		if content := strings.TrimSpace(m.Content); content != "" {
			out = append(out, domain.ChatMessage{Role: m.Role, Content: content})
		}
	}
	return out
}

// unresolvedName is an assignee the model named that could not be mapped to
// exactly one team member.
type unresolvedName struct {
	name       string
	candidates []domain.Employee // two or more when ambiguous
}

// collectDispatches decodes the dispatch_task calls, resolves assignees
// against the team and merges calls for the same person.
func (s *Supervisor) collectDispatches(ctx context.Context, calls []domain.ToolCall, in ports.SupervisorInput) (*ports.SupervisorPlan, []unresolvedName) {
	plan := &ports.SupervisorPlan{}
	var unresolved []unresolvedName
	index := map[string]int{} // assignee ID -> position in plan.Dispatches

	for _, call := range calls {
		if call.Name != ports.FuncDispatchTask {
			s.log.WarnContext(ctx, "supervisor model called an unknown function", "function", call.Name)
			continue
		}
		var args ports.DispatchTaskArgs
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			s.log.WarnContext(ctx, "skipping dispatch_task call with malformed arguments",
				"call_id", call.ID, "error", err)
			continue
		}
		assignee, candidates := resolveAssignee(args, in.Team)
		if assignee == nil {
			name := strings.TrimSpace(args.AssigneeName)
			if name == "" {
				name = strings.TrimSpace(args.AssigneeID)
			}
			unresolved = appendUnresolved(unresolved, unresolvedName{name: name, candidates: candidates})
			s.log.InfoContext(ctx, "dispatch_task assignee not resolved",
				"assignee_name", args.AssigneeName, "assignee_id", args.AssigneeID, "candidates", len(candidates))
			continue
		}

		instructions := strings.TrimSpace(args.Instructions)
		if instructions == "" {
			instructions = strings.TrimSpace(in.Text)
		}
		title := strings.TrimSpace(args.Title)
		if title == "" {
			title = titleFromInstructions(instructions)
		}

		if i, ok := index[assignee.ID]; ok {
			d := &plan.Dispatches[i]
			d.Title = appendDistinct(d.Title, title, "、")
			d.Instructions = appendDistinct(d.Instructions, instructions, "\n")
			continue
		}
		index[assignee.ID] = len(plan.Dispatches)
		plan.Dispatches = append(plan.Dispatches, ports.DispatchPlan{
			AssigneeID:   assignee.ID,
			Title:        title,
			Instructions: instructions,
		})
	}
	return plan, unresolved
}

// resolveAssignee maps the model's assignee to exactly one team member. It
// tries the ID first, then the name, then the ID interpreted as a name. When
// the name is ambiguous the matching members are returned as candidates.
func resolveAssignee(args ports.DispatchTaskArgs, team []domain.Employee) (*domain.Employee, []domain.Employee) {
	if id := strings.TrimSpace(args.AssigneeID); id != "" {
		for i := range team {
			if team[i].ID == id {
				return &team[i], nil
			}
		}
	}
	var ambiguous []domain.Employee
	for _, q := range []string{args.AssigneeName, args.AssigneeID} {
		matches := matchByName(q, team)
		switch {
		case len(matches) == 1:
			return &matches[0], nil
		case len(matches) > 1:
			if exact := exactNameMatches(q, matches); len(exact) == 1 {
				return &exact[0], nil
			}
			if ambiguous == nil {
				ambiguous = matches
			}
		}
	}
	return nil, ambiguous
}

func matchByName(q string, team []domain.Employee) []domain.Employee {
	var out []domain.Employee
	for _, e := range team {
		if e.MatchesName(q) {
			out = append(out, e)
		}
	}
	return out
}

// exactNameMatches narrows candidates to those whose name or an alias equals
// q, so "王小明" picks 王小明 over a colleague whose alias is just "小明".
func exactNameMatches(q string, candidates []domain.Employee) []domain.Employee {
	q = normalizeName(q)
	var out []domain.Employee
	for _, e := range candidates {
		for _, n := range append([]string{e.Name}, e.Aliases...) {
			if normalizeName(n) == q {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

// normalizeName mirrors domain's name normalisation: case-insensitive and
// blind to white space.
func normalizeName(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

func appendUnresolved(list []unresolvedName, u unresolvedName) []unresolvedName {
	for _, x := range list {
		if normalizeName(x.name) == normalizeName(u.name) {
			return list
		}
	}
	return append(list, u)
}

// appendDistinct joins add onto base with sep unless base already contains
// it verbatim (two identical fallbacks must not repeat the request).
func appendDistinct(base, add, sep string) string {
	switch {
	case add == "" || add == base:
		return base
	case base == "":
		return add
	default:
		return base + sep + add
	}
}

// titleFromInstructions derives a short title from the first line of the
// instructions.
func titleFromInstructions(instructions string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(instructions), "\n")
	if t := truncateRunes(first, titleFallbackRunes); t != "" {
		return t
	}
	return "主管交辦事項"
}

// unresolvedReply explains which names could not be assigned and who can be.
func unresolvedReply(unresolved []unresolvedName, team []domain.Employee) string {
	var b strings.Builder
	var unknown []string
	for _, u := range unresolved {
		if len(u.candidates) > 1 {
			names := make([]string, 0, len(u.candidates))
			for _, c := range u.candidates {
				names = append(names, personLabel(c))
			}
			fmt.Fprintf(&b, "「%s」符合不只一位同仁（%s），請問是要交給哪一位？\n", displayName(u.name), strings.Join(names, "、"))
			continue
		}
		unknown = append(unknown, "「"+displayName(u.name)+"」")
	}
	if len(unknown) > 0 {
		fmt.Fprintf(&b, "找不到%s，這部分尚未交辦。\n", strings.Join(unknown, "、"))
	}
	b.WriteString(assignableLine(team))
	return b.String()
}

func displayName(name string) string {
	if name == "" {
		return "（未指名）"
	}
	return name
}

// helpReply is the answer when the model neither dispatched nor replied.
func helpReply(team []domain.Employee) string {
	return "我是您的總管助理，可以幫您把工作交辦給團隊成員。請告訴我要交給誰、做什麼，" +
		"例如：「請小明整理大安科技上一季的報價，並約下週三下午開檢討會」。\n" + assignableLine(team)
}

func assignableLine(team []domain.Employee) string {
	if len(team) == 0 {
		return "目前沒有可以交辦的團隊成員。"
	}
	names := make([]string, 0, len(team))
	for _, e := range team {
		names = append(names, personLabel(e))
	}
	return "目前可以交辦的對象：" + strings.Join(names, "、") + "。"
}

// BuildReport summarises a closed task deterministically, without calling
// the model. A completed task reads as an outcome: the meeting is the one
// that was booked (only when the create-meeting action ran), the executed
// outcomes are listed, and sections that merely offered other slots are left
// out. The draft's notes are carried over; its alternative slots never are.
func (s *Supervisor) BuildReport(ctx context.Context, in ports.ReportInput) (domain.TaskReport, error) {
	if err := ctx.Err(); err != nil {
		return domain.TaskReport{}, fmt.Errorf("agent: build report: %w", err)
	}
	loc := resolveLocation(s.loc, in.Now)
	t := in.Task
	report := domain.TaskReport{
		TaskID:        t.ID,
		Title:         t.Title,
		Status:        t.Status,
		Assigner:      in.Assigner.Name,
		Assignee:      in.Assignee.Name,
		Request:       t.OriginalRequest,
		FailureReason: t.FailureReason,
		Revisions:     t.Revision,
		ClosedAt:      in.Now.In(loc),
	}
	if t.ClosedAt != nil && !t.ClosedAt.IsZero() {
		report.ClosedAt = t.ClosedAt.In(loc)
	}
	completed := t.Status == domain.StatusCompleted
	if d := t.Draft; d != nil {
		report.Summary = d.Summary
		report.Sections = cloneSections(d.Sections)
		if completed {
			report.Sections = withoutSlotOffers(report.Sections)
		}
		report.Notes = strings.TrimSpace(d.Notes)
	}
	if t.Result != nil {
		for _, a := range t.Result.Actions {
			if sum := strings.TrimSpace(a.Summary); sum != "" {
				report.Outcomes = append(report.Outcomes, sum)
			}
		}
	}
	if completed {
		report.Meeting = bookedMeeting(t, loc)
	}
	report.Changes = reportChanges(t.Feedback)
	s.log.DebugContext(ctx, "task report built", "task_id", t.ID, "status", t.Status)
	return report, nil
}

// maxReportChanges and maxReportChangeRunes bound a report's change log, so
// a task sent back many times, or with a long reason, keeps the report short.
const (
	maxReportChanges     = 5
	maxReportChangeRunes = 120
)

// reportChanges turns the task's feedback into the report's change log,
// oldest first: each entry is one line, entries without text are skipped and
// only the latest maxReportChanges are kept.
func reportChanges(feedback []domain.Feedback) []domain.ReportChange {
	var out []domain.ReportChange
	for _, f := range feedback {
		note := strings.Join(strings.Fields(f.Text), " ")
		if note == "" {
			continue
		}
		if utf8.RuneCountInString(note) > maxReportChangeRunes {
			note = truncateRunes(note, maxReportChangeRunes-1)
		}
		out = append(out, domain.ReportChange{
			Revision:   f.Revision,
			Note:       note,
			FromSystem: f.FromSystem(),
		})
	}
	if len(out) > maxReportChanges {
		out = out[len(out)-maxReportChanges:]
	}
	return out
}

// bookedMeeting returns the meeting the create-meeting action wrote, as the
// tool reported it, falling back to the approved proposal when the output
// cannot be read. Without an executed create-meeting action nothing was
// booked and it returns nil, so the report never claims a meeting that is
// still only a proposal.
func bookedMeeting(t domain.Task, loc *time.Location) *domain.MeetingProposal {
	if t.Result == nil {
		return nil
	}
	for _, a := range t.Result.Actions {
		if a.Tool != ports.ToolCalendarCreateMeeting {
			continue
		}
		var out ports.CreateMeetingResult
		if len(a.Output) > 0 && json.Unmarshal(a.Output, &out) == nil && !out.Meeting.Start.IsZero() && out.Meeting.End.After(out.Meeting.Start) {
			m := out.Meeting
			return meetingIn(domain.MeetingProposal{
				Title: m.Title, Start: m.Start, End: m.End,
				Attendees: m.Attendees, Location: m.Location, Agenda: m.Agenda,
			}, loc)
		}
		if t.Draft != nil && t.Draft.Meeting != nil {
			return meetingIn(*t.Draft.Meeting, loc)
		}
	}
	return nil
}

// slotOfferTitles mark a section that lists other possible meeting slots.
// Drafts keep alternatives in Draft.AlternativeSlots now, but a model may
// still write them as a section; once a meeting is booked they are noise.
var slotOfferTitles = []string{"可行時段", "替代時段", "備選時段", "其他時段", "候選時段"}

// withoutSlotOffers drops sections whose title marks them as slot offers.
func withoutSlotOffers(sections []domain.CardSection) []domain.CardSection {
	var out []domain.CardSection
	for _, s := range sections {
		if !slices.ContainsFunc(slotOfferTitles, func(k string) bool { return strings.Contains(s.Title, k) }) {
			out = append(out, s)
		}
	}
	return out
}

func cloneSections(in []domain.CardSection) []domain.CardSection {
	if len(in) == 0 {
		return nil
	}
	out := make([]domain.CardSection, len(in))
	for i, s := range in {
		out[i] = domain.CardSection{Title: s.Title, Items: append([]string(nil), s.Items...)}
	}
	return out
}

// meetingIn returns a copy of m with its times in loc.
func meetingIn(m domain.MeetingProposal, loc *time.Location) *domain.MeetingProposal {
	m.Start = m.Start.In(loc)
	m.End = m.End.In(loc)
	m.Attendees = append([]string(nil), m.Attendees...)
	return &m
}
