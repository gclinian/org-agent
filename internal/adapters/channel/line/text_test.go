package line

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateRunes(t *testing.T) {
	cases := []struct {
		in    string
		limit int
		want  string
	}{
		{"短", 5, "短"},
		{"  前後空白  ", 10, "前後空白"},
		{"一二三四五六", 6, "一二三四五六"},
		{"一二三四五六七", 6, "一二三四五…"},
		{"abc", 0, ""},
	}
	for _, c := range cases {
		if got := truncateRunes(c.in, c.limit); got != c.want {
			t.Errorf("truncateRunes(%q, %d) = %q, want %q", c.in, c.limit, got, c.want)
		}
	}
}

func TestTruncateUnitsCountsSurrogatePairs(t *testing.T) {
	in := strings.Repeat("😀", 10) // 20 UTF-16 units
	got := truncateUnits(in, 9)
	if textUnits(got) > 9 || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("truncateUnits = %q (%d units)", got, textUnits(got))
	}
	if got := truncateUnits("abc", 3); got != "abc" {
		t.Fatalf("no-op truncation changed text: %q", got)
	}
}

func TestSplitText(t *testing.T) {
	t.Run("short text is one chunk", func(t *testing.T) {
		got := splitText("第一行\n第二行", 100, 5)
		if len(got) != 1 || got[0] != "第一行\n第二行" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("prefers line boundaries", func(t *testing.T) {
		got := splitText("aaaa\nbbbb\ncccc", 10, 5)
		want := []string{"aaaa\nbbbb", "cccc"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
	t.Run("hard splits a long line on rune boundaries", func(t *testing.T) {
		got := splitText(strings.Repeat("字", 25), 10, 5)
		if len(got) != 3 || utf8.RuneCountInString(got[0]) != 10 || utf8.RuneCountInString(got[2]) != 5 {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("surrogate pairs are never split", func(t *testing.T) {
		got := splitText(strings.Repeat("😀", 7), 5, 5)
		for _, c := range got {
			if !utf8.ValidString(c) || textUnits(c) > 5 {
				t.Fatalf("bad chunk %q", c)
			}
		}
	})
	t.Run("blank chunks are dropped", func(t *testing.T) {
		if got := splitText("\n\n  \n", 10, 5); len(got) != 0 {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("caps chunk count with ellipsis", func(t *testing.T) {
		got := splitText("aa\nbb\ncc", 3, 2)
		if len(got) != 2 || got[1] != "bb…" {
			t.Fatalf("got %q", got)
		}
		got = splitText(strings.Repeat("字", 30), 10, 2)
		if len(got) != 2 || got[1] != strings.Repeat("字", 9)+"…" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestAudioContentType(t *testing.T) {
	for in, want := range map[string]string{
		"":                         "audio/m4a",
		"application/octet-stream": "audio/m4a",
		"audio/x-m4a":              "audio/x-m4a",
		"audio/mp4; charset=x":     "audio/mp4",
		"garbage;;":                "audio/m4a",
	} {
		if got := audioContentType(in); got != want {
			t.Errorf("audioContentType(%q) = %q, want %q", in, got, want)
		}
	}
}
