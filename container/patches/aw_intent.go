package wirepod_ttr

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// awContainsPhrase reports whether keyphrase occurs in text as whole words.
// wire-pod's partial intent match used strings.Contains, so "oi" matched inside
// "coimbra" and a long question got a canned hello. Both arguments are expected
// to be lowercased already.
func awContainsPhrase(text, keyphrase string) bool {
	if keyphrase == "" {
		return false
	}
	for off := 0; off <= len(text)-len(keyphrase); {
		i := strings.Index(text[off:], keyphrase)
		if i < 0 {
			return false
		}
		start := off + i
		end := start + len(keyphrase)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (start == 0 || !awWordRune(before)) && (end == len(text) || !awWordRune(after)) {
			return true
		}
		off = start + 1
	}
	return false
}

func awWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '\''
}
