package fsutil

import (
	"slices"
	"testing"
)

func TestCleanSource(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"/srv/data", "/srv/data"},
		{"  /srv/data \t", "/srv/data"},
		{"\uFEFF{users}/Documents", "{users}/Documents"},
		{"\u00a0{users}/Documents", "{users}/Documents"},
		{"\u200b{users}/Documents\u2060", "{users}/Documents"},
		{"C:\\My\u00a0Files", "C:\\My\u00a0Files"}, // inside a name it stays (X6)
		{"/data/a\u202fb\u200c\u200d", "/data/a\u202fb"},
		{"/data/\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", "/data/\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645"}, // a Persian name with a ZWNJ
		{"/photos/\U0001F468\u200d\U0001F469", "/photos/\U0001F468\u200d\U0001F469"},                                         // an emoji with a ZWJ
		{"\uFEFF", ""},
	} {
		if got := CleanSource(c.in); got != c.want {
			t.Errorf("CleanSource(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// #188: a {users} line with a BOM or a no-break space in front, copied from
// a code block, expands once cleaned.
func TestCleanSourceExpands(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "ana/x", "marko/x")
	setProfiles(t, "darwin", root)
	for _, src := range []string{"\uFEFF{users}/x", "\u00a0{users}/x"} {
		got, unmatched := ExpandSources([]string{CleanSource(src)})
		if r := rel(t, root, got); !slices.Equal(r, []string{"ana/x", "marko/x"}) || len(unmatched) > 0 {
			t.Errorf("%q: paths %v, unmatched %v", src, r, unmatched)
		}
	}
}
