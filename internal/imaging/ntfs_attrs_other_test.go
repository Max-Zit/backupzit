//go:build !windows

package imaging

import (
	"os"
	"path/filepath"
	"testing"
)

// checkAttrs: elsewhere only read-only shows, as a file without write
// permission (folders keep theirs; hidden and system have no counterpart).
func checkAttrs(t *testing.T, dir string, want map[string]uint32) {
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
		if ro := fi.Mode().Perm()&0o222 == 0; ro != (w&AttrReadOnly != 0) {
			t.Errorf("%s: mode %v, read-only %v", p, fi.Mode(), w&AttrReadOnly != 0)
		}
	}
}
