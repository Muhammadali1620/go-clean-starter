package testutil

import "strings"

// LogHasToken reports whether tok appears in s as a whole token: not preceded or followed by a
// letter or a digit. A short all-digit secret (an SMS code, a move code) checked with a plain
// substring test against a log shared by parallel tests matches by chance inside a random UUID, a
// hex id or a longer number; as a token it still matches `code=482913`, `"482913"`
// and a line ending in it.
func LogHasToken(s, tok string) bool {
	if tok == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(s[from:], tok)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(tok)
		if (start == 0 || !isTokenByte(s[start-1])) && (end == len(s) || !isTokenByte(s[end])) {
			return true
		}
		from = start + 1
	}
}

func isTokenByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
