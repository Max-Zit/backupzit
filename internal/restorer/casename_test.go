package restorer_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// caseRepo saves a snapshot as a Linux system backup holds it: names that
// differ only in case (#166):
//
//	usr/bin/Mail -> /etc/alternatives/Mail (symlink)
//	usr/bin/mail -> /etc/alternatives/mail (symlink)
//	usr/bin/maildirmake.dovecot
//	docs/Note.txt, docs/note.txt
//	share/terminfo/X/xterm, share/terminfo/x/xterm
func caseRepo(t *testing.T) (*repo.Repository, *repo.Snapshot) {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	file := func(name, data string) repo.Node {
		id, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o644, Size: uint64(len(data)), Content: []repo.ID{id}}
	}
	link := func(name, target string) repo.Node {
		return repo.Node{Name: name, Type: repo.NodeSymlink, Mode: 0o777 | uint32(os.ModeSymlink), LinkTarget: target}
	}
	dir := func(name string, nodes ...repo.Node) repo.Node {
		id, err := r.SaveTree(ctx, &repo.Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &id}
	}
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{
		dir("docs", file("Note.txt", "upper"), file("note.txt", "lower")),
		dir("share", dir("terminfo",
			dir("X", file("xterm", "X-xterm")),
			dir("x", file("xterm", "x-xterm")))),
		dir("usr", dir("bin",
			link("Mail", "/etc/alternatives/Mail"),
			file("maildirmake.dovecot", "dovecot"),
			link("mail", "/etc/alternatives/mail"))),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return r, &repo.Snapshot{Tree: root}
}

// Names that differ only in case collide only when both are restored
// (#166): a restore of other entries of their folder succeeds; a restore
// of both still reports the second on case-insensitive file systems.
func TestCaseTwinsOnlyCollideWhenRestored(t *testing.T) {
	foldFS := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	collide := 0
	if foldFS {
		collide = 1
	}
	tests := []struct {
		name     string
		include  []string
		windows  bool   // only on Windows (include paths fold there)
		errors   int    // duplicate names reported
		file     string // restored file ...
		content  string // ... with this content
		restored uint64 // files restored
	}{
		{name: "unrelated file next to Mail and mail", include: []string{"usr/bin/maildirmake.dovecot"},
			file: "usr/bin/maildirmake.dovecot", content: "dovecot", restored: 1},
		{name: "one of two twins", include: []string{"docs/note.txt"},
			file: "docs/note.txt", content: "lower", restored: 1},
		{name: "the other twin", include: []string{"docs/Note.txt"},
			file: "docs/Note.txt", content: "upper", restored: 1},
		{name: "file in one of two twin folders", include: []string{"share/terminfo/x/xterm"},
			file: "share/terminfo/x/xterm", content: "x-xterm", restored: 1},
		{name: "both twins", include: []string{"docs/Note.txt", "docs/note.txt"},
			errors: collide, restored: 2 - uint64(collide)},
		{name: "folder of both twins", include: []string{"docs"},
			errors: collide, restored: 2 - uint64(collide)},
		{name: "folded include path", include: []string{"USR/BIN/MAILDIRMAKE.DOVECOT"}, windows: true,
			file: "usr/bin/maildirmake.dovecot", content: "dovecot", restored: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.windows && runtime.GOOS != "windows" {
				t.Skip("include paths match case-insensitively only on Windows")
			}
			r, sn := caseRepo(t)
			target := t.TempDir()
			st, err := restorer.Run(context.Background(), r, sn, restorer.Options{Target: target, Include: tc.include, Verify: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Errors) != tc.errors {
				t.Fatalf("errors = %q, want %d", st.Errors, tc.errors)
			}
			for _, e := range st.Errors {
				if !strings.Contains(e, "duplicate name in snapshot") {
					t.Errorf("unexpected error %q", e)
				}
			}
			if st.Files != tc.restored || st.FilesVerified != tc.restored {
				t.Errorf("restored %d, verified %d files, want %d", st.Files, st.FilesVerified, tc.restored)
			}
			if tc.file != "" {
				b, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(tc.file)))
				if err != nil || string(b) != tc.content {
					t.Errorf("%s = %q, %v; want %q", tc.file, b, err, tc.content)
				}
			}
		})
	}
}

// A restore test of a Linux backup with Mail and mail next to the file it
// picked does not fail because of them (#166).
func TestSampleVerifyIgnoresUnpickedCaseTwins(t *testing.T) {
	r, sn := caseRepo(t)
	// Only the folder with Mail, mail and one file.
	root, err := r.LoadTree(context.Background(), sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	var usr repo.Node
	for _, n := range root.Nodes {
		if n.Name == "usr" {
			usr = n
		}
	}
	id, err := r.SaveTree(context.Background(), &repo.Tree{Nodes: []repo.Node{usr}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, err := restorer.SampleVerify(context.Background(), r, &repo.Snapshot{Tree: id}, restorer.SampleOptions{Files: 10, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) != 0 || st.Files != 1 {
		t.Fatalf("restore test: %d files, errors %q; want 1 file, no errors", st.Files, st.Errors)
	}
}
