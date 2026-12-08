//go:build windows

package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func shortPath(t *testing.T, p string) string {
	t.Helper()
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		t.Skipf("no short name for %s: %v", p, err)
	}
	return windows.UTF16ToString(buf[:n])
}

// A path given by 8.3 short names comes back with the long names (X2: the
// agent leaves its configuration out by name).
func TestLongPath(t *testing.T) {
	root := t.TempDir()
	long := filepath.Join(root, "ProgramData Long", "backupzit-config")
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(long, "agent.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	short := shortPath(t, file)
	if !strings.Contains(short, "~") {
		t.Skipf("8.3 short names are off on this volume (%s)", short)
	}
	want := LongPath(file) // the temp folder itself may be named short (RUNNER~1)
	if got := LongPath(short); !strings.EqualFold(got, want) || !strings.HasSuffix(got, `\ProgramData Long\backupzit-config\agent.json`) {
		t.Fatalf("LongPath(%s) = %s, want %s", short, got, want)
	}
	// Not there, or nothing short in it: as it is.
	for _, p := range []string{filepath.Join(root, "GONE~1", "x"), `C:\Windows`} {
		if got := LongPath(p); got != p {
			t.Errorf("LongPath(%s) = %s", p, got)
		}
	}
}
