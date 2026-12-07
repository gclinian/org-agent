package line

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const ellipsis = "…"

// truncateRunes shortens s to at most limit runes, ending with an ellipsis
// when anything was cut. Surrounding whitespace is trimmed first.
func truncateRunes(s string, limit int) string {
	s = strings.TrimSpace(s)
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:limit-1])) + ellipsis
}

// textUnits measures s the way LINE's character limits are enforced in the
// worst case: in UTF-16 code units. Every rune counts as at least one unit,
// so a string within a unit limit is also within the same rune limit.
func textUnits(s string) int {
	n := 0
	for _, r := range s {
		n += runeUnits(r)
	}
	return n
}

func runeUnits(r rune) int {
	if n := utf16.RuneLen(r); n > 0 {
		return n
	}
	return 1
}

// truncateUnits shortens s to at most limit UTF-16 units, ending with an
// ellipsis when anything was cut.
func truncateUnits(s string, limit int) string {
	if textUnits(s) <= limit {
		return s
	}
	budget := limit - textUnits(ellipsis)
	var b strings.Builder
	used := 0
	for _, r := range s {
		u := runeUnits(r)
		if used+u > budget {
			break
		}
		b.WriteRune(r)
		used += u
	}
	return strings.TrimRight(b.String(), " \t\n") + ellipsis
}

// splitText breaks s into at most maxParts chunks of at most limit UTF-16
// units each. It prefers to cut at line boundaries and only splits inside a
// line that is itself longer than limit. Text beyond maxParts chunks is
// dropped and the last chunk ends with an ellipsis. Blank chunks are skipped.
func splitText(s string, limit, maxParts int) []string {
	var chunks []string
	var cur strings.Builder
	curUnits := 0
	flush := func() {
		if chunk := strings.TrimRight(cur.String(), "\n"); strings.TrimSpace(chunk) != "" {
			chunks = append(chunks, chunk)
		}
		cur.Reset()
		curUnits = 0
	}
	for _, line := range strings.SplitAfter(s, "\n") {
		n := textUnits(line)
		if curUnits+n <= limit {
			cur.WriteString(line)
			curUnits += n
			continue
		}
		flush()
		for n > limit {
			head, tail := cutUnits(line, limit)
			cur.WriteString(head)
			flush()
			line = tail
			n = textUnits(line)
		}
		cur.WriteString(line)
		curUnits = n
	}
	flush()

	if len(chunks) > maxParts {
		chunks = chunks[:maxParts]
		last := chunks[maxParts-1]
		if room := limit - textUnits(ellipsis); textUnits(last) > room {
			last, _ = cutUnits(last, room)
		}
		chunks[maxParts-1] = strings.TrimRight(last, " \t\n") + ellipsis
	}
	return chunks
}

// cutUnits splits s after at most limit UTF-16 units, on a rune boundary.
// The head always holds at least one rune so callers make progress.
func cutUnits(s string, limit int) (head, tail string) {
	used := 0
	for i, r := range s {
		u := runeUnits(r)
		if used+u > limit && i > 0 {
			return s[:i], s[i:]
		}
		used += u
	}
	return s, ""
}
