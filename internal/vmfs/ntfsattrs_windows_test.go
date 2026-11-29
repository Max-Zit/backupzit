package vmfs

import (
	"path/filepath"
	"syscall"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

// checkNTFSAttrs compares the hidden, read-only and system attributes of
// the restored entries below dir.
func checkNTFSAttrs(t *testing.T, dir string, want map[string]uint32) {
	t.Helper()
	for p, w := range want {
		name, err := syscall.UTF16PtrFromString(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		a, err := syscall.GetFileAttributes(name)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if got := a & imaging.DOSAttrs; got != w {
			t.Errorf("%s: attributes %#x, want %#x", p, got, w)
		}
	}
}
