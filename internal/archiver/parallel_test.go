package archiver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// parallelTree makes a source with many small files in nested folders,
// several large files, empty files and files of the same content, so that
// readers interleave, dedup across files and finish out of order.
func parallelTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	rng := rand.New(rand.NewPCG(7, 9))
	write := func(rel string, n int) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for d := range 6 {
		for f := range 40 {
			write(fmt.Sprintf("small/d%d/sub%d/f%02d.bin", d, f%3, f), rng.IntN(48<<10))
		}
	}
	for i, n := range []int{20 << 20, 13 << 20, 9<<20 + 777, 1 << 20, 3 << 20} {
		write(fmt.Sprintf("big/b%d.bin", i), n)
	}
	write("empty/a", 0)
	write("empty/b", 0)
	// The same content twice: the second file's chunks deduplicate against
	// the first, also when both are read at the same time.
	if b, err := os.ReadFile(filepath.Join(dir, "big", "b2.bin")); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "big", "copy-of-b2.bin"), b, 0o600)
	}
	return dir
}

// 0.67 (#88): a backup that reads several files at once makes the same
// snapshot as one that reads them one after another: the same tree (so the
// same content and order of every file), the same counts, and a restore
// with verify gives back every byte.
func TestParallelReadsMakeTheSameSnapshot(t *testing.T) {
	src := parallelTree(t)
	r := testRepo(t)
	ctx := context.Background()
	seq, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", NoParent: true, FileReaders: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{2, 4, 8} {
		par, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", NoParent: true, FileReaders: n})
		if err != nil {
			t.Fatal(err)
		}
		if a, b := sourceTree(t, r, seq, src), sourceTree(t, r, par, src); a != b {
			t.Fatalf("%d readers: tree %s, one reader %s; first difference: %s", n, b.Short(), a.Short(), treeDiff(t, r, a, b, src))
		}
		a, b := seq.Stats, par.Stats
		if a.Files != b.Files || a.Dirs != b.Dirs || a.Bytes != b.Bytes || a.BytesRead != b.BytesRead || a.FilesNew != b.FilesNew || len(b.Errors) != 0 {
			t.Fatalf("%d readers: stats %+v, one reader %+v", n, b, a)
		}
	}
	par, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", NoParent: true, FileReaders: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := checker.Run(ctx, r, checker.Options{ReadData: true}); err != nil || len(res.Errors) != 0 {
		t.Fatalf("repository check after parallel backups: %v %v", err, res)
	}
	dst := t.TempDir()
	st, err := restorer.Run(ctx, r, par, restorer.Options{Target: dst, Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) != 0 {
		t.Fatalf("restore errors: %v", st.Errors)
	}
	compareTrees(t, src, dst)
	// An incremental backup with several readers skips every unchanged file.
	inc, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", Parent: par, FileReaders: 4})
	if err != nil {
		t.Fatal(err)
	}
	inc1, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", Parent: par, FileReaders: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("incremental trees: 4 readers %s, 1 reader %s, full %s", inc.Tree.Short(), inc1.Tree.Short(), seq.Tree.Short())
	if sourceTree(t, r, inc, src) != sourceTree(t, r, seq, src) || sourceTree(t, r, inc1, src) != sourceTree(t, r, seq, src) || inc.Stats.FilesSkipped != inc.Stats.Files || inc.Stats.BytesRead != 0 {
		t.Fatalf("incremental: tree %s (want %s), skipped %d of %d, read %d", inc.Tree.Short(), seq.Tree.Short(), inc.Stats.FilesSkipped, inc.Stats.Files, inc.Stats.BytesRead)
	}
}

// compareTrees checks that every file below src was restored below dst
// (which holds the snapshot's full path layout) with the same content.
func compareTrees(t *testing.T, src, dst string) {
	t.Helper()
	n := 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(restoredPath(dst, p))
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("%s differs after the restore", p)
		}
		n++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 200 {
		t.Fatalf("only %d files compared", n)
	}
}

// restoredPath is where the restorer puts the original file p below dst.
func restoredPath(dst, p string) string {
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(p)
		return filepath.Join(dst, strings.TrimSuffix(vol, ":"), p[len(vol):])
	}
	return filepath.Join(dst, p)
}

// A file that fails part-way while other files are read at the same time is
// recorded as an error and left out; the other files are complete and the
// backup goes on.
func TestParallelReadErrorLeavesOthersIntact(t *testing.T) {
	src := parallelTree(t)
	bad := filepath.Join(src, "big", "b0.bin")
	old := openSource
	t.Cleanup(func() { openSource = old })
	openSource = func(p string) (io.ReadCloser, error) {
		f, err := old(p)
		if err != nil || p != bad {
			return f, err
		}
		return &failAfter{ReadCloser: f, n: 10 << 20}, nil
	}
	r := testRepo(t)
	sn, err := Run(context.Background(), r, Options{Paths: []string{src}, Version: "test", NoParent: true, FileReaders: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Stats.Errors) != 1 || !strings.Contains(sn.Stats.Errors[0], "b0.bin") {
		t.Fatalf("errors: %v", sn.Stats.Errors)
	}
	files := map[string]repo.Node{}
	var walk func(id repo.ID, dir string)
	walk = func(id repo.ID, dir string) {
		tr, err := r.LoadTree(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range tr.Nodes {
			if n.Type == repo.NodeDir && n.Subtree != nil {
				walk(*n.Subtree, dir+"/"+n.Name)
			} else if n.Type == repo.NodeFile {
				files[dir+"/"+n.Name] = n
			}
		}
	}
	walk(sn.Tree, "")
	byName := map[string]repo.Node{}
	for p, n := range files {
		if strings.Contains(p, "/big/") {
			byName[n.Name] = n
		}
	}
	if _, ok := byName["b0.bin"]; ok {
		t.Error("the failed file is in the snapshot")
	}
	if n, ok := byName["b1.bin"]; !ok || n.Size != 13<<20 {
		t.Errorf("another large file is incomplete: %+v", n)
	}
	if len(files) != 6*40+5+2 { // 240 small + 6 big (one failed) + 2 empty
		t.Errorf("%d files stored", len(files))
	}
}

// With several readers the progress never goes back, and the run ends at
// its totals.
func TestParallelProgressNeverGoesBack(t *testing.T) {
	old := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = old })
	src := parallelTree(t)
	var mu sync.Mutex
	var last repo.SnapshotStats
	var calls, bad int
	progress := func(_ string, s *repo.SnapshotStats) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if s.Files < last.Files || s.Bytes < last.Bytes || s.BytesRead < last.BytesRead {
			bad++
		}
		last = *s
	}
	r := testRepo(t)
	sn, err := Run(context.Background(), r, Options{Paths: []string{src}, Version: "test", NoParent: true, FileReaders: 4, Progress: progress})
	if err != nil {
		t.Fatal(err)
	}
	if bad > 0 || calls < 100 {
		t.Fatalf("%d of %d progress calls went back", bad, calls)
	}
	if last.Files != sn.Stats.Files || last.Bytes != sn.Stats.Bytes || last.BytesRead != sn.Stats.BytesRead {
		t.Fatalf("last progress %+v, totals %+v", last, sn.Stats)
	}
}

// A cancel while several files are read stops the backup with the cancel
// and leaves no reader running.
func TestParallelCancel(t *testing.T) {
	src := parallelTree(t)
	ctx, cancel := context.WithCancel(context.Background())
	var opened atomic.Int32
	old := openSource
	t.Cleanup(func() { openSource = old })
	openSource = func(p string) (io.ReadCloser, error) {
		if opened.Add(1) == 20 {
			cancel()
		}
		return old(p)
	}
	before := runtime.NumGoroutine()
	r := testRepo(t)
	_, err := Run(ctx, r, Options{Paths: []string{src}, Version: "test", NoParent: true, FileReaders: 4})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want the cancel", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+2 {
		t.Fatalf("%d goroutines still running after the cancel (%d before)", n, before)
	}
}

// treeDiff names the first node that differs between the trees a and b.
func treeDiff(t *testing.T, r *repo.Repository, a, b repo.ID, dir string) string {
	t.Helper()
	ta, err1 := r.LoadTree(context.Background(), a)
	tb, err2 := r.LoadTree(context.Background(), b)
	if err1 != nil || err2 != nil {
		return fmt.Sprintf("%s: load %v %v", dir, err1, err2)
	}
	if len(ta.Nodes) != len(tb.Nodes) {
		var na, nb []string
		for _, n := range ta.Nodes {
			na = append(na, n.Name)
		}
		for _, n := range tb.Nodes {
			nb = append(nb, n.Name)
		}
		return fmt.Sprintf("%s: %d nodes %v vs %d nodes %v", dir, len(ta.Nodes), na, len(tb.Nodes), nb)
	}
	for i := range ta.Nodes {
		x, y := ta.Nodes[i], tb.Nodes[i]
		if x.Subtree != nil && y.Subtree != nil && *x.Subtree != *y.Subtree {
			return treeDiff(t, r, *x.Subtree, *y.Subtree, dir+"/"+x.Name)
		}
		xs, ys := fmt.Sprintf("%+v %+v", x, x.Unix), fmt.Sprintf("%+v %+v", y, y.Unix)
		if xs != ys {
			return fmt.Sprintf("%s/%s:\n  one reader: %s\n  readers:    %s", dir, x.Name, xs, ys)
		}
	}
	return dir + ": trees differ only in encoding"
}

// sourceTree is the tree of the source folder src in snapshot sn. The folders
// above it are stored with their times too, and those change while other
// tests make temporary folders next to it.
func sourceTree(t *testing.T, r *repo.Repository, sn *repo.Snapshot, src string) repo.ID {
	t.Helper()
	comps, err := fsutil.SnapshotComponents(src)
	if err != nil {
		t.Fatal(err)
	}
	id := sn.Tree
	for _, c := range comps {
		tr, err := r.LoadTree(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		n := tr.Find(c)
		if n == nil || n.Subtree == nil {
			t.Fatalf("%s not in the snapshot", c)
		}
		id = *n.Subtree
	}
	return id
}
