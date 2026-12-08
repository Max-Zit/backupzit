package main

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// repoFiles returns the files below the repository folder (locks left
// out) with their contents.
func repoFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "locks/") {
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// #151: a file backup cut off before its snapshot. Its finished folders are
// shown, restored byte for byte with their times without writing to the
// repository, and kept as a snapshot that the ordinary restore and check
// handle; the finished snapshot stays as it was.
func TestRecoverInterruptedBackup(t *testing.T) {
	ctx := context.Background()
	old := cliLockWait
	cliLockWait = 0
	t.Cleanup(func() { cliLockWait = old })
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	repoArgs := []string{"--repo", repoDir, "--password", "pw"}
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	// A finished backup, made by the ordinary command.
	src := filepath.Join(tmp, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "old.txt"), []byte("finished backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdout(t, func() error { return cmdBackup(ctx, append(append([]string(nil), repoArgs...), src)) }); err != nil {
		t.Fatal(err)
	}
	snapsBefore := repoFiles(t, filepath.Join(repoDir, "snapshots"))

	// The interrupted one, written with the repository's own calls.
	be, err = backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err = repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)
	content := map[string][]byte{
		"a.txt": []byte("alpha file"),
		"b.bin": append(randomBytes(1, 70_000), randomBytes(2, 50_000)...),
		"c.txt": []byte("in the subfolder"),
		"g.txt": randomBytes(3, 9999),
	}
	save := func(b []byte) repo.ID {
		id, _, err := r.SaveBlob(ctx, repo.DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	file := func(name string, ids ...repo.ID) repo.Node {
		return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o644, ModTime: mt, Size: uint64(len(content[name])), Content: ids}
	}
	tree := func(nodes ...repo.Node) repo.ID {
		tr := &repo.Tree{Nodes: nodes}
		tr.Sort()
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	sub := tree(file("c.txt", save(content["c.txt"])))
	broken := file("broken.bin", repo.Hash([]byte("never arrived")))
	broken.Size = 13
	t1 := tree(file("a.txt", save(content["a.txt"])), file("b.bin", save(content["b.bin"][:70_000]), save(content["b.bin"][70_000:])), broken,
		repo.Node{Name: "sub", Type: repo.NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: mt, Subtree: &sub})
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	indexBefore := repoFiles(t, filepath.Join(repoDir, "index"))
	t2 := tree(file("g.txt", save(content["g.txt"])))
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	// The last index file was never written.
	for n := range repoFiles(t, filepath.Join(repoDir, "index")) {
		if _, ok := indexBefore[n]; !ok {
			if err := os.Remove(filepath.Join(repoDir, "index", filepath.FromSlash(n))); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := repoFiles(t, repoDir)
	unchanged := func(what string) {
		t.Helper()
		after := repoFiles(t, repoDir)
		if len(after) != len(before) {
			t.Errorf("%s: %d repository files, was %d", what, len(after), len(before))
		}
		for n, b := range before {
			if !bytes.Equal(after[n], b) {
				t.Errorf("%s changed %s", what, n)
			}
		}
	}
	n1, n2 := "recovered-"+t1.Short(), "recovered-"+t2.Short()

	out, err := captureStdout(t, func() error { return cmdRecover(ctx, repoArgs) })
	if err != nil {
		t.Fatal(out, err)
	}
	for _, want := range []string{"2 finished folders", n1 + "  1 folders, 3 files", "1 incomplete files left out", "incomplete: broken.bin", n2 + "  0 folders, 1 files", "1 packs no index names"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out)
		}
	}
	t.Log(out)
	unchanged("the dry run")

	check := func(dir string) {
		t.Helper()
		for rel, want := range map[string]string{n1 + "/a.txt": "a.txt", n1 + "/b.bin": "b.bin", n1 + "/sub/c.txt": "c.txt", n2 + "/g.txt": "g.txt"} {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			b, err := os.ReadFile(p)
			if err != nil || !bytes.Equal(b, content[want]) {
				t.Errorf("%s: %d bytes, %v", rel, len(b), err)
				continue
			}
			if st, err := os.Stat(p); err != nil || !st.ModTime().Equal(mt) {
				t.Errorf("%s: time %v, want %v (%v)", rel, st.ModTime(), mt, err)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, n1, "broken.bin")); !os.IsNotExist(err) {
			t.Errorf("the incomplete file was restored: %v", err)
		}
		if m, _ := filepath.Glob(filepath.Join(dir, n1, "*.bzpart")); len(m) != 0 {
			t.Errorf("left-overs %v", m)
		}
	}
	target := filepath.Join(tmp, "restored")
	out, err = captureStdout(t, func() error {
		return cmdRecover(ctx, append(append([]string(nil), repoArgs...), "--restore", target))
	})
	if err != nil {
		t.Fatal(out, err)
	}
	check(target)
	unchanged("the restore")

	out, err = captureStdout(t, func() error {
		return cmdRecover(ctx, append(append([]string(nil), repoArgs...), "--save", "--host", "laptop", "--path", "/home/c"))
	})
	if err != nil || !strings.Contains(out, "saved snapshot") {
		t.Fatal(out, err)
	}
	after := repoFiles(t, repoDir)
	for n, b := range before {
		if !bytes.Equal(after[n], b) {
			t.Errorf("the save changed or removed %s", n)
		}
	}
	for n, b := range snapsBefore {
		if !bytes.Equal(after["snapshots/"+n], b) {
			t.Errorf("the finished snapshot %s changed", n)
		}
	}
	if n := len(repoFiles(t, filepath.Join(repoDir, "snapshots"))); n != 2 {
		t.Errorf("%d snapshots, want 2", n)
	}

	// The saved snapshot is an ordinary one now.
	target2 := filepath.Join(tmp, "restored2")
	out, err = captureStdout(t, func() error {
		return cmdRestore(ctx, append(append([]string(nil), repoArgs...), "--target", target2, "latest"))
	})
	if err != nil {
		t.Fatal(out, err)
	}
	check(target2)
	out, err = captureStdout(t, func() error { return cmdCheck(ctx, append(append([]string(nil), repoArgs...), "--read-data")) })
	if err != nil || !strings.Contains(out, "no errors found") {
		t.Errorf("check after the save: %v\n%s", err, out)
	}
	// Nothing is offered again.
	if out, err := captureStdout(t, func() error { return cmdRecover(ctx, repoArgs) }); err == nil || !strings.Contains(out, "0 finished folders") {
		t.Errorf("second recovery: %v\n%s", err, out)
	}
}
