//go:build !windows

package tlsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func assertPrivate(t *testing.T, dir string) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("key.pem is readable by others: %v", fi.Mode())
	}
}
