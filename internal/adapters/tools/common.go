package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// dateLayout is the YYYY-MM-DD layout used by every date argument.
const dateLayout = "2006-01-02"

// decodeArgs unmarshals the model-supplied arguments into v. Missing, empty
// or null arguments are treated as an empty object. Unknown fields are
// tolerated. Malformed JSON becomes a ports.ToolArgumentError whose message
// ends with hint, telling the model how to fix the call.
func decodeArgs(tool string, raw json.RawMessage, v any, hint string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	err := json.Unmarshal(trimmed, v)
	if err == nil {
		return nil
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return ports.NewToolArgumentError(tool, "參數 %s 的型別錯誤（應為 %s）。%s", typeErr.Field, jsonKind(typeErr.Type.Kind().String()), hint)
	}
	return ports.NewToolArgumentError(tool, "參數必須是一個 JSON 物件，無法解析：%v。%s", err, hint)
}

// jsonKind maps a Go reflect kind name to the JSON type a model understands.
func jsonKind(kind string) string {
	switch kind {
	case "string":
		return "字串 string"
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		return "整數 integer"
	case "float32", "float64":
		return "數字 number"
	case "bool":
		return "布林值 boolean"
	case "slice", "array":
		return "陣列 array"
	default:
		return "物件 object"
	}
}

// parseDate parses a YYYY-MM-DD date at 00:00 in loc.
func parseDate(s string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation(dateLayout, strings.TrimSpace(s), loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse date %q: %w", s, err)
	}
	return t, nil
}

// startOfDay returns 00:00 of t's calendar day in t's location.
func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// endOfDay returns the last representable instant of the calendar day that
// starts at day (one nanosecond before the next local midnight), which makes
// an inclusive upper bound cover the whole day, also across DST changes.
func endOfDay(day time.Time) time.Time {
	y, m, d := day.Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, day.Location()).Add(-time.Nanosecond)
}

// inLoc converts t to loc, leaving the zero time untouched so that it still
// reads as "unset" after marshalling.
func inLoc(t time.Time, loc *time.Location) time.Time {
	if t.IsZero() {
		return t
	}
	return t.In(loc)
}

// formatDay renders a date for humans, e.g. "12/16（三）".
func formatDay(t time.Time) string {
	return fmt.Sprintf("%d/%d（%s）", int(t.Month()), t.Day(), domain.WeekdayZH(t))
}

// spaced pads s with a space on each side that touches ASCII text, which is
// the Taiwanese convention for mixing Latin text into Chinese sentences
// ("於 2026Q3 的" but "於全部期間的").
func spaced(s string) string {
	if s == "" {
		return s
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	if first < utf8.RuneSelf {
		s = " " + s
	}
	if last < utf8.RuneSelf {
		s += " "
	}
	return s
}

// marshalResult renders a tool result as JSON content.
func marshalResult(tool string, v any) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%s: marshal result: %w", tool, err)
	}
	return b, nil
}

// mustLocation returns loc, or UTC when loc is nil.
func mustLocation(loc *time.Location) *time.Location {
	if loc == nil {
		return time.UTC
	}
	return loc
}

// requireNonNil panics with a descriptive message when a constructor is given
// a nil dependency: that is a wiring bug in the composition root.
func requireNonNil(tool, what string, isNil bool) {
	if isNil {
		panic(fmt.Sprintf("tools: %s requires a non-nil %s", tool, what))
	}
}
