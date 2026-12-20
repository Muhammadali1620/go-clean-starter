package utils

import (
	"regexp"
	"strings"
)

// maxMaskedRunes bounds a masked error text.
const maxMaskedRunes = 200

// The masks of MaskErrorText, in their order.
var (
	maskQuoted  = regexp.MustCompile("'[^']*'|\"[^\"]*\"|`[^`]*`")
	maskPath    = regexp.MustCompile(`(^|[\s:=(])(?:[a-z][a-z0-9+.-]*://|/)\S*`)
	maskEmail   = regexp.MustCompile(`[\p{L}\p{N}._%+-]+@[\p{L}\p{N}-]+(\.[\p{L}\p{N}-]+)+`)
	maskIPv4    = regexp.MustCompile(`\b[0-9]{1,3}(\.[0-9]{1,3}){3}\b`)
	maskPhone   = regexp.MustCompile(`\+?[0-9][0-9\s().-]{5,}[0-9]`)
	maskParens  = regexp.MustCompile(`\([^()]*\)`)
	maskAfterEq = regexp.MustCompile(`=[^\s&,;()]+`)
	maskDigits  = regexp.MustCompile(`[0-9]{4,}`)
	digitsOnly  = regexp.MustCompile(`[0-9]`)
)

const (
	// parenHole stands for a masked parenthesised group while the groups around it are masked.
	parenHole = "\x00"
	// maxMaskInputRunes bounds the text the masks run on (the error text is unbounded).
	maxMaskInputRunes = 2000
	// phoneMinDigits: a run of digits and separators with at least this many digits is a phone number.
	phoneMinDigits = 7
)

// MaskErrorText hides what an error text may carry about a person or a secret: quoted strings, URLs and
// paths (a request path, a query), e-mail addresses (any script), IPv4 addresses, phone numbers (digits
// with spaces, dashes, dots or parentheses, 7 digits or more, with or without "+"), parenthesised groups
// (a PostgreSQL detail "Key (phone)=(...)", nested ones whole), values after "=" (key=value, up to a
// separator) and runs of 4 or more digits; then it cuts the text to 200 runes. A word after a masked
// value (a second name after "name=") is not known to be personal and stays: the masks are a net, the
// first rule is that a 5xx never carries a request's data.
func MaskErrorText(s string) string {
	s = limitRunes(s, maxMaskInputRunes)
	s = maskQuoted.ReplaceAllString(s, "…")
	s = maskPath.ReplaceAllString(s, "${1}…")
	s = maskEmail.ReplaceAllString(s, "…")
	s = maskIPv4.ReplaceAllString(s, "…")
	s = maskPhone.ReplaceAllStringFunc(s, func(m string) string {
		if len(digitsOnly.FindAllString(m, -1)) >= phoneMinDigits {
			return "…"
		}
		return m
	})
	for prev := ""; prev != s; {
		prev = s
		s = maskParens.ReplaceAllString(s, parenHole)
	}
	s = strings.ReplaceAll(s, parenHole, "(…)")
	s = maskAfterEq.ReplaceAllString(s, "=…")
	s = maskDigits.ReplaceAllString(s, "…")
	return limitRunes(s, maxMaskedRunes)
}

// limitRunes cuts s to at most n runes.
func limitRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
