//go:build linux

package tape

import (
	"os"
	"path/filepath"
	"testing"
)

// Review L4: a tape folder below a folder others may write to, or through a
// symbolic link, is refused; files are not opened through links.
func TestCheckMirrorPath(t *testing.T) {
	base := t.TempDir()
	uid := uint32(os.Geteuid()) // #nosec G115 -- a user ID
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := checkMirrorPath(filepath.Join(open, "tape"), uid); err == nil {
		t.Error("a folder below a world-writable one accepted")
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	if err := checkMirrorPath(filepath.Join(link, "tape"), uid); err == nil {
		t.Error("a folder through a symbolic link accepted")
	}
	if err := checkMirrorPath("relative/tape", uid); err == nil {
		t.Error("a relative folder accepted")
	}
	// A state file replaced by a link is not followed.
	target := filepath.Join(base, "secret")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(base, "media.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmall(filepath.Join(base, "media.json"), 1<<20); err == nil {
		t.Error("a state file read through a symbolic link")
	}
}
