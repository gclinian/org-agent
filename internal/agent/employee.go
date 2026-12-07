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
		"redraft", redraft, "tools", len(specs), "max_steps", e.maxSteps)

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
// It reports whether the run is a redraft.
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
	out := make([]domain.ChatMessage, 0, len(stored)+2)
	out = append(out, system)
	out = append(out, stored...)
	return append(out, domain.ChatMessage{
		Role:    domain.ChatRoleUser,
		Content: feedbackMessage(fb, in.Assignee.Name),
	}), true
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
			d, problem := buildDraft(call.Arguments, run.in.Assignee, run.loc)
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

// buildDraft decodes and validates submit_draft arguments. A non-empty
// problem is a zh-TW explanation for the model.
func buildDraft(raw string, assignee domain.Employee, loc *time.Location) (*domain.Draft, string) {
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
		m, problem := meetingProposal(*args.Meeting, assignee, loc)
		if problem != "" {
			return nil, problem
		}
		d.Meeting = m
		d.PlannedActions = []domain.PlannedAction{{
			Tool:        ports.ToolCalendarCreateMeeting,
			Arguments:   json.RawMessage(mustJSON(m)),
			Description: fmt.Sprintf("建立會議「%s」%s", m.Title, domain.FormatTimeRange(m.Start, m.End)),
		}}
	}
	return d, ""
}

// meetingProposal validates a proposed meeting and converts it to loc.
func meetingProposal(a ports.MeetingArgs, assignee domain.Employee, loc *time.Location) (*domain.MeetingProposal, string) {
	title := strings.TrimSpace(a.Title)
	if title == "" {
		return nil, "meeting.title 為必填，請補上會議名稱後重新提交。"
	}
	start, err := time.Parse(time.RFC3339, strings.TrimSpace(a.Start))
	if err != nil {
		return nil, fmt.Sprintf("meeting.start「%s」不是帶時區位移的 RFC 3339 時間（例如 2026-12-16T14:00:00+08:00），請修正後重新提交。", a.Start)
	}
	end, err := time.Parse(time.RFC3339, strings.TrimSpace(a.End))
	if err != nil {
		return nil, fmt.Sprintf("meeting.end「%s」不是帶時區位移的 RFC 3339 時間（例如 2026-12-16T15:00:00+08:00），請修正後重新提交。", a.End)
	}
	if !end.After(start) {
		return nil, "meeting.end 必須晚於 meeting.start，請修正後重新提交。"
	}
	if end.Sub(start) > maxMeetingDuration {
		return nil, "會議長度不可超過 8 小時，請修正 meeting.start／meeting.end 後重新提交。"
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
