package vmfs

import (
	"context"
	"io/fs"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/restorer"
)

// CheckSpace is the free space check of Extract (#163): it walks paths as
// Extract will, adds up the files per file system below target and fails
// with restorer.ErrNotEnoughSpace before anything is written if one has too
// little free space. note is set when the selection was too large to list
// in advance: then only what was counted is checked.
func CheckSpace(ctx context.Context, fsys FS, paths []string, target string) (note string, err error) {
	return checkSpace(ctx, fsys, paths, target, restorer.NewFileSpace())
}

func checkSpace(ctx context.Context, fsys FS, paths []string, target string, sp *restorer.FileSpace) (string, error) {
	target, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	var seen Visited
	var walk func(e Entry, depth int) error
	walk = func(e Entry, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > MaxDepth || !sp.Visit() {
			return nil
		}
		dst := filepath.Join(target, filepath.FromSlash(strings.TrimPrefix(e.Path, "/")))
		if !Within(target, dst) || runtime.GOOS == "windows" && !imaging.WindowsName(e.Path, e.Stream) {
			return nil // Extract skips it
		}
		if e.IsDir {
			if !seen.Enter(e.ID) {
				return nil
			}
			children, err := listContext(ctx, fsys, e.Path)
			if err != nil {
				return nil // Extract reports it
			}
			for _, c := range children {
				if err := walk(c, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if e.symlink {
			// Extract writes what the link points to.
			t, err := fsys.Stat(e.Path)
			if err != nil || t.IsDir {
				return nil
			}
			e.Size, e.written = t.Size, t.written
		}
		sp.Add(dst, e.writtenSize())
		return nil
	}
	for _, p := range paths {
		e, err := fsys.Stat(p)
		if err != nil {
			continue // Extract reports it
		}
		if e.Path == "" {
			e.Path = Clean(p)
		}
		seen = Visited{}
		if err := walk(e, 0); err != nil {
			return "", err
		}
	}
	return sp.PartialNote(), sp.Check()
}

// writtenSize is the most Extract writes for the file e: copySparse leaves
// out blocks of zeros, so a sparse file (/var/log/lastlog, MED 6a) takes
// far less than its size.
func (e Entry) writtenSize() uint64 {
	if e.Size <= 0 {
		return 0
	}
	size := uint64(e.Size) // #nosec G115 -- not negative
	if e.written > 0 {
		size = min(size, uint64(e.written)) // #nosec G115 -- not negative
	}
	return size
}

// sparseBound is the most copySparse writes for a file whose data lies in
// blocks allocated blocks: each can make one block of sparseBlock be
// written, and on Windows runs of zeros shorter than sparseMarkRun between
// them are written too.
func sparseBound(blocks uint64) int64 {
	const most = 1 << 62
	per := uint64(sparseBlock + sparseMarkRun)
	if blocks >= most/per {
		return most
	}
	return int64((blocks + 1) * per) // #nosec G115 -- bounded above
}

// writtenBound returns sparseBound for the blocks the ext4 or XFS inode
// behind fi has allocated, 0 when not known. The readers keep them in
// unexported fields, read (never written) by name like fileID does;
// TestWrittenBoundFields checks that the names still exist.
func writtenBound(fi fs.FileInfo) int64 {
	v := reflect.ValueOf(fi)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return 0
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return 0
	}
	in := v.FieldByName("inode")
	if !in.IsValid() || in.Kind() != reflect.Pointer || in.IsNil() {
		return 0
	}
	in = in.Elem()
	if in.Kind() != reflect.Struct {
		return 0
	}
	// XFS: blocks of the file system.
	if core := in.FieldByName("inodeCore"); core.IsValid() && core.Kind() == reflect.Struct {
		if n := core.FieldByName("Nblocks"); n.IsValid() && n.CanUint() {
			return sparseBound(n.Uint())
		}
		return 0
	}
	// ext4: 512-byte units, or blocks of the file system with the huge
	// file flag; a block has at least 1 KiB.
	lo, hi, flags := in.FieldByName("BlocksLo"), in.FieldByName("BlocksHigh"), in.FieldByName("Flags")
	if !lo.IsValid() || !lo.CanUint() || !hi.IsValid() || !hi.CanUint() || !flags.IsValid() || !flags.CanUint() {
		return 0
	}
	n := lo.Uint() | hi.Uint()<<32
	const hugeFile = 0x40000
	if flags.Uint()&hugeFile == 0 {
		n = (n + 1) / 2
	}
	return sparseBound(n)
}
