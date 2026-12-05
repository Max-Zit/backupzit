//go:build !windows

package archiver

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 0.70 review A1: a file the walk saw as a regular file may be swapped for
// a link (to /etc/shadow), another file or a FIFO before a reader opens it.
// The reader neither follows the link nor blocks on the FIFO, and refuses a
// file that is not the one the walk saw.
func TestOpenRefusesSwappedFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x")
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(p, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("root only"), 0o600); err != nil {
		t.Fatal(err)
	}
	walked, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	// Unchanged: opens and matches.
	f, err := openFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := sameAsWalked(f, walked); err != nil {
		t.Errorf("unchanged file: %v", err)
	}
	f.Close()

	// A link in its place is not followed. (The original stays under
	// another name, so its inode is not reused for the files below.)
	if err := os.Rename(p, p+".orig"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, p); err != nil {
		t.Fatal(err)
	}
	if f, err := openFile(p); err == nil {
		f.Close()
		t.Error("a link swapped in was followed")
	}

	// Another regular file in its place: opens, but is not the walked one.
	os.Remove(p)
	if err := os.WriteFile(p, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := openFile(p); err != nil {
		t.Fatal(err)
	} else {
		if err := sameAsWalked(f, walked); !errors.Is(err, errChangedWhileRead) {
			t.Errorf("another file accepted: %v", err)
		}
		f.Close()
	}

	// A FIFO in its place: no blocking open, refused.
	os.Remove(p)
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		f, err := openFile(p)
		if err == nil {
			err = sameAsWalked(f, walked)
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("opening a FIFO blocked")
	}
}
