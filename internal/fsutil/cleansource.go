package fsutil

import (
	"strings"
	"unicode"
)

// CleanSource removes what a copied path may carry without being seen at
// the start and the end of a line: a byte order mark (U+FEFF), zero-width
// characters (U+200B..U+200D, U+2060), no-break spaces (U+00A0, U+202F)
// and other spaces. A "{users}/Documents" line copied from a guide or a
// wiki code block reached the agent with a BOM in front and was no longer
// seen as a {users} pattern (#188). Inside a name they stay (X6): zero-width
// joiners belong to names in Persian and Indic scripts and to emoji, and a
// folder, database or VM may really have a no-break space in its name.
func CleanSource(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\uFEFF', '\u200B', '\u200C', '\u200D', '\u2060':
			return true
		}
		return unicode.IsSpace(r) // also U+00A0 and U+202F
	})
}
