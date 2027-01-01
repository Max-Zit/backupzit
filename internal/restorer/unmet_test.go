package restorer_test

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// Below a folder that cannot be read nobody knows what is in the backup: only
// the folder is named.
func TestIncludeBelowAnUnreadableFolder(t *testing.T) {
	ctx := context.Background()
	r, sn := caseRepo(t)
	root, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	lost := repo.Hash([]byte("a list that is gone"))
	root.Nodes = append(root.Nodes, repo.Node{Name: "lost", Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &lost})
	root.Sort()
	if sn.Tree, err = r.SaveTree(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: t.TempDir(), Include: []string{"docs/note.txt", "lost/a/b.txt", "lost/c.txt"}})
	if err != nil || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "cannot be read") {
		t.Errorf("%v %q", err, st.Errors)
	}
}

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
