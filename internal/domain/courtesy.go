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
	"謝謝你", "謝謝您", "謝謝", "感謝你", "感謝您", "感謝", "感恩", "多謝", "謝啦", "謝了", "謝囉",
	"3q", "thank you", "thanks", "thx",
	"不客氣", "沒問題", "沒事", "我知道了", "知道了", "知道", "了解", "瞭解", "明白", "懂了", "已收到", "收到", "可以",
	"got it", "noted",
	"好的", "好喔", "好哦", "好啊", "好滴", "好", "okay", "ok", "讚", "太好了", "很好",
	"嗯嗯", "嗯", "對", "是的",
	"你好", "您好", "哈囉", "嗨", "hello", "hi", "早安", "午安", "晚安",
	"👍", "🙏", "👌", "🙆",
})

// These may stand next to a courtesy word without adding content:
// sentence-final particles (「收到了」, 「好啦」, 「OK 喔」, 「好的呢」) and
// forms of address (「謝謝老闆」, 「辛苦大家了」). Alone they are not a
// courtesy.
const courtesyParticles = "了啦喔哦啊呀囉唷喲呦耶嘿吧嘛欸捏呢噠的"

var courtesyAddress = []string{"老闆", "經理", "主管", "大家", "各位"}

func longestFirst(words []string) []string {
	slices.SortStableFunc(words, func(a, b string) int { return len(b) - len(a) })
	return words
}

// IsCourtesy reports whether text is only thanks, an acknowledgement or a
// greeting, such as 「好的」, 「OK 收到」, 「收到了」, 「好，謝謝！」 or
// 「辛苦了👍」. Such a message carries nothing to act on: it is neither an
// instruction nor revision feedback. Text that says anything else (「好，改成
// 週四早上」) is not a courtesy, and neither is empty text, punctuation or a
// particle alone. Full-width letters (「ＯＫ」) count as their ASCII forms.
func IsCourtesy(text string) bool {
	t := strings.ToLower(strings.Map(halfWidth, text))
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
	for _, w := range courtesyAddress {
		t = strings.ReplaceAll(t, w, " ")
	}
	t = strings.TrimFunc(t, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) ||
			unicode.Is(unicode.Variation_Selector, r) || strings.ContainsRune(courtesyParticles, r)
	})
	return t == ""
}

// halfWidth maps a full-width ASCII character (U+FF01 to U+FF5E) and the
// ideographic space to its ASCII form.
func halfWidth(r rune) rune {
	switch {
	case r >= 0xFF01 && r <= 0xFF5E:
		return r - 0xFEE0
	case r == 0x3000:
		return ' '
	}
	return r
}
