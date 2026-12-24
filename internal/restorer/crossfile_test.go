package restorer_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// hookShare is a share whose pack reads go through hook (with the offset of
// the blob in its pack); it counts the reads running.
type hookShare struct {
	backend.Backend
	hook func(ctx context.Context, off int64) error
	// read, if set, sees each data read with its pack (an offset alone
	// may be that of a tree blob in another pack).
	read      func(name string, off int64)
	now, most atomic.Int32
	reads     atomic.Int32
}

func (s *hookShare) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	if !strings.HasPrefix(name, "data/") {
		return s.Backend.LoadRange(ctx, name, off, n)
	}
	s.reads.Add(1)
	cur := s.now.Add(1)
	defer s.now.Add(-1)
	for m := s.most.Load(); cur > m && !s.most.CompareAndSwap(m, cur); m = s.most.Load() {
	}
	if s.hook != nil {
		if err := s.hook(ctx, off); err != nil {
			return nil, err
		}
	}
	if s.read != nil {
		s.read(name, off)
	}
	return s.Backend.LoadRange(ctx, name, off, n)
}

// smallFiles is a snapshot of many small files for the read-ahead tests.
type smallFiles struct {
	local backend.Backend
	root  repo.ID
	want  map[string][]byte // restored path (slash-separated) -> content
	order []string          // files in restore order
	blobs map[string]repo.ID
}

type fileSpec struct {
	name   string
	chunks []string // blob names; "" is a fresh blob of its own
}

// buildSmallFiles stores dirs (folder name -> files; "" is the root) and
// returns the snapshot. Named blobs are shared by all files naming them.
func buildSmallFiles(t testing.TB, root []fileSpec, dirs map[string][]fileSpec) *smallFiles {
	t.Helper()
	ctx := context.Background()
	local, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Init(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	sf := &smallFiles{local: local, want: map[string][]byte{}, blobs: map[string]repo.ID{}}
	data := map[string][]byte{}
	fresh := 0
	blob := func(name string) (repo.ID, []byte) {
		if name == "" {
			fresh++
			name = fmt.Sprintf("fresh-%d", fresh)
		}
		if id, ok := sf.blobs[name]; ok {
			return id, data[name]
		}
		b := bytes.Repeat([]byte(name+"|"), 50+len(name)*7)
		if strings.HasPrefix(name, "zero") {
			b = make([]byte, 4096)
		}
		id, _, err := w.SaveBlob(ctx, repo.DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		sf.blobs[name], data[name] = id, b
		return id, b
	}
	mtime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	files := func(prefix string, specs []fileSpec) []repo.Node {
		var nodes []repo.Node
		for _, f := range specs {
			var content []repo.ID
			var buf bytes.Buffer
			for _, c := range f.chunks {
				id, b := blob(c)
				content = append(content, id)
				buf.Write(b)
			}
			nodes = append(nodes, repo.Node{Name: f.name, Type: repo.NodeFile, Mode: 0o644, ModTime: mtime,
				Size: uint64(buf.Len()), Content: content})
			sf.want[prefix+f.name] = buf.Bytes()
		}
		return nodes
	}
	// The root: its files, with the folders between them (in the order given
	// by their names, as a snapshot keeps them).
	var nodes []repo.Node
	nodes = append(nodes, files("", root)...)
	for dname, specs := range dirs {
		st, err := w.SaveTree(ctx, &repo.Tree{Nodes: files(dname+"/", specs)})
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, repo.Node{Name: dname, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), ModTime: mtime, Subtree: &st})
	}
	sortNodes(nodes)
	for _, n := range nodes {
		if n.Type == repo.NodeDir {
			for _, c := range dirs[n.Name] {
				sf.order = append(sf.order, n.Name+"/"+c.name)
			}
		} else {
			sf.order = append(sf.order, n.Name)
		}
	}
	if sf.root, err = w.SaveTree(ctx, &repo.Tree{Nodes: nodes}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	return sf
}

func sortNodes(n []repo.Node) {
	for i := 1; i < len(n); i++ {
		for j := i; j > 0 && n[j].Name < n[j-1].Name; j-- {
			n[j], n[j-1] = n[j-1], n[j]
		}
	}
}

// open opens the snapshot's repository through a hookShare and returns the
// offset of each named blob in its pack.
func (sf *smallFiles) open(t testing.TB, hook func(ctx context.Context, off int64) error) (*repo.Repository, *hookShare, map[string]int64) {
	t.Helper()
	sh := &hookShare{Backend: sf.local, hook: hook}
	r, err := repo.Open(context.Background(), sh)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	offs := map[string]int64{}
	for name, id := range sf.blobs {
		loc, ok := r.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: id})
		if !ok {
			t.Fatalf("blob %s not in the index", name)
		}
		offs[name] = int64(loc.Offset)
	}
	return r, sh, offs
}

func (sf *smallFiles) check(t *testing.T, target string, skip ...string) {
	t.Helper()
	for p, want := range sf.want {
		if contains(skip, p) {
			if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(p))); err == nil {
				t.Errorf("%s restored although it failed", p)
			}
			continue
		}
		got, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(p)))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs (%v): %d bytes, want %d", p, err, len(got), len(want))
			continue
		}
		fi, _ := os.Stat(filepath.Join(target, filepath.FromSlash(p)))
		if !fi.ModTime().Equal(time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)) {
			t.Errorf("%s: time %v not set after its content", p, fi.ModTime())
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// manyFiles: 30 small files in the root, folders between them, blobs shared
// by several files (and twice within one), chunks of zeros, an empty file.
func manyFiles() ([]fileSpec, map[string][]fileSpec) {
	var root []fileSpec
	for i := range 30 {
		f := fileSpec{name: fmt.Sprintf("f%02d", i), chunks: []string{""}}
		switch i % 6 {
		case 1:
			f.chunks = []string{"shared"}
		case 2:
			f.chunks = []string{"", "shared", "", "shared"}
		case 3:
			f.chunks = []string{"zero", "", "zero"}
		case 4:
			f.chunks = nil // empty
		}
		root = append(root, f)
	}
	dirs := map[string][]fileSpec{
		"f05d": {{name: "a", chunks: []string{"shared"}}, {name: "b", chunks: []string{""}}},
		"f17d": {{name: "a", chunks: []string{""}}, {name: "b", chunks: []string{"", ""}}},
		"f17e": nil,
		"zz":   {{name: "last", chunks: []string{"shared", ""}}},
	}
	return root, dirs
}

// Many small files, blobs shared between them, folders in between: every
// file comes back with its content and time, and no read outlives the
// restore.
func TestRestoreManySmallFiles(t *testing.T) {
	root, dirs := manyFiles()
	sf := buildSmallFiles(t, root, dirs)
	var mu sync.Mutex
	var restored []string
	r, sh, _ := sf.open(t, nil)
	target := t.TempDir()
	st, err := restorer.Run(context.Background(), r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target,
		Progress: func(p string, _ *restorer.Stats) {
			mu.Lock()
			defer mu.Unlock()
			rel, _ := filepath.Rel(target, p)
			restored = append(restored, filepath.ToSlash(rel))
		}})
	if err != nil || len(st.Errors) > 0 {
		t.Fatal(err, st.Errors)
	}
	if n := sh.now.Load(); n != 0 {
		t.Errorf("%d reads still running after the restore", n)
	}
	sf.check(t, target)
	if st.Files != uint64(len(sf.want)) {
		t.Errorf("%d files restored, want %d", st.Files, len(sf.want))
	}
	if fmt.Sprint(restored) != fmt.Sprint(sf.order) {
		t.Errorf("files restored in the order\n%v\nwant\n%v", restored, sf.order)
	}
}

// A folder of more files than one run plans is read in several runs.
func TestRestoreManySmallFilesInShortRuns(t *testing.T) {
	defer restorer.SetMaxRunChunks(3)()
	root, dirs := manyFiles()
	sf := buildSmallFiles(t, root, dirs)
	r, sh, _ := sf.open(t, nil)
	target := t.TempDir()
	st, err := restorer.Run(context.Background(), r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target})
	if err != nil || len(st.Errors) > 0 {
		t.Fatal(err, st.Errors)
	}
	if n := sh.now.Load(); n != 0 {
		t.Errorf("%d reads still running after the restore", n)
	}
	sf.check(t, target)
}

// A blob that cannot be read fails the file holding it, and only that one,
// although it was read while another file was written.
func TestRestoreReadErrorStaysWithItsFile(t *testing.T) {
	root := []fileSpec{
		{name: "a", chunks: []string{"a1"}},
		{name: "b", chunks: []string{"b1"}},
		{name: "c", chunks: []string{"c1", "bad", "c3"}},
		{name: "d", chunks: []string{"d1"}},
		{name: "e", chunks: []string{"e1"}},
	}
	sf := buildSmallFiles(t, root, nil)
	var bad atomic.Int64
	bad.Store(-1)
	r, sh, offs := sf.open(t, func(_ context.Context, off int64) error {
		if off == bad.Load() {
			return errors.New("connection reset")
		}
		return nil
	})
	bad.Store(offs["bad"])
	target := t.TempDir()
	st, err := restorer.Run(context.Background(), r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) != 1 || !strings.Contains(st.Errors[0], filepath.Join(target, "c")+":") ||
		!strings.Contains(st.Errors[0], "connection reset") {
		t.Fatalf("errors %q, want one for c", st.Errors)
	}
	if n := sh.now.Load(); n != 0 {
		t.Errorf("%d reads still running after the restore", n)
	}
	sf.check(t, target, "c")
	if m, _ := filepath.Glob(filepath.Join(target, ".bz-*.bzpart")); len(m) != 0 {
		t.Errorf("the partial file of c was left behind: %v", m)
	}
}

// A cancelled restore stops: Run returns the cancellation, no read is left
// running and no reader goroutine stays behind.
func TestRestoreCancelStopsReadsAhead(t *testing.T) {
	var root []fileSpec
	for i := range 40 {
		root = append(root, fileSpec{name: fmt.Sprintf("f%02d", i), chunks: []string{""}})
	}
	sf := buildSmallFiles(t, root, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var started atomic.Int32
	r, sh, _ := sf.open(t, func(ctx context.Context, _ int64) error {
		if started.Add(1) == 10 {
			cancel()
		}
		select { // a read waits on the network until cancelled
		case <-time.After(2 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	target := t.TempDir()
	before := runtime.NumGoroutine()
	st, err := restorer.Run(ctx, r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target})
	// A reader calls wg.Done in a defer, so Close returns a moment before
	// its goroutine is gone: give the count a short while to settle (a
	// goroutine that really outlives the restore never does).
	n := runtime.NumGoroutine()
	for deadline := time.Now().Add(2 * time.Second); n > before && time.Now().Before(deadline); n = runtime.NumGoroutine() {
		time.Sleep(5 * time.Millisecond)
	}
	if n > before {
		t.Errorf("%d goroutines after the restore, %d before", n, before)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v (%d files, errors %q), want the cancellation", err, st.Files, st.Errors)
	}
	if n := sh.now.Load(); n != 0 {
		t.Errorf("%d reads still running after the restore", n)
	}
	if n := sh.reads.Load(); n > 10+8 {
		t.Errorf("%d reads, the restore went on after the cancellation", n)
	}
	if st.Files >= 40 {
		t.Errorf("all %d files restored despite the cancellation", st.Files)
	}
}

// Hard links among the small files: the later ones are linked to the first
// (where the file system can), and their data is not read ahead for them.
func TestRestoreHardLinksInARun(t *testing.T) {
	root := []fileSpec{
		{name: "a", chunks: []string{"x"}},
		{name: "b", chunks: []string{"b1"}},
		{name: "c", chunks: []string{"x"}},
		{name: "d", chunks: []string{"x"}},
	}
	sf := buildSmallFiles(t, root, nil)
	// a, c and d are one file with three names.
	ctx := context.Background()
	w, err := repo.Open(ctx, sf.local)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := w.LoadTree(ctx, sf.root)
	if err != nil {
		t.Fatal(err)
	}
	for i := range tree.Nodes {
		if tree.Nodes[i].Name != "b" {
			tree.Nodes[i].Unix = &repo.UnixMeta{LinkKey: "1:7"}
		}
	}
	if sf.root, err = w.SaveTree(ctx, tree); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	// Reads of x are counted by its pack and offset: the root tree, read
	// first, may sit at the same offset in another pack (our version: the
	// offset alone counted it on Linux, where the files are linked).
	var xReads atomic.Int32
	r, sh, offs := sf.open(t, nil)
	loc, ok := r.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: sf.blobs["x"]})
	if !ok {
		t.Fatal("x not in the index")
	}
	sh.read = func(name string, off int64) {
		if off == offs["x"] && strings.Contains(name, loc.Pack.String()) {
			xReads.Add(1)
		}
	}
	target := t.TempDir()
	st, err := restorer.Run(ctx, r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target})
	if err != nil || len(st.Errors) > 0 {
		t.Fatal(err, st.Errors)
	}
	if n := sh.now.Load(); n != 0 {
		t.Errorf("%d reads still running after the restore", n)
	}
	sf.check(t, target)
	a, _ := os.Stat(filepath.Join(target, "a"))
	d, _ := os.Stat(filepath.Join(target, "d"))
	if !os.SameFile(a, d) {
		t.Log("the file system did not link the files; they were copied")
	} else if xReads.Load() != 1 {
		t.Errorf("the data of the linked file was read %d times, want once", xReads.Load())
	}
}

// While the restore waits for the data of one file, the reads of the next
// files have started: the read of a's only blob is held until the reads of
// b and c begin (with 5 s as a fallback so that the test fails instead of
// hanging when nothing reads ahead).
func TestRestoreReadsNextFilesAhead(t *testing.T) {
	root := []fileSpec{
		{name: "a", chunks: []string{"a1"}},
		{name: "b", chunks: []string{"b1"}},
		{name: "c", chunks: []string{"c1"}},
	}
	sf := buildSmallFiles(t, root, nil)
	var offA, offB, offC atomic.Int64
	bStarted, cStarted := make(chan struct{}), make(chan struct{})
	var onceB, onceC sync.Once
	var aBeforeOthers atomic.Bool
	r, _, offs := sf.open(t, func(ctx context.Context, off int64) error {
		switch off {
		case offB.Load():
			onceB.Do(func() { close(bStarted) })
		case offC.Load():
			onceC.Do(func() { close(cStarted) })
		case offA.Load():
			timeout := time.After(5 * time.Second)
			for _, ch := range []chan struct{}{bStarted, cStarted} {
				select {
				case <-ch:
				case <-timeout:
					aBeforeOthers.Store(true)
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		return nil
	})
	offA.Store(offs["a1"])
	offB.Store(offs["b1"])
	offC.Store(offs["c1"])
	if r.ReadConcurrency() < 2 {
		t.Skip("the share reads one blob at a time")
	}
	target := t.TempDir()
	st, err := restorer.Run(context.Background(), r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target})
	if err != nil || len(st.Errors) > 0 {
		t.Fatal(err, st.Errors)
	}
	if aBeforeOthers.Load() {
		t.Error("the reads of b and c did not start while a was read")
	}
	sf.check(t, target)
}

// latencyShare answers each pack read after a fixed delay, like a share
// over a network.
func latencyShare(d time.Duration) func(ctx context.Context, _ int64) error {
	return func(ctx context.Context, _ int64) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// BenchmarkRestoreSmallFiles restores 200 files of one chunk each (in one
// folder, and spread over 20 folders) from a share that answers each read
// after 2 ms.
func BenchmarkRestoreSmallFiles(b *testing.B) {
	for _, layout := range []struct {
		name string
		dirs int
	}{{"one-folder", 1}, {"20-folders", 20}} {
		b.Run(layout.name, func(b *testing.B) {
			var root []fileSpec
			dirs := map[string][]fileSpec{}
			for i := range 200 {
				f := fileSpec{name: fmt.Sprintf("f%03d", i), chunks: []string{""}}
				if layout.dirs == 1 {
					root = append(root, f)
				} else {
					d := fmt.Sprintf("d%02d", i%layout.dirs)
					dirs[d] = append(dirs[d], f)
				}
			}
			sf := buildSmallFiles(b, root, dirs)
			var size int64
			for _, c := range sf.want {
				size += int64(len(c))
			}
			r, _, _ := sf.open(b, latencyShare(2*time.Millisecond))
			b.SetBytes(size)
			b.ResetTimer()
			for range b.N {
				target := b.TempDir()
				st, err := restorer.Run(context.Background(), r, &repo.Snapshot{Tree: sf.root}, restorer.Options{Target: target})
				if err != nil || len(st.Errors) > 0 {
					b.Fatal(err, st.Errors)
				}
			}
		})
	}
}
