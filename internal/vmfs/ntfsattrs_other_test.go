//go:build !windows

package vmfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

// checkNTFSAttrs: elsewhere only read-only shows, as a file without write
// permission.
func checkNTFSAttrs(t *testing.T, dir string, want map[string]uint32) {
	t.Helper()
	for p, w := range want {
		fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if fi.IsDir() {
			continue
		}
		if ro := fi.Mode().Perm()&0o222 == 0; ro != (w&imaging.AttrReadOnly != 0) {
			t.Errorf("%s: mode %v, read-only %v", p, fi.Mode(), w&imaging.AttrReadOnly != 0)
		}
	}
}
