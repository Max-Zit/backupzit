package backend

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"time"
)

// Disks, shares and SFTP servers save an object as a temporary file
// (name.tmp-<16 hex>) that is renamed over the name when complete. A writer
// that is cut off in between (a crash, a lost connection, a full storage)
// leaves that file behind, and listings skip it, so nothing ever removed it
// (idea from gtawelt, #143). Object stores write whole objects and leave no
// such files.

// TempSweeper is storage that can remove temporary files writers left.
type TempSweeper interface {
	// SweepTemp removes the temporary files of saves last written before
	// before and returns how many it removed.
	SweepTemp(ctx context.Context, before time.Time) (int, error)
}

// SweepTemp removes temporary files of saves older than before from be
// (through wrappers such as the speed limit); ok is false when the storage
// has none (object stores, hardened repository).
func SweepTemp(ctx context.Context, be Backend, before time.Time) (removed int, ok bool, err error) {
	s := tempSweeper(be)
	if s == nil {
		return 0, false, nil
	}
	n, err := s.SweepTemp(ctx, before)
	return n, true, err
}

// HasTempFiles tells whether be saves through temporary files (SweepTemp
// applies).
func HasTempFiles(be Backend) bool { return tempSweeper(be) != nil }

func tempSweeper(be Backend) TempSweeper {
	for b := be; b != nil; {
		if s, is := b.(TempSweeper); is {
			return s
		}
		w, is := b.(interface{ Unwrap() Backend })
		if !is {
			break
		}
		b = w.Unwrap()
	}
	return nil
}

// isSaveTemp tells whether n is exactly the name Save gives a temporary
// file: anything with ".tmp-" and 16 lowercase hex digits at the end.
func isSaveTemp(n string) bool {
	if !isTempName(n) {
		return false
	}
	for _, c := range n[len(n)-16:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// sweepDepth bounds how deep the sweep looks: a repository has config at
// the top and objects at most two folders down (data/ab/…).
const sweepDepth = 3

// sweepTree walks the repository folder with readDir (entries as lstat
// gives them: links are neither followed nor removed) and removes with
// remove the regular files named like a save's temporary file and last
// written before before.
func sweepTree(ctx context.Context, before time.Time, readDir func(rel string) ([]fs.FileInfo, error), remove func(rel string) error) (int, error) {
	removed := 0
	var walk func(rel string, depth int) error
	walk = func(rel string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := readDir(rel)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			if !validEntry(e.Name()) {
				continue
			}
			child := path.Join(rel, e.Name())
			switch {
			case e.IsDir():
				if depth < sweepDepth {
					if err := walk(child, depth+1); err != nil {
						return err
					}
				}
			case e.Mode().IsRegular() && isSaveTemp(e.Name()) && e.ModTime().Before(before):
				if err := remove(child); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrNotFound) {
					return err
				}
				removed++
			}
		}
		return nil
	}
	err := walk("", 0)
	return removed, err
}

func (l *Local) SweepTemp(ctx context.Context, before time.Time) (int, error) {
	return sweepTree(ctx, before, func(rel string) ([]fs.FileInfo, error) {
		des, err := os.ReadDir(l.path(rel))
		if err != nil {
			return nil, err
		}
		out := make([]fs.FileInfo, 0, len(des))
		for _, d := range des {
			if fi, err := d.Info(); err == nil { // lstat: a link stays a link
				out = append(out, fi)
			}
		}
		return out, nil
	}, func(rel string) error {
		return l.Remove(ctx, rel) // checks again that no folder became a link
	})
}

func (s *SFTP) SweepTemp(ctx context.Context, before time.Time) (int, error) {
	return sweepTree(ctx, before, func(rel string) ([]fs.FileInfo, error) {
		return s.client.ReadDir(s.p(rel))
	}, func(rel string) error {
		return s.client.Remove(s.p(rel))
	})
}

func (s *SMB) SweepTemp(ctx context.Context, before time.Time) (n int, err error) {
	defer func() { // go-smb2 directory listings, see List
		if p := recover(); p != nil {
			err = errors.New("smb: invalid directory listing from server")
		}
	}()
	return sweepTree(ctx, before, func(rel string) ([]fs.FileInfo, error) {
		return s.share.ReadDir(s.p(rel))
	}, func(rel string) error {
		return s.share.Remove(s.p(rel))
	})
}
