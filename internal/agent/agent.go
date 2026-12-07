// Package agent implements the two LLM agents of the core: the
// boss-facing SupervisorAgent, which turns chat messages into task
// dispatches, and the EmployeeAgent, which runs a read-only tool-calling
// loop and produces a Draft for human approval.
//
// Dependency rule: this package may import the standard library,
// internal/domain and internal/ports only.
package agent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// resolveLocation returns loc, or the location of now when loc is nil, so a
// missing configuration still renders times in the organisation's zone
// (SupervisorInput.Now and DraftInput.Now are documented to carry it).
func resolveLocation(loc *time.Location, now time.Time) *time.Location {
	if loc != nil {
		return loc
	}
	return now.Location()
}

func loggerOrDefault(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}

// dateLine renders now as a zh-TW sentence naming the date, the weekday and
// the Monday-to-Sunday boundaries of this week and next week, which is what
// models need to resolve "下週三" reliably.
func dateLine(now time.Time) string {
	sinceMonday := (int(now.Weekday()) + 6) % 7
	y, m, d := now.Date()
	monday := time.Date(y, m, d-sinceMonday, 0, 0, 0, 0, now.Location())
	sunday := monday.AddDate(0, 0, 6)
	nextMonday := monday.AddDate(0, 0, 7)
	nextSunday := monday.AddDate(0, 0, 13)
	return fmt.Sprintf("今天是 %d 年 %d 月 %d 日（星期%s）。本週為 %s 至 %s，下週為 %s 至 %s。",
		y, int(m), d, domain.WeekdayZH(now),
		shortDate(monday), shortDate(sunday), shortDate(nextMonday), shortDate(nextSunday))
}

func shortDate(t time.Time) string {
	return fmt.Sprintf("%d/%d（%s）", int(t.Month()), t.Day(), domain.WeekdayZH(t))
}

// rosterEntry presents an employee to a model.
func rosterEntry(e domain.Employee) ports.RosterEntry {
	return ports.RosterEntry{
		ID:         e.ID,
		Name:       e.Name,
		Aliases:    e.Aliases,
		Title:      e.Title,
		Department: e.Department,
	}
}

// personLabel renders "王小明（業務專員）", or just the name without a title.
func personLabel(e domain.Employee) string {
	name := strings.TrimSpace(e.Name)
	if name == "" {
		name = e.ID
	}
	if t := strings.TrimSpace(e.Title); t != "" {
		return name + "（" + t + "）"
	}
	return name
}

// mustJSON marshals values whose types cannot fail to encode (plain structs,
// strings and slices of them). A failure is a programming error.
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("agent: marshal %T: %v", v, err))
	}
	return string(b)
}

// errorContent is the tool-message body that reports a problem back to the
// model so it can correct itself.
func errorContent(msg string) string {
	return mustJSON(map[string]string{"error": msg})
}

// truncateRunes trims s and shortens it to at most n runes, marking a cut
// with an ellipsis.
func truncateRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n])) + "…"
}
