package archiver

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// countSource walks the sources like the backup does, without reading a file,
// and reports how many files they hold and their size: the percentage of a
// first backup, which has no earlier one to compare with (#223). It reads the
// live folders, so the numbers are an estimate. It gives up when ctx ends.
func countSource(ctx context.Context, opts Options, pseudo map[string]bool, skips *skipSet) (files, bytes uint64, ok bool) {
	c := &Archiver{opts: opts, pseudo: pseudo, skips: skips, roots: opts.Paths}
	var walk func(p string, parentDev *uint64) bool
	walk = func(p string, parentDev *uint64) bool {
		if ctx.Err() != nil {
			return false
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return true // the backup reports it
		}
		switch {
		case fi.Mode().IsRegular():
			files++
			bytes += uint64(max(fi.Size(), 0)) // #nosec G115 -- not negative
		case fi.IsDir():
			dev, _ := deviceOf(fi)
			c.parentDev = parentDev
			if c.storeEmpty(p, dev) {
				return true
			}
			entries, err := os.ReadDir(p)
			if err != nil {
				return true
			}
			for _, e := range entries {
				q := filepath.Join(p, e.Name())
				if c.excluded(q, e.Name()) || opts.SkipFile != nil && opts.SkipFile(q) {
					continue
				}
				if e.Type()&fs.ModeSymlink != 0 {
					continue
				}
				if !walk(q, &dev) {
					return false
				}
			}
		}
		return true
	}
	for i, p := range opts.Paths {
		if below(p, opts.Paths[:i]) {
			continue // counted with the folder above it
		}
		if !walk(p, nil) {
			return 0, 0, false
		}
	}
	return files, bytes, true
}

// below tells whether p lies in one of dirs.
func below(p string, dirs []string) bool {
	for _, d := range dirs {
		if p == d || strings.HasPrefix(p, strings.TrimRight(d, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
