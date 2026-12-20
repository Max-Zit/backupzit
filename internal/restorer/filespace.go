package restorer

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// FileSpace is the free space check of a restore of single files that
// does not come from a snapshot tree: files and folders taken out of a VM
// or disk-image backup (#163, as Options.CheckSpace for file backups).
// The caller walks the selection as its restore will, calls Visit for
// every entry and Add for every file with the path it will be written to,
// then Check before writing anything.
type FileSpace struct {
	sc   spaceCheck
	dirs map[string]fileSpaceDir
	// files are the destinations counted so far: a path selected together
	// with a folder above it is walked twice but written once (0.77 T2).
	files map[string]bool
	// MaxEntries and Deadline bound the walk: a selection with more
	// entries, or one whose listing takes longer, is checked with what was
	// counted until then (Partial).
	MaxEntries int
	Deadline   time.Time
	entries    int
	// Partial is set when Visit stopped the walk early.
	Partial bool
}

// fileSpaceDir is a folder files are written into: the file system it is
// on (nil: unknown) and whether it exists already (files in it may be
// replaced).
type fileSpaceDir struct {
	vol    *spaceVol
	exists bool
}

// The default bounds of a FileSpace walk.
const (
	fileSpaceMaxEntries = 1_000_000
	fileSpaceMaxTime    = 2 * time.Minute
)

// NewFileSpace starts a check with the default bounds.
func NewFileSpace() *FileSpace {
	return &FileSpace{
		sc:         spaceCheck{vols: map[string]*spaceVol{}},
		dirs:       map[string]fileSpaceDir{},
		files:      map[string]bool{},
		MaxEntries: fileSpaceMaxEntries,
		Deadline:   time.Now().Add(fileSpaceMaxTime),
	}
}

// SetFileSystem replaces how the free space of a folder is read and whether
// its file system compresses (for tests of the callers); call it before Add.
func (f *FileSpace) SetFileSystem(usage func(dir string) (backend.Usage, error), compressing func(dir string) bool) {
	f.sc.usage, f.sc.compress = usage, compressing
}

// Visit counts an entry of the walk and reports whether the walk may go
// on; false marks the check as partial.
func (f *FileSpace) Visit() bool {
	if f.Partial {
		return false
	}
	f.entries++
	if f.entries > f.MaxEntries || !f.Deadline.IsZero() && time.Now().After(f.Deadline) {
		f.Partial = true
		return false
	}
	return true
}

// Entries is the number of entries the walk counted.
func (f *FileSpace) Entries() int { return min(f.entries, f.MaxEntries) }

// Add counts a file of size bytes written to dst (an absolute path). A
// file already at dst counts only with what it grows, as in place for file
// backups.
func (f *FileSpace) Add(dst string, size uint64) {
	key := dst
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	if f.files[key] {
		return
	}
	f.files[key] = true
	d := f.dir(filepath.Dir(dst))
	if d.vol == nil {
		return
	}
	var old uint64
	if d.exists {
		old = existingSize(dst)
	}
	d.vol.add(size, old)
}

// dir returns the file system of folder p: its own if it exists, else that
// of the nearest folder above it that does.
func (f *FileSpace) dir(p string) fileSpaceDir {
	if d, ok := f.dirs[p]; ok {
		return d
	}
	q, exists := p, true
	for {
		if st, err := os.Stat(q); err == nil && st.IsDir() {
			break
		}
		parent := filepath.Dir(q)
		if parent == q {
			break
		}
		q, exists = parent, false
	}
	d := fileSpaceDir{vol: f.sc.volume(q), exists: exists}
	f.dirs[p] = d
	return d
}

// Check fails with ErrNotEnoughSpace if a file system lacks the space the
// files added need. A file system that compresses or whose free space
// cannot be read is not checked.
func (f *FileSpace) Check() error { return f.sc.check() }

// PartialNote describes a walk that stopped early ("" if it did not).
func (f *FileSpace) PartialNote() string {
	if !f.Partial {
		return ""
	}
	return fmt.Sprintf("free space check: the selection was too large to list in advance; only its first %d entries were counted", f.Entries())
}
