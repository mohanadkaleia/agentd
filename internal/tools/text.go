package tools

import (
	"strings"
	"unicode"
)

// LineBreaker reports whether a rune is a control character, a Unicode line or paragraph
// separator, or a bidi embedding, override or isolate, which can reorder how the rest of its
// line reads. Zero-width joiners are not: Arabic, Persian and emoji use them.
func LineBreaker(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}

// Hidden reports whether a rune can change what a model reads without showing on a card or a terminal.
func Hidden(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return LineBreaker(r) || unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) ||
		r >= 0xE0000 && r <= 0xE0FFF
}

// BreaksLine reports whether a string holds a rune LineBreaker matches.
func BreaksLine(s string) bool {
	return strings.ContainsFunc(s, LineBreaker)
}

// Flat keeps text on its line where code prints it: every rune LineBreaker matches becomes a
// space, and runs of spaces become one. Text stored before agentd refused line breaks in
// names and titles, or written where it still may hold them, is printed through it.
func Flat(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if LineBreaker(r) {
			return ' '
		}
		return r
	}, s)), " ")
}
