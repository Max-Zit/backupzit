package backend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"
)

// TempSweeper is implemented by storage that keeps files half-written by
// Save under a temporary name (local disks, SFTP, SMB). A cut-off upload
// leaves its file behind; List never shows it, so nothing else removes it.
type TempSweeper interface {
	// SweepTemp removes temporary files last written more than olderThan
	// ago and returns how many it removed.
	SweepTemp(ctx context.Context, olderThan time.Duration) (int, error)
}

// SweepTemp removes the leftover temporary files of be that are older than
// olderThan (backends without any return 0). The caller holds the
// repository's exclusive lock; olderThan keeps the file of a client that
// holds no lock.
func SweepTemp(ctx context.Context, be Backend, olderThan time.Duration) (int, error) {
	for b := be; b != nil; {
		if t, ok := b.(TempSweeper); ok {
			return t.SweepTemp(ctx, olderThan)
		}
		w, ok := b.(interface{ Unwrap() Backend })
		if !ok {
			break
		}
		b = w.Unwrap()
	}
	return 0, nil
}

func (l *Local) SweepTemp(ctx context.Context, olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan)
	// Everything below goes through an os.Root: a folder or file swapped for
	// a link while the walk runs cannot lead the removal out of the repository.
	root, err := os.OpenRoot(l.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer root.Close()
	n := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		// Regular files only; links are neither followed nor removed.
		if d.IsDir() || !d.Type().IsRegular() || !isTempName(d.Name()) {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.ModTime().After(cutoff) {
			return nil
		}
		if root.Remove(filepath.FromSlash(p)) == nil {
			n++
		}
		return nil
	})
	return n, err
}

func (s *SFTP) SweepTemp(ctx context.Context, olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan)
	n := 0
	var walk func(rel string) error
	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := s.client.ReadDir(s.p(rel))
		if err != nil {
			if errors.Is(wrapNotFound(rel, err), ErrNotFound) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			child := path.Join(rel, e.Name())
			switch {
			case e.IsDir():
				if err := walk(child); err != nil {
					return err
				}
			case e.Mode().IsRegular() && isTempName(e.Name()) && !e.ModTime().After(cutoff):
				if s.client.Remove(s.p(child)) == nil {
					n++
				}
			}
		}
		return nil
	}
	return n, walk("")
}

func (s *SMB) SweepTemp(ctx context.Context, olderThan time.Duration) (n int, err error) {
	// Fail malformed directory listings instead of letting an unexpected
	// panic in the SMB client crash the agent (see List).
	defer func() {
		if p := recover(); p != nil {
			n, err = 0, fmt.Errorf("smb: invalid directory listing from server: %v", p)
		}
	}()
	cutoff := time.Now().Add(-olderThan)
	var walk func(rel string) error
	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := s.share.ReadDir(s.p(rel))
		if err != nil {
			if errors.Is(smbNotFound(rel, err), ErrNotFound) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			child := path.Join(rel, e.Name())
			switch {
			case e.IsDir():
				if err := walk(child); err != nil {
					return err
				}
			case e.Mode().IsRegular() && isTempName(e.Name()) && !e.ModTime().After(cutoff):
				s.forget(child)
				if s.share.Remove(s.p(child)) == nil {
					n++
				}
			}
		}
		return nil
	}
	return n, walk("")
}
