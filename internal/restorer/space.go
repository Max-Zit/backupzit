package restorer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/restic/chunker"
)

// ErrNotEnoughSpace is wrapped by the error of a restore that stopped
// before writing anything because a file system it writes to has too
// little free space (Options.CheckSpace, #163).
var ErrNotEnoughSpace = errors.New("not enough free space for the restore")

// The free space a restore keeps on top of its files: 1 % and 64 MiB (the
// folders, the file system's own blocks), but at most 2 % of the file
// system for the fixed part: a small partition (a fresh 256 MiB /boot of a
// system restore) would otherwise be refused for files that fit.
const spaceMarginFixed = 64 << 20

// spaceMargin is the fixed part of the margin on a file system of total
// bytes (0: unknown size).
func spaceMargin(total uint64) uint64 {
	if total == 0 {
		return spaceMarginFixed
	}
	return min(spaceMarginFixed, total/50)
}

// Hooks for tests: the identity and name of the file system that holds an
// existing path, its free space and size, and whether it compresses (then the size
// of the files says nothing about the space they take).
var (
	volumeKeyOf   = volumeKey
	volumeNameOf  = volumeName
	diskUsageOf   = backend.DiskUsage
	compressingOf = compressingFS
)

// spaceVol is a file system the restore writes to.
type spaceVol struct {
	name string // mount point or drive ("D:\")
	path string // an existing folder on it
	// need is the size of the new files and the growth of the replaced
	// ones; overlap the largest replaced part: a file is written next to
	// the old one (its part file) before it replaces it.
	need, overlap uint64
	replaced      bool // files of the restore replace existing ones
	skip          bool // compressing file system: not checked
}

// spaceCheck adds up what a restore writes to each file system.
type spaceCheck struct {
	rs    *restorer
	vols  map[string]*spaceVol
	order []*spaceVol
	links map[string]bool
	dummy *fsutil.Dir
	// usage and compress replace diskUsageOf and compressingOf (FileSpace
	// in tests of other packages; nil: those).
	usage    func(dir string) (backend.Usage, error)
	compress func(dir string) bool
}

func (sc *spaceCheck) diskUsage(dir string) (backend.Usage, error) {
	if sc.usage != nil {
		return sc.usage(dir)
	}
	return diskUsageOf(dir)
}

func (sc *spaceCheck) compressing(dir string) bool {
	if sc.compress != nil {
		return sc.compress(dir)
	}
	return compressingOf(dir)
}

// checkSpace walks the selected entries of root as the restore will and
// fails with ErrNotEnoughSpace if a file system lacks the space they need.
// topPath is the folder the first level goes into ("" for the volumes at
// the original location on Windows). A file system whose free space cannot
// be read is not checked.
func (rs *restorer) checkSpace(ctx context.Context, root *repo.Tree, topPath string) error {
	sc := &spaceCheck{rs: rs, vols: map[string]*spaceVol{}, links: map[string]bool{}, dummy: &fsutil.Dir{}}
	var vol *spaceVol
	exists := true
	if topPath != "" {
		// The restore folder may not exist yet: its file system is that of
		// the nearest folder above it that does.
		p := topPath
		for {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				break
			}
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			p, exists = parent, false
		}
		vol = sc.volume(p)
	}
	if err := sc.walk(ctx, root, nil, vol, exists); err != nil {
		return err
	}
	return sc.check()
}

// check compares what the restore writes to each file system with its
// free space plus the margin.
func (sc *spaceCheck) check() error {
	var short []string
	for _, v := range sc.order {
		total := v.need + v.overlap
		if v.skip || total == 0 {
			continue
		}
		u, err := sc.diskUsage(v.path)
		if err != nil {
			continue
		}
		want := total + total/100 + spaceMargin(u.Total)
		free := u.Free
		if free >= want {
			continue
		}
		msg := fmt.Sprintf("%s has %s free, the restore needs about %s", v.name, gib(free), gib(want))
		if v.replaced {
			msg += " (files it replaces count only with what they grow)"
		}
		short = append(short, msg)
	}
	if len(short) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s; nothing was restored", ErrNotEnoughSpace, strings.Join(short, "; "))
}

// volume returns the file system of the existing folder p (nil if unknown).
func (sc *spaceCheck) volume(p string) *spaceVol {
	key, err := volumeKeyOf(p)
	if err != nil {
		return nil
	}
	if v, ok := sc.vols[key]; ok {
		return v
	}
	v := &spaceVol{name: volumeNameOf(p), path: p, skip: sc.compressing(p)}
	sc.vols[key] = v
	sc.order = append(sc.order, v)
	return v
}

// walk adds the selected entries of t (the folder of prefix, on vol; exists:
// the folder is there already, so entries of it may be replaced).
func (sc *spaceCheck) walk(ctx context.Context, t *repo.Tree, prefix []string, vol *spaceVol, exists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(prefix) > repo.MaxTreeDepth {
		return repo.ErrTreeTooDeep
	}
	rs := sc.rs
	// The restore has no folder above the volumes at the original location
	// on Windows: files there are not restored.
	dir := sc.dummy
	if rs.opts.Target == "" && !rs.dir && runtime.GOOS == "windows" && (len(prefix) == 0 || prefix[0] == "UNC" && len(prefix) < 3) {
		dir = nil
	}
	for _, e := range rs.entries(t, prefix, dir) {
		if e.skip != nil || e.ignore {
			continue
		}
		n := e.n
		comps := append(prefix[:len(prefix):len(prefix)], n.Name)
		switch n.Type {
		case repo.NodeDir:
			subVol, subExists := vol, false
			if exists {
				if st, err := os.Stat(rs.dest(comps)); err == nil && st.IsDir() {
					subExists = true
					if v := sc.volume(rs.dest(comps)); v != nil {
						subVol = v
					}
				}
			}
			if n.Subtree == nil {
				continue
			}
			st, err := rs.r.LoadTree(ctx, *n.Subtree)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue // the restore reports the folder and goes on
			}
			if err := sc.walk(ctx, st, comps, subVol, subExists); err != nil {
				return err
			}
		case repo.NodeFile:
			if !e.selected || vol == nil {
				continue
			}
			if n.Unix != nil && n.Unix.LinkKey != "" {
				if sc.links[n.Unix.LinkKey] {
					continue // a hard link to a file counted before
				}
				sc.links[n.Unix.LinkKey] = true
			}
			var old uint64
			if exists {
				old = existingSize(rs.dest(comps))
			}
			vol.add(writtenSize(rs.r, n), old)
		}
	}
	return nil
}

// existingSize is the size of the regular file at p (0: none).
func existingSize(p string) uint64 {
	if st, err := os.Lstat(p); err == nil && st.Mode().Type() == 0 {
		return uint64(st.Size()) // #nosec G115 -- file sizes are not negative
	}
	return 0
}

// add counts a file of size bytes that replaces one of old bytes (0: a new
// file).
func (v *spaceVol) add(size, old uint64) {
	if old == 0 {
		v.need += size
		return
	}
	v.replaced = true
	if size > old {
		v.need += size - old
	}
	v.overlap = max(v.overlap, min(size, old))
}

var (
	zeroOnce sync.Once
	zeroIDs  map[repo.ID]uint64
)

// writtenSize is the size a restored file takes: its chunks of zeros are
// holes (see restoreFile). Such chunks are recognised by their ID; runs of
// zeros are cut into chunks of the chunker's smallest or largest size.
func writtenSize(r *repo.Repository, n *repo.Node) uint64 {
	zeroOnce.Do(func() {
		z := make([]byte, chunker.MaxSize)
		zeroIDs = map[repo.ID]uint64{
			repo.Hash(z[:chunker.MinSize]): chunker.MinSize,
			repo.Hash(z):                   chunker.MaxSize,
		}
	})
	size := n.Size
	for _, id := range n.Content {
		if l, ok := zeroIDs[id]; ok && l <= size {
			size -= l
		}
	}
	return size
}

// gib formats a size for the message.
func gib(b uint64) string {
	switch {
	case b >= 1<<40:
		return fmt.Sprintf("%.1f TiB", float64(b)/(1<<40))
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	default:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	}
}
