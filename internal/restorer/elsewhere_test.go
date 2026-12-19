package restorer_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// 0.78 review S4: restored into a folder or on another computer
// (Elsewhere), a program loses its setuid and setgid bits and device nodes
// are left out and counted, and so are the programs that lost their bits
// (X4); without it (in place on the backed-up computer) the program keeps
// its bits.
func TestRestoreElsewhere(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("#!/bin/sh\n")
	blob, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
	if err != nil {
		t.Fatal(err)
	}
	me := &repo.UnixMeta{UID: uint32(max(os.Geteuid(), 0)), GID: uint32(max(os.Getegid(), 0))} // #nosec G115 -- test ids
	inner, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{
		{Name: "sda", Type: repo.NodeDev, Mode: uint32(0o660 | fs.ModeDevice), Unix: &repo.UnixMeta{Rdev: 8 << 8}},
		{Name: "su", Type: repo.NodeFile, Mode: uint32(fs.FileMode(0o755) | fs.ModeSetuid | fs.ModeSetgid), Size: uint64(len(data)), Content: []repo.ID{blob}, Unix: me},
		{Name: "tty", Type: repo.NodeDev, Mode: uint32(0o620 | fs.ModeDevice | fs.ModeCharDevice), Unix: &repo.UnixMeta{Rdev: 4 << 8, Char: true}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{
		{Name: "bin", Type: repo.NodeDir, Mode: uint32(0o755 | fs.ModeDir), Subtree: &inner, Unix: me},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &repo.Snapshot{Tree: root}
	modeOf := func(p string) fs.FileMode {
		t.Helper()
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid)
	}

	target := t.TempDir()
	st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: target, Elsewhere: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.DevicesSkipped != 2 || st.PrivilegesRemoved != 1 || len(st.Errors) != 0 || st.Files != 1 {
		t.Errorf("stats: %+v", st)
	}
	for _, name := range []string{"sda", "tty"} {
		if _, err := os.Lstat(filepath.Join(target, "bin", name)); err == nil {
			t.Errorf("device node %s was restored", name)
		}
	}
	if got, err := os.ReadFile(filepath.Join(target, "bin", "su")); err != nil || string(got) != string(data) {
		t.Fatalf("su: %q %v", got, err)
	}
	if runtime.GOOS == "windows" {
		return // no Unix modes
	}
	if got := modeOf(filepath.Join(target, "bin", "su")); got != 0o755 {
		t.Errorf("elsewhere: su mode %v, want -rwxr-xr-x", got)
	}

	// Without Elsewhere the program keeps its bits.
	target = t.TempDir()
	st, err = restorer.Run(ctx, r, sn, restorer.Options{Target: target, Include: []string{"bin/su"}})
	if err != nil || len(st.Errors) != 0 || st.DevicesSkipped != 0 || st.PrivilegesRemoved != 0 {
		t.Fatalf("in place: %+v %v", st, err)
	}
	if got := modeOf(filepath.Join(target, "bin", "su")); got != 0o755|fs.ModeSetuid|fs.ModeSetgid {
		t.Errorf("in place: su mode %v, want setuid and setgid kept", got)
	}
}
