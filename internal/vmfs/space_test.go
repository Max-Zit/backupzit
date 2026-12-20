package vmfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/masahiro331/go-ext4-filesystem/ext4"
	"github.com/masahiro331/go-xfs-filesystem/xfs"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/restorer"
)

// fakeSpace is a FileSpace that sees free bytes on every file system.
func fakeSpace(free uint64) *restorer.FileSpace {
	sp := restorer.NewFileSpace()
	sp.SetFileSystem(func(string) (backend.Usage, error) {
		return backend.Usage{Total: 1 << 40, Free: free}, nil
	}, func(string) bool { return false })
	return sp
}

// tempDir is t.TempDir whose files are made writable again before it is
// removed: Extract gives restored folders the guest's modes, and the
// implicit folders of an fstest.MapFS are read-only (0555), which Linux
// does not let the test clean-up delete from.
func tempDir(t *testing.T) string {
	dir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700) // #nosec G302 -- test folder
			}
			return nil
		})
	})
	return dir
}

func guestFS() FS {
	return &ioFS{fsys: fstest.MapFS{
		"etc/hosts":          {Data: []byte("127.0.0.1 localhost\n"), Mode: 0o644},
		"srv/data/a.bin":     {Data: make([]byte, 6<<20), Mode: 0o644},
		"srv/data/sub/b.bin": {Data: make([]byte, 4<<20), Mode: 0o644},
		"srv/other.bin":      {Data: make([]byte, 30<<20), Mode: 0o644},
	}}
}

// #163 for files out of VM backups: a selected folder is walked and its
// files add up; when they do not fit, nothing is written.
func TestVMFileRestoreSpace(t *testing.T) {
	ctx := context.Background()
	f := guestFS()
	target := filepath.Join(tempDir(t), "restore")
	// srv/data holds 10 MiB: with the margin of 64 MiB about 74 MiB.
	_, err := checkSpace(ctx, f, []string{"/srv/data"}, target, fakeSpace(70<<20))
	if !errors.Is(err, restorer.ErrNotEnoughSpace) {
		t.Fatalf("err = %v, want ErrNotEnoughSpace", err)
	}
	for _, want := range []string{"has 70.0 MiB free", "needs about 74.1 MiB", "nothing was restored"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q lacks %q", err, want)
		}
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("the check wrote into the restore folder: %v", err)
	}
	if _, err := checkSpace(ctx, f, []string{"/srv/data"}, target, fakeSpace(80<<20)); err != nil {
		t.Fatal(err)
	}
	// Only what is selected counts.
	if _, err := checkSpace(ctx, f, []string{"/srv/data/sub", "/etc/hosts"}, target, fakeSpace(70<<20)); err != nil {
		t.Fatalf("smaller selection: %v", err)
	}
	// A path that is not there is left to Extract, which reports it.
	if _, err := checkSpace(ctx, f, []string{"/nope"}, target, fakeSpace(0)); err != nil {
		t.Fatal(err)
	}
	// The real check (the free space of the temporary folder) passes for
	// small files, and Extract restores them.
	if note, err := CheckSpace(ctx, f, []string{"/etc"}, target); err != nil || note != "" {
		t.Fatal(note, err)
	}
	if st, err := Extract(ctx, f, []string{"/etc"}, target); err != nil || st.Files != 1 {
		t.Fatal(st, err)
	}
}

// In place, files already there count only with what they grow.
func TestVMFileRestoreSpaceInPlace(t *testing.T) {
	ctx := context.Background()
	f := guestFS()
	target := tempDir(t)
	if _, err := Extract(ctx, f, []string{"/srv"}, target); err != nil {
		t.Fatal(err)
	}
	// 40 MiB of files: new they need about 104 MiB, in place only the
	// largest once (30 MiB) and the margin.
	if _, err := checkSpace(ctx, f, []string{"/srv"}, t.TempDir(), fakeSpace(100<<20)); !errors.Is(err, restorer.ErrNotEnoughSpace) {
		t.Fatalf("new: %v", err)
	}
	if _, err := checkSpace(ctx, f, []string{"/srv"}, target, fakeSpace(100<<20)); err != nil {
		t.Fatalf("in place: %v", err)
	}
}

// The walk ends on a folder loop and stops after its bounds, with a note.
func TestVMFileRestoreSpaceBounded(t *testing.T) {
	ctx := context.Background()
	f := &ioFS{fsys: inodeFS{
		2:  {children: map[string]uint64{"a": 10}},
		10: {children: map[string]uint64{"f.txt": 11, "self": 10, "up": 2, "b1": 12, "b2": 12}},
		11: {data: "data"},
		12: {children: map[string]uint64{"g.txt": 13}},
		13: {data: "more"},
	}}
	done := make(chan error, 1)
	go func() {
		_, err := checkSpace(ctx, f, []string{"/a"}, t.TempDir(), fakeSpace(1<<30))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the walk does not end")
	}
	sp := fakeSpace(1 << 30)
	sp.MaxEntries = 2
	note, err := checkSpace(ctx, guestFS(), []string{"/srv"}, t.TempDir(), sp)
	if err != nil || !strings.Contains(note, "first 2 entries") {
		t.Fatalf("note %q, %v", note, err)
	}
	// Even a partial count fails when what it counted does not fit.
	sp = fakeSpace(1 << 20)
	sp.MaxEntries = 3
	if _, err := checkSpace(ctx, guestFS(), []string{"/srv/data"}, t.TempDir(), sp); !errors.Is(err, restorer.ErrNotEnoughSpace) {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := checkSpace(cctx, guestFS(), []string{"/srv"}, t.TempDir(), fakeSpace(0)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// A sparse file (MED 6a) counts with what copySparse writes of its
// allocated blocks, not with its size.
func TestWrittenSize(t *testing.T) {
	big := Entry{Size: 1 << 40, written: sparseBound(2)}
	if got := big.writtenSize(); got != 3*(sparseBlock+sparseMarkRun) {
		t.Errorf("sparse: %d", got)
	}
	if got := (Entry{Size: 100, written: sparseBound(0)}).writtenSize(); got != 100 {
		t.Errorf("small file: %d", got)
	}
	if got := (Entry{Size: 1 << 40}).writtenSize(); got != 1<<40 {
		t.Errorf("unknown blocks: %d", got)
	}
	if sparseBound(1<<62) <= 0 {
		t.Error("overflow")
	}
}

// writtenBound on look-alikes of the reader types (same field names).
type fakeExt4Inode struct {
	BlocksLo   uint32
	BlocksHigh uint16
	Flags      uint32
}

type fakeExt4BlocksInfo struct {
	inodeInfo
	inode *fakeExt4Inode
}

type fakeXFSBase struct{ Nblocks uint64 }

type fakeXFSBlocksCore struct{ fakeXFSBase }

type fakeXFSBlocksInode struct{ inodeCore fakeXFSBlocksCore }

type fakeXFSBlocksInfo struct {
	inodeInfo
	inode *fakeXFSBlocksInode
}

func TestWrittenBound(t *testing.T) {
	if got := writtenBound(fakeExt4BlocksInfo{inode: &fakeExt4Inode{BlocksLo: 8}}); got != sparseBound(4) {
		t.Errorf("ext4: %d", got)
	}
	if got := writtenBound(fakeExt4BlocksInfo{inode: &fakeExt4Inode{BlocksLo: 3, Flags: 0x40000}}); got != sparseBound(3) {
		t.Errorf("ext4 huge file: %d", got)
	}
	if got := writtenBound(fakeXFSBlocksInfo{inode: &fakeXFSBlocksInode{fakeXFSBlocksCore{fakeXFSBase{5}}}}); got != sparseBound(5) {
		t.Errorf("XFS: %d", got)
	}
	if got := writtenBound(fakeExt4BlocksInfo{}); got != 0 {
		t.Errorf("no inode: %d", got)
	}
	if got := writtenBound(inodeInfo{}); got != 0 {
		t.Errorf("other: %d", got)
	}
}

// The fields writtenBound reads exist in the readers.
func TestWrittenBoundFields(t *testing.T) {
	f, ok := reflect.TypeOf(ext4.FileInfo{}).FieldByName("inode")
	if !ok || f.Type.Kind() != reflect.Pointer {
		t.Fatalf("ext4.FileInfo has no inode pointer: %v", f)
	}
	for _, n := range []string{"BlocksLo", "BlocksHigh", "Flags"} {
		if g, ok := f.Type.Elem().FieldByName(n); !ok || g.Type.Kind() < reflect.Uint || g.Type.Kind() > reflect.Uint64 {
			t.Errorf("ext4.Inode has no %s: %v", n, g)
		}
	}
	f, _ = reflect.TypeOf(xfs.FileInfo{}).FieldByName("inode")
	c, _ := f.Type.Elem().FieldByName("inodeCore")
	if n, ok := c.Type.FieldByName("Nblocks"); !ok || n.Type.Kind() != reflect.Uint64 {
		t.Errorf("xfs inode core has no Nblocks: %v", n)
	}
}
