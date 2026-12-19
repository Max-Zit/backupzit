package fsutil

import "strings"

// CleanSource removes what a copied path may carry without being seen: a
// byte order mark (U+FEFF), zero-width characters (U+200B..U+200D, U+2060)
// and no-break spaces (U+00A0, U+202F, turned into normal spaces), then the
// spaces around it. A "{users}/Documents" line copied from a guide or a
// wiki code block reached the agent with a BOM in front and was no longer
// seen as a {users} pattern (#188).
func CleanSource(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\uFEFF', '\u200B', '\u200C', '\u200D', '\u2060':
			return -1
		case '\u00A0', '\u202F':
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}
