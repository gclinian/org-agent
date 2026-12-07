package ports

import (
	"errors"
	"fmt"
	"testing"
)

func TestTagRoundTrip(t *testing.T) {
	prompt := "你是總管。\n" + WrapTag(TagCurrentTime, "2026-12-08T10:00:00+08:00") + "\n" + WrapTag(TagTeamRoster, `[{"id":"emp-xiaoming"}]`)
	if got, ok := ExtractTag(prompt, TagTeamRoster); !ok || got != `[{"id":"emp-xiaoming"}]` {
		t.Fatalf("roster = %q, %v", got, ok)
	}
	if got, ok := ExtractTag(prompt, TagCurrentTime); !ok || got != "2026-12-08T10:00:00+08:00" {
		t.Fatalf("time = %q, %v", got, ok)
	}
	if _, ok := ExtractTag(prompt, TagAssignee); ok {
		t.Fatal("missing tag must not be found")
	}
	if _, ok := ExtractTag("<x>unterminated", "x"); ok {
		t.Fatal("unterminated tag must not be found")
	}
}

func TestToolArgumentError(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", NewToolArgumentError(ToolCRMSearchQuotes, "customer_name is required"))
	if !IsToolArgumentError(err) {
		t.Fatal("wrapped ToolArgumentError not detected")
	}
	if IsToolArgumentError(errors.New("db down")) || IsToolArgumentError(nil) {
		t.Fatal("false positive")
	}
}

func TestSystemClock(t *testing.T) {
	if loc := (SystemClock{}).Now().Location().String(); loc != "UTC" {
		t.Fatalf("default location = %s", loc)
	}
}
