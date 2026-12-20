package restorer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// winNamesRepo saves a Linux backup with names Windows cannot hold (#180):
//
//	var/lib/dpkg/info/libtheoraenc1:amd64.shlibs
//	var/lib/dpkg/info/ok.list
//	var/odd:dir/inner.txt
//	var/nul.txt, var/end., var/CON
func winNamesRepo(t *testing.T) (*repo.Repository, *repo.Snapshot) {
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
	dir := func(name string, nodes ...repo.Node) repo.Node {
		id, err := r.SaveTree(ctx, &repo.Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &id}
	}
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{
		dir("var",
			file("CON", "con"),
			file("end.", "end"),
			dir("lib", dir("dpkg", dir("info",
				file("libtheoraenc1:amd64.shlibs", "libtheoraenc 1 libtheoraenc1"),
				file("ok.list", "/usr/lib/ok")))),
			file("nul.txt", "nul"),
			dir("odd:dir", file("inner.txt", "inner"))),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return r, &repo.Snapshot{Tree: root}
}

// A real restore on Windows names each name Windows does not allow and
// skips it; the other files are restored (#180).
func TestWindowsNamesRealRestore(t *testing.T) {
	defer restorer.SetCheckWinNames(true)()
	r, sn := winNamesRepo(t)
	tests := []struct {
		name    string
		include []string
		bad     []string // names reported
		files   uint64
	}{
		{"whole backup", nil, []string{`"CON"`, `"end."`, `"libtheoraenc1:amd64.shlibs"`, `"nul.txt"`, `"odd:dir"`}, 1},
		{"one bad file", []string{"var/lib/dpkg/info/libtheoraenc1:amd64.shlibs"}, []string{`"libtheoraenc1:amd64.shlibs"`}, 0},
		{"folder next to a bad file", []string{"var/lib/dpkg/info/ok.list"}, nil, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := t.TempDir()
			st, err := restorer.Run(context.Background(), r, sn, restorer.Options{Target: target, Include: tt.include})
			if st == nil {
				t.Fatalf("no stats: %v", err)
			}
			if tt.files == 0 && err == nil {
				t.Fatal("restore of only a bad name succeeded")
			}
			if tt.files > 0 && err != nil {
				t.Fatal(err)
			}
			if st.Files != tt.files {
				t.Errorf("restored %d files, want %d (errors %q)", st.Files, tt.files, st.Errors)
			}
			if len(st.Errors) != len(tt.bad) {
				t.Fatalf("errors %q, want one for each of %q", st.Errors, tt.bad)
			}
			for i, e := range st.Errors {
				if !strings.Contains(e, "name not allowed on Windows: "+tt.bad[i]) || strings.Contains(e, "escapes") {
					t.Errorf("error %q, want the name %s not allowed on Windows", e, tt.bad[i])
				}
			}
			if tt.files > 0 {
				b, err := os.ReadFile(filepath.Join(target, "var", "lib", "dpkg", "info", "ok.list"))
				if err != nil || string(b) != "/usr/lib/ok" {
					t.Errorf("ok.list = %q, %v", b, err)
				}
			}
		})
	}
}

// A restore test of a Linux backup on Windows writes the names Windows
// cannot hold under safe names and verifies their content (#180).
func TestWindowsNamesRestoreTest(t *testing.T) {
	defer restorer.SetCheckWinNames(true)()
	r, sn := winNamesRepo(t)
	st, err := restorer.SampleVerify(context.Background(), r, sn, restorer.SampleOptions{Files: 20, MaxBytes: 1 << 20, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) > 0 || st.Files != 6 || st.Candidates != 6 {
		t.Fatalf("restore test verified %d of %d files, errors %q", st.Files, st.Candidates, st.Errors)
	}
}

// The check is for names of Linux and macOS backups: a backup of a Windows
// computer (Windows source paths, or a shadow copy) restores its names as
// before, an NTFS name that ends in a dot included.
func TestWindowsNamesOfWindowsBackup(t *testing.T) {
	defer restorer.SetCheckWinNames(true)()
	r, sn := winNamesRepo(t)
	for _, win := range []repo.Snapshot{
		{Tree: sn.Tree, Paths: []string{`C:\Users`}},
		{Tree: sn.Tree, Paths: []string{`\\nas\share`}},
		{Tree: sn.Tree, Paths: []string{`d:\data`}},
		{Tree: sn.Tree, VSSVolumes: []string{`C:\`}},
	} {
		target := t.TempDir()
		st, _ := restorer.Run(context.Background(), r, &win, restorer.Options{Target: target, Include: []string{"var/end."}})
		// Written as before (on Windows itself the file system may still
		// refuse a later step on such a name), not skipped by the check.
		if st == nil || st.Files != 1 || strings.Contains(strings.Join(st.Errors, "\n"), "not allowed on Windows") {
			t.Errorf("%q %q: restore of end.: %+v", win.Paths, win.VSSVolumes, st)
		}
	}
	// A Linux backup with its source paths is still checked.
	linux := repo.Snapshot{Tree: sn.Tree, Paths: []string{"/var"}}
	if _, err := restorer.Run(context.Background(), r, &linux, restorer.Options{Target: t.TempDir(), Include: []string{"var/end."}}); err == nil {
		t.Error("end. of a Linux backup restored")
	}
}
