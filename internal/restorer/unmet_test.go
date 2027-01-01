package restorer_test

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/restorer"
)

// A path that is not in the backup is an error of the restore, also beside
// others that are there; one below another chosen one is not missing.
func TestIncludeThatMatchesNothing(t *testing.T) {
	for _, c := range []struct {
		include []string
		comps   [][]string
		missing string // the path named, "" for none
		windows bool
	}{
		{include: []string{"docs/note.txt", "docs/typo.txt"}, missing: "docs/typo.txt"},
		{include: []string{"/docs/note.txt", "/nothing/at/all"}, missing: "/nothing/at/all"},
		{include: []string{"docs/note.txt", "usr/bin/mail/x"}, missing: "usr/bin/mail/x"},
		{include: []string{"docs/note.txt"}, comps: [][]string{{"docs", "gone"}}, missing: "docs/gone"},
		{include: []string{"share", "share/terminfo/x", "share/terminfo/x/xterm", "share"}},
		{include: []string{"DOCS/NOTE.TXT"}, windows: true},
	} {
		if c.windows && runtime.GOOS != "windows" {
			continue
		}
		r, sn := caseRepo(t)
		st, err := restorer.Run(context.Background(), r, sn, restorer.Options{Target: t.TempDir(), Include: c.include, IncludeComps: c.comps, CheckSpace: true})
		if err != nil {
			t.Errorf("%v: %v", c.include, err)
			continue
		}
		var got []string
		for _, e := range st.Errors {
			if strings.Contains(e, "not in the backup") {
				got = append(got, e)
			}
		}
		if c.missing == "" && len(got) > 0 || c.missing != "" && (len(got) != 1 || !strings.HasPrefix(got[0], c.missing+": ")) {
			t.Errorf("%v: %q, want %q", c.include, got, c.missing)
		}
	}
}
