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

// Limits applied to drafts.
const (
	// DefaultMaxSteps is the number of model calls a drafting run may make
	// when EmployeeConfig.MaxSteps is zero.
	DefaultMaxSteps = 8
	// maxNudges is how many times a model that answers in prose is reminded
	// to call submit_draft before the run fails.
	maxNudges = 2
	// maxSections and maxSectionItems cap the size of a draft.
	maxSections     = 6
	maxSectionItems = 8
	// maxMeetingDuration is the longest meeting the agent may propose.
	maxMeetingDuration = 8 * time.Hour
	// maxAlternativeSlots caps the alternative meeting slots of a draft.
	maxAlternativeSlots = 5
)

// Budget for replaying a stored transcript on a redraft. Every redraft used
// to replay the whole conversation and store it back larger, so after enough
// rejections the prompt outgrew the model's context window. Within the
// budget the conversation is replayed as it is, so the model keeps its tool
// results; beyond it the redraft starts from a compact summary instead (see
// compactRedraftMessage). One drafting round is typically 6 to 10 messages
// and a few thousand characters, so the budget allows several revisions of
// full replay.
// 30 000 characters of mostly Chinese text is roughly 30k to 45k tokens,
// well inside the 128k-token windows of current chat models, with room left
// for the system prompt, the tool schemas and the new round's tool results.
const (
	// MaxReplayMessages is the most stored messages (system message
	// excluded) a redraft replays.
	MaxReplayMessages = 40
	// MaxReplayChars is the most characters (runes of message contents, tool
	// call arguments and tool call metadata) a redraft replays.
	MaxReplayChars = 30000
)

// Errors returned by Employee.Draft. They are wrapped; use errors.Is.
var (
	// ErrStepLimit means the model used every allowed call without
	// submitting a valid draft.
	ErrStepLimit = errors.New("agent: step limit reached before a draft was submitted")
	// ErrNoSubmission means the model kept answering in prose and never
	// called submit_draft, even after being reminded.
	ErrNoSubmission = errors.New("agent: model never submitted a draft")
)

// EmployeeConfig configures an Employee.
type EmployeeConfig struct {
	// LLM is the chat model (required).
	LLM ports.LLMProvider
	// Tools is the tool registry (required). Only read-only tools are ever
	// offered to the model or executed.
	Tools ports.ToolRegistry
	// Location is the organisation's time zone. Nil uses the location of
	// the input's Now.
	Location *time.Location
	// Logger receives structured logs; nil means slog.Default().
	Logger *slog.Logger
	// MaxSteps caps the model calls of one drafting run; 0 means
	// DefaultMaxSteps.
	MaxSteps int
}

// Employee is an employee's personal agent. It implements
// ports.EmployeeAgent and is safe for concurrent use.
type Employee struct {
	llm      ports.LLMProvider
	tools    ports.ToolRegistry
	loc      *time.Location
	log      *slog.Logger
	maxSteps int
}

var _ ports.EmployeeAgent = (*Employee)(nil)

// NewEmployee validates cfg and returns an Employee.
func NewEmployee(cfg EmployeeConfig) (*Employee, error) {
	if cfg.LLM == nil {
		return nil, errors.New("agent: employee requires an LLM provider")
	}
	if cfg.Tools == nil {
		return nil, errors.New("agent: employee requires a tool registry")
	}
	if cfg.MaxSteps < 0 {
		return nil, fmt.Errorf("agent: employee MaxSteps must not be negative, got %d", cfg.MaxSteps)
	}
	steps := cfg.MaxSteps
	if steps == 0 {
		steps = DefaultMaxSteps
	}
	return &Employee{
		llm:      cfg.LLM,
		tools:    cfg.Tools,
		loc:      cfg.Location,
		log:      loggerOrDefault(cfg.Logger).With("component", "employee_agent"),
		maxSteps: steps,
	}, nil
}

// draftRun is the state of one Draft call.
type draftRun struct {
	in         ports.DraftInput
	loc        *time.Location
	log        *slog.Logger
	offered    map[string]bool // read-only tools offered to the model
	transcript []domain.ChatMessage
	trace      []ports.ToolTrace
}

// Draft runs the read-only tool-calling loop until the model submits a valid
// draft. Infrastructure failures (model or tool) are returned wrapped and the
// orchestrator retries; problems the model can fix are fed back to it.
func (e *Employee) Draft(ctx context.Context, in ports.DraftInput) (*ports.DraftOutput, error) {
	loc := resolveLocation(e.loc, in.Now)
	run := &draftRun{
		in:      in,
		loc:     loc,
		log:     e.log.With("task_id", in.Task.ID, "assignee_id", in.Assignee.ID),
		offered: map[string]bool{},
	}

	specs := e.offeredSpecs(run)
	var redraft bool
	run.transcript, redraft = initialTranscript(in, loc)
	run.log.InfoContext(ctx, "drafting started",
		"redraft", redraft, "messages", len(run.transcript), "tools", len(specs), "max_steps", e.maxSteps)

	nudges := 0
	for step := 1; step <= e.maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("agent: drafting interrupted before step %d: %w", step, err)
		}
		resp, err := e.llm.Chat(ctx, ports.ChatRequest{
			Messages:   slices.Clone(run.transcript),
			Tools:      specs,
			ToolChoice: ports.ToolChoiceAuto,
		})
		if err != nil {
			return nil, fmt.Errorf("agent: employee chat (step %d): %w", step, err)
		}
		if resp == nil {
			return nil, fmt.Errorf("agent: employee chat (step %d): provider returned no response", step)
		}
		msg := resp.Message
		msg.Role = domain.ChatRoleAssistant
		run.transcript = append(run.transcript, msg)
		run.log.DebugContext(ctx, "model turn", "step", step, "tool_calls", len(msg.ToolCalls), "content", msg.Content)

		if len(msg.ToolCalls) == 0 {
			if nudges >= maxNudges {
				return nil, fmt.Errorf("%w (after %d reminders)", ErrNoSubmission, nudges)
			}
			nudges++
			run.transcript = append(run.transcript, domain.ChatMessage{Role: domain.ChatRoleUser, Content: nudgeMessage})
			continue
		}

		draft, err := e.handleToolCalls(ctx, run, msg.ToolCalls)
		if err != nil {
			return nil, err
		}
		if draft != nil {
			run.log.InfoContext(ctx, "draft submitted",
				"steps", step, "tool_calls", len(run.trace), "meeting", draft.Meeting != nil)
			return &ports.DraftOutput{Draft: *draft, Transcript: run.transcript, Trace: run.trace}, nil
		}
	}
	return nil, fmt.Errorf("%w (%d steps)", ErrStepLimit, e.maxSteps)
}

// offeredSpecs returns the read-only tool specs plus submit_draft, and
// records which tool names may be executed.
func (e *Employee) offeredSpecs(run *draftRun) []ports.ToolSpec {
	var specs []ports.ToolSpec
	for _, s := range e.tools.Specs(false) {
		// Defence in depth: never trust the registry's filter alone, and
		// never let a registered tool shadow the terminal function.
		if s.Mutating || s.Name == ports.FuncSubmitDraft {
			continue
		}
		run.offered[s.Name] = true
		specs = append(specs, s)
	}
	return append(specs, submitDraftSpec())
}

// initialTranscript starts a first draft, or continues the stored
// conversation of a redraft with a fresh system message and the feedback.
// A stored conversation over the replay budget, or one that is not a valid
// tool-calling conversation, is replaced by a compact restatement of the
// task (compactRedraftMessage). It reports whether the run is a redraft.
func initialTranscript(in ports.DraftInput, loc *time.Location) ([]domain.ChatMessage, bool) {
	system := domain.ChatMessage{Role: domain.ChatRoleSystem, Content: employeeSystemPrompt(in, loc)}
	fb, hasFeedback := in.Task.LatestFeedback()
	if len(in.Task.Transcript) == 0 || !hasFeedback || strings.TrimSpace(fb.Text) == "" {
		return []domain.ChatMessage{
			system,
			{Role: domain.ChatRoleUser, Content: taskBriefMessage(in)},
		}, false
	}
	stored := in.Task.Transcript
	if stored[0].Role == domain.ChatRoleSystem {
		stored = stored[1:]
	}
	feedback := feedbackMessage(fb, in.Assignee.Name)
	if !withinReplayBudget(stored) || !replayable(stored) {
		// One user message, so the request alternates roles like any other.
		return []domain.ChatMessage{
			system,
			{Role: domain.ChatRoleUser, Content: compactRedraftMessage(in, loc) + "\n\n" + feedback},
		}, true
	}
	out := make([]domain.ChatMessage, 0, len(stored)+2)
	out = append(out, system)
	out = append(out, stored...)
	return append(out, domain.ChatMessage{Role: domain.ChatRoleUser, Content: feedback}), true
}

// withinReplayBudget reports whether msgs may be replayed as they are.
func withinReplayBudget(msgs []domain.ChatMessage) bool {
	if len(msgs) > MaxReplayMessages {
		return false
	}
	chars := 0
	for _, m := range msgs {
		chars += utf8.RuneCountInString(m.Content)
		for _, c := range m.ToolCalls {
			chars += utf8.RuneCountInString(c.Arguments) + len(c.Extra)
		}
		if chars > MaxReplayChars {
			return false
		}
	}
	return true
}

// replayable reports whether msgs (the stored transcript without its system
// message) can follow a system message in a request that OpenAI-compatible
// providers accept: it starts with a user turn, and every assistant tool call
// is answered, in order, by exactly one tool message, with no tool message
// anywhere else.
func replayable(msgs []domain.ChatMessage) bool {
	if len(msgs) == 0 || msgs[0].Role != domain.ChatRoleUser {
		return false
	}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch {
		case m.Role == domain.ChatRoleSystem || m.Role == domain.ChatRoleTool:
			return false
		case m.Role == domain.ChatRoleAssistant && len(m.ToolCalls) > 0:
			for j, c := range m.ToolCalls {
				k := i + 1 + j
				if k >= len(msgs) || msgs[k].Role != domain.ChatRoleTool || msgs[k].ToolCallID != c.ID {
					return false
				}
			}
			i += len(m.ToolCalls)
		}
	}
	return true
}

// handleToolCalls answers every tool call of one assistant turn, in order,
// with exactly one tool message. It returns the draft when submit_draft
// succeeded, and an error only for infrastructure failures.
func (e *Employee) handleToolCalls(ctx context.Context, run *draftRun, calls []domain.ToolCall) (*domain.Draft, error) {
	var draft *domain.Draft
	for _, call := range calls {
		var content string
		switch {
		case call.Name == ports.FuncSubmitDraft:
			if len(calls) > 1 {
				content = errorContent("submit_draft 不能和其他工具在同一輪呼叫。請先檢視這一輪的工具結果，再單獨呼叫 submit_draft 重新提交。")
				break
			}
			d, problem := buildDraft(call.Arguments, run.in.Assignee, run.loc, run.in.Now)
			if problem != "" {
				run.log.InfoContext(ctx, "submit_draft rejected", "reason", problem)
				content = errorContent(problem)
				break
			}
			draft = d
			content = mustJSON(map[string]string{"status": "submitted"})
		case run.offered[call.Name]:
			c, err := e.execute(ctx, run, call)
			if err != nil {
				return nil, err
			}
			content = c
		default:
			content = errorContent(e.unavailableToolMessage(call.Name))
			run.log.WarnContext(ctx, "model called an unavailable tool", "tool", call.Name)
		}
		run.transcript = append(run.transcript, domain.ChatMessage{
			Role:       domain.ChatRoleTool,
			Content:    content,
			ToolCallID: call.ID,
			Name:       call.Name,
		})
	}
	return draft, nil
}

func (e *Employee) unavailableToolMessage(name string) string {
	if t, ok := e.tools.Get(name); ok && t.Spec().Mutating {
		return fmt.Sprintf("工具 %s 會產生實際變更，草擬階段不能執行。請把它放進 submit_draft 的提案（例如 meeting 欄位），承辦人核准後才會執行。", name)
	}
	return fmt.Sprintf("沒有名為 %s 的工具，請只使用提供的工具。", name)
}

// execute runs one read-only tool and returns the tool message content.
// Argument problems are reported to the model; anything else aborts.
func (e *Employee) execute(ctx context.Context, run *draftRun, call domain.ToolCall) (string, error) {
	args := strings.TrimSpace(call.Arguments)
	if args == "" {
		args = "{}"
	}
	started := time.Now()
	res, err := e.tools.Execute(ctx, call.Name, ports.ToolInput{
		Arguments: json.RawMessage(args),
		Actor:     run.in.Assignee,
		TaskID:    run.in.Task.ID,
	})
	tr := ports.ToolTrace{Name: call.Name, Arguments: call.Arguments, Duration: time.Since(started)}

	switch {
	case err == nil:
		tr.Summary = res.Summary
		run.trace = append(run.trace, tr)
		run.log.InfoContext(ctx, "tool executed", "tool", call.Name, "duration", tr.Duration)
		content := strings.TrimSpace(string(res.Content))
		if content == "" {
			content = "{}"
		}
		return content, nil
	case ports.IsToolArgumentError(err):
		tr.Error = err.Error()
		run.trace = append(run.trace, tr)
		run.log.InfoContext(ctx, "tool rejected its arguments", "tool", call.Name, "error", err)
		return errorContent(err.Error()), nil
	case errors.Is(err, ports.ErrToolNotFound):
		run.log.WarnContext(ctx, "offered tool disappeared from the registry", "tool", call.Name)
		return errorContent(e.unavailableToolMessage(call.Name)), nil
	default:
		return "", fmt.Errorf("agent: tool %s: %w", call.Name, err)
	}
}

// buildDraft decodes and validates submit_draft arguments against now. A
// non-empty problem is a zh-TW explanation for the model.
func buildDraft(raw string, assignee domain.Employee, loc *time.Location, now time.Time) (*domain.Draft, string) {
	var args ports.SubmitDraftArgs
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, fmt.Sprintf("submit_draft 的參數不是有效的 JSON 物件（%v），請修正後重新提交。", err)
	}
	d := &domain.Draft{
		Summary:  strings.TrimSpace(args.Summary),
		Sections: normalizeSections(args.Sections),
		Notes:    strings.TrimSpace(args.Notes),
	}
	if d.Summary == "" {
		return nil, "summary 為必填，請用一到三句話說明結果後重新提交。"
	}
	if args.Meeting != nil {
		m, problem := meetingProposal(*args.Meeting, assignee, loc, now)
		if problem != "" {
			return nil, problem
		}
		d.Meeting = m
		d.AlternativeSlots = alternativeSlots(args.Meeting.Alternatives, *m, loc, now)
		d.PlannedActions = []domain.PlannedAction{{
			Tool:        ports.ToolCalendarCreateMeeting,
			Arguments:   json.RawMessage(mustJSON(m)),
			Description: fmt.Sprintf("建立會議「%s」%s", m.Title, domain.FormatTimeRange(m.Start, m.End)),
		}}
	}
	return d, ""
}

// meetingProposal validates a proposed meeting and converts it to loc. The
// start must lie after now: a model's date arithmetic is otherwise trusted
// blindly, and a meeting in the past cannot be booked.
func meetingProposal(a ports.MeetingArgs, assignee domain.Employee, loc *time.Location, now time.Time) (*domain.MeetingProposal, string) {
	title := strings.TrimSpace(a.Title)
	if title == "" {
		return nil, "meeting.title 為必填，請補上會議名稱後重新提交。"
	}
	start, problem := parseLocalTime("meeting.start", a.Start, loc)
	if problem != "" {
		return nil, problem
	}
	end, problem := parseLocalTime("meeting.end", a.End, loc)
	if problem != "" {
		return nil, problem
	}
	if !end.After(start) {
		return nil, "meeting.end 必須晚於 meeting.start，請修正後重新提交。"
	}
	if end.Sub(start) > maxMeetingDuration {
		return nil, "會議長度不可超過 8 小時，請修正 meeting.start／meeting.end 後重新提交。"
	}
	if !start.After(now) {
		now = now.In(loc)
		return nil, fmt.Sprintf("meeting.start（%s）不在未來：現在是 %s。請以 current_time 重新換算日期，必要時重新查詢空檔，提出現在之後的時段後重新提交。",
			start.In(loc).Format(time.RFC3339), now.Format(time.RFC3339))
	}
	var attendees []string
	for _, n := range a.Attendees {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(attendees, n) {
			attendees = append(attendees, n)
		}
	}
	if len(attendees) == 0 && strings.TrimSpace(assignee.Name) != "" {
		attendees = []string{strings.TrimSpace(assignee.Name)}
	}
	return &domain.MeetingProposal{
		Title:     title,
		Start:     start.In(loc),
		End:       end.In(loc),
		Attendees: attendees,
		Location:  strings.TrimSpace(a.Location),
		Agenda:    strings.TrimSpace(a.Agenda),
	}, ""
}

// parseLocalTime parses an RFC 3339 timestamp that must carry the offset loc
// has at that instant. A model that writes local wall-clock time with "Z"
// (or any other offset) would otherwise move the meeting by hours without
// anyone noticing, so a foreign offset is sent back rather than converted.
func parseLocalTime(field, value string, loc *time.Location) (time.Time, string) {
	value = strings.TrimSpace(value)
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Sprintf("%s「%s」不是帶時區位移的 RFC 3339 時間（例如 %s），請修正後重新提交。",
			field, value, exampleTimestamp(loc))
	}
	if got, want := utcOffset(t), utcOffset(t.In(loc)); got != want {
		return time.Time{}, fmt.Sprintf("%s「%s」的時區位移是 %s，但公司時區在該時間的位移是 %s。請用公司當地時間並寫上 %s（例如 %s），不要用 Z 或其他位移，確認時間正確後重新提交。",
			field, value, formatOffset(got), formatOffset(want), formatOffset(want), exampleTimestamp(loc))
	}
	return t, ""
}

// alternativeSlots converts the model's alternative slots. Alternatives are
// a courtesy to the reviewer, so a bad one is dropped instead of failing the
// whole draft: unparseable, foreign offset, not after now, not a valid
// interval, the proposed slot itself, or a repeat.
func alternativeSlots(in []ports.SlotArgs, proposed domain.MeetingProposal, loc *time.Location, now time.Time) []domain.TimeSlot {
	var out []domain.TimeSlot
	seen := []domain.TimeSlot{{Start: proposed.Start, End: proposed.End}}
	for _, a := range in {
		if len(out) == maxAlternativeSlots {
			break
		}
		start, p1 := parseLocalTime("start", a.Start, loc)
		end, p2 := parseLocalTime("end", a.End, loc)
		if p1 != "" || p2 != "" || !end.After(start) || end.Sub(start) > maxMeetingDuration || !start.After(now) {
			continue
		}
		slot := domain.TimeSlot{Start: start.In(loc), End: end.In(loc)}
		if slices.ContainsFunc(seen, func(s domain.TimeSlot) bool { return s.Start.Equal(slot.Start) && s.End.Equal(slot.End) }) {
			continue
		}
		seen = append(seen, slot)
		out = append(out, slot)
	}
	return out
}

// formatOffset renders a UTC offset in seconds as "+08:00".
func formatOffset(seconds int) string {
	sign := '+'
	if seconds < 0 {
		sign, seconds = '-', -seconds
	}
	return fmt.Sprintf("%c%02d:%02d", sign, seconds/3600, seconds%3600/60)
}

// exampleTimestamp is an RFC 3339 example in loc for error messages.
func exampleTimestamp(loc *time.Location) string {
	return time.Date(2026, 12, 16, 14, 0, 0, 0, loc).Format(time.RFC3339)
}

// normalizeSections trims text, drops empty items and sections, and caps the
// size of the result.
func normalizeSections(in []domain.CardSection) []domain.CardSection {
	var out []domain.CardSection
	for _, s := range in {
		if len(out) == maxSections {
			break
		}
		var items []string
		for _, it := range s.Items {
			if it = strings.TrimSpace(it); it != "" {
				items = append(items, it)
				if len(items) == maxSectionItems {
					break
				}
			}
		}
		if len(items) == 0 {
			continue
		}
		out = append(out, domain.CardSection{Title: strings.TrimSpace(s.Title), Items: items})
	}
	return out
}
