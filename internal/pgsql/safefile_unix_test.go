//go:build !windows

package pgsql

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// H-N4: in a folder postgres can write, a name it replaced with a link is
// never followed by root.
func TestSafeFilesRefuseLinks(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("root only"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "globals.sql")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if err := writeNew(link, []byte("x"), 0o600); err == nil {
		t.Error("writeNew wrote through a link")
	}
	if b, _ := os.ReadFile(secret); string(b) != "root only" {
		t.Errorf("the link target changed: %q", b)
	}
	if _, err := readNoFollow(link, 0); err == nil {
		t.Error("readNoFollow read through a link")
	}
	if err := writeNew(filepath.Join(dir, "new"), []byte("ok"), 0o600); err != nil {
		t.Errorf("a new file: %v", err)
	}
	if b, err := readNoFollow(filepath.Join(dir, "new"), 0); err != nil || string(b) != "ok" {
		t.Errorf("read back: %q %v", b, err)
	}
	// A folder name taken by a link is refused too.
	if err := os.Symlink(dir, filepath.Join(dir, "wal")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "wal"), 0o700); err == nil {
		t.Error("Mkdir over a link")
	}
}

// A pipe in the place of a file postgres writes does not stop a backup, and the
// WAL range is read from the end of a manifest of any length.
func TestReadsOfPostgresFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "backup_manifest")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := readNoFollow(p, 0); err == nil {
			t.Error("a pipe was read")
		}
		if start, _ := basebackupLSNs(dir); start != "" {
			t.Errorf("range %q from a pipe", start)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("waits for a writer of the pipe")
	}
	manifest := func(files int) string {
		return `{ "PostgreSQL-Backup-Manifest-Version": 1,` + "\n\"Files\": [\n" + strings.Repeat(`{ "Path": "base/1/2", "Size": 8192 },`+"\n", files) + "],\n" +
			`"WAL-Ranges": [` + "\n" + `{ "Timeline": 1, "Start-LSN": "0/2000028", "End-LSN": "0/2000100" }` + "\n],\n\"Manifest-Checksum\": \"ab\"}\n"
	}
	for _, n := range []int{0, 10000} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(manifest(n)), 0o600); err != nil {
			t.Fatal(err)
		}
		if start, end := basebackupLSNs(dir); start != "0/2000028" || end != "0/2000100" {
			t.Errorf("%d files: %q %q", n, start, end)
		}
	}
	link := filepath.Join(t.TempDir(), "backup_manifest")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if start, _ := basebackupLSNs(filepath.Dir(link)); start != "" {
		t.Errorf("read through a link: %q", start)
	}
}
