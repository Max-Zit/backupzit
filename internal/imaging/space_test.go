package imaging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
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

// listedSize adds up the files (and streams) below dir as the volume lists
// them.
func listedSize(t *testing.T, v *Volume, dir string) uint64 {
	t.Helper()
	es, err := v.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, e := range es {
		switch {
		case e.IsDir:
			n += listedSize(t, v, e.Path)
		case runtime.GOOS == "windows" && !WindowsName(e.Path, e.Stream):
		case e.Size > 0:
			n += uint64(e.Size)
		}
	}
	return n
}

// #163 for files out of disk-image backups: the selected folders are
// walked, their files add up, and a restore that does not fit fails before
// anything is written.
func TestImageFileRestoreSpace(t *testing.T) {
	ctx := context.Background()
	v := openLinksStreams(t)
	files := listedSize(t, v, `\`)
	if files == 0 {
		t.Fatal("no files listed")
	}
	want := files + files/100 + 64<<20 // the margin of restorer
	target := filepath.Join(t.TempDir(), "restore")
	dest, err := DestFunc(&repo.PartitionImage{Number: 1, MountPoints: []string{"D:"}}, target)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.checkSpace(ctx, []string{`\`}, dest, fakeSpace(want-1))
	if !errors.Is(err, restorer.ErrNotEnoughSpace) || !strings.Contains(err.Error(), "nothing was restored") {
		t.Fatalf("err = %v, want ErrNotEnoughSpace", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("the check wrote into the restore folder: %v", err)
	}
	if _, err := v.checkSpace(ctx, []string{`\`}, dest, fakeSpace(want)); err != nil {
		t.Fatal(err)
	}
	// Only the selection counts; a missing path is left to ExtractBelow.
	if _, err := v.checkSpace(ctx, []string{`\a.txt`, `\nope`}, dest, fakeSpace(64<<20+1024)); err != nil {
		t.Fatal(err)
	}
	// The real check, then the restore.
	if note, err := v.CheckSpace(ctx, []string{`\many`}, dest); err != nil || note != "" {
		t.Fatal(note, err)
	}
	if st, err := v.ExtractBelow(ctx, []string{`\many`}, target, dest, nil); err != nil || st.Files != 60 {
		t.Fatal(st, err)
	}
	// In place, the files already there count only with what they grow
	// (here nothing) and the largest once.
	if _, err := v.checkSpace(ctx, []string{`\many`}, dest, fakeSpace(64<<20+64<<10)); err != nil {
		t.Fatalf("in place: %v", err)
	}
	sp := fakeSpace(1 << 30)
	sp.MaxEntries = 5
	if note, err := v.checkSpace(ctx, []string{`\many`}, dest, sp); err != nil || !strings.Contains(note, "first 5 entries") {
		t.Fatalf("note %q, %v", note, err)
	}
}
