package domain

import (
	"slices"
	"strings"
	"unicode"
)

// courtesyWords are thanks, acknowledgements and greetings that, alone or
// combined, make up a message without content. They are kept longest first,
// so 「您好」 and 「好的」 are removed whole before 「好」.
var courtesyWords = longestFirst([]string{
	"麻煩你了", "麻煩您了", "麻煩了", "辛苦你了", "辛苦您了", "辛苦了", "辛苦",
	"謝謝你", "謝謝您", "謝謝", "感謝", "多謝", "謝啦", "謝了", "3q", "thank you", "thanks", "thx",
	"不客氣", "沒問題", "知道了", "了解", "瞭解", "明白", "收到",
	"好的", "好喔", "好哦", "好啊", "好滴", "好", "okay", "ok", "讚", "太好了", "很好",
	"嗯嗯", "嗯", "對", "是的",
	"你好", "您好", "哈囉", "嗨", "hello", "hi", "早安", "午安", "晚安",
	"👍", "🙏",
})

func longestFirst(words []string) []string {
	slices.SortStableFunc(words, func(a, b string) int { return len(b) - len(a) })
	return words
}

// IsCourtesy reports whether text is only thanks, an acknowledgement or a
// greeting, such as 「好的」, 「OK 收到」, 「好，謝謝！」 or 「辛苦了👍」. Such a
// message carries nothing to act on: it is neither an instruction nor
// revision feedback. Text that says anything else (「好，改成週四早上」) is
// not a courtesy, and neither is empty text or punctuation alone.
func IsCourtesy(text string) bool {
	t := strings.ToLower(text)
	found := false
	for _, w := range courtesyWords {
		if strings.Contains(t, w) {
			found = true
			t = strings.ReplaceAll(t, w, " ")
		}
	}
	if !found {
		return false
	}
	t = strings.TrimFunc(t, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.Is(unicode.Variation_Selector, r)
	})
	return t == ""
}
