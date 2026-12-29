package imaging

import (
	"context"
	"path/filepath"
	"runtime"

	"github.com/max-zit/backupzit/internal/restorer"
)

// CheckSpace is the free space check of ExtractBelow (#163): it walks
// paths as the restore will, adds up the files per file system they are
// written to (dest) and fails with restorer.ErrNotEnoughSpace before
// anything is written if one has too little free space. note is set when
// the selection was too large to list in advance: then only what was
// counted is checked.
func (v *Volume) CheckSpace(ctx context.Context, paths []string, dest func(p string) string) (note string, err error) {
	return v.checkSpace(ctx, paths, dest, restorer.NewFileSpace())
}

func (v *Volume) checkSpace(ctx context.Context, paths []string, dest func(p string) string, sp *restorer.FileSpace) (string, error) {
	var seen Visited
	var walk func(e Entry, depth int) error
	walk = func(e Entry, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > MaxDepth || !sp.Visit() {
			return nil
		}
		if runtime.GOOS == "windows" && !WindowsName(e.Path, e.Stream) {
			return nil // ExtractBelow skips it
		}
		if e.IsDir {
			if !seen.Enter(e.ID) {
				return nil
			}
			children, err := v.ListContext(ctx, e.Path)
			if err != nil {
				return nil // ExtractBelow reports it
			}
			for _, c := range children {
				if err := walk(c, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if e.Size > 0 && !agentConfigPath(e.Path) {
			target, err := filepath.Abs(dest(e.Path))
			if err == nil {
				sp.Add(target, uint64(e.Size)) // #nosec G115 -- not negative
			}
		}
		return nil
	}
	for _, p := range paths {
		rp, err := v.realPathContext(ctx, p)
		if err != nil {
			continue // ExtractBelow reports it
		}
		e, err := v.statContext(ctx, rp)
		if err != nil {
			continue
		}
		seen = Visited{}
		if err := walk(e, 0); err != nil {
			return "", err
		}
	}
	return sp.PartialNote(), sp.Check()
}
