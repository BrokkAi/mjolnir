// Port of brokk-sessionwiki 0.34.28 src/util.rs.

package brokksessionwiki

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// NFC is s in Unicode Normalization Form C.
func NFC(s string) string { return norm.NFC.String(s) }

// Truncate is `util::truncate`: the title without control
// characters (newlines and tabs become spaces), trimmed, and cut to max
// characters with a trailing ellipsis.
func Truncate(s string, limit int) string {
	var clean strings.Builder
	for _, c := range s {
		switch {
		case c == '\n' || c == '\t':
			clean.WriteRune(' ')
		case c < 0x20 || c == 0x7f || (0x80 <= c && c <= 0x9f):
		default:
			clean.WriteRune(c)
		}
	}
	trimmed := strings.TrimSpace(clean.String())
	if utf8.RuneCountInString(trimmed) <= limit {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:max(limit-1, 0)]) + "\u2026"
}
