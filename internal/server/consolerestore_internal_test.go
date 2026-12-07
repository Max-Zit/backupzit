package server

import (
	"os"
	"path/filepath"
	"testing"
)

// S18: --restore-console runs as root in the service user's data
// directory; links the service user put in place of a file or of the folder
// web are replaced, never written through.
func TestWriteDataFileReplacesLinks(t *testing.T) {
	// Without links: created, then replaced.
	plain := t.TempDir()
	for _, content := range []string{"one", "two"} {
		if err := writeDataFile(plain, "web/cert.pem", []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(plain, "web", "cert.pem")); string(b) != content {
			t.Errorf("web/cert.pem = %q, want %q", b, content)
		}
	}

	data := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "shadow")
	if err := os.WriteFile(victim, []byte("root:secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(data, "key.pem")); err != nil {
		t.Skipf("cannot create links here: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "web")); err != nil {
		t.Fatal(err)
	}
	if err := writeDataFile(data, "key.pem", []byte("KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeDataFile(data, "web/cert.pem", []byte("CERT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "root:secret" {
		t.Errorf("written through the link: %q", b)
	}
	if _, err := os.Stat(filepath.Join(outside, "cert.pem")); err == nil {
		t.Error("cert.pem written into the folder the link web pointed to")
	}
	for name, want := range map[string]string{"key.pem": "KEY", "web/cert.pem": "CERT"} {
		p := filepath.Join(data, filepath.FromSlash(name))
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: %v %v", name, fi, err)
			continue
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s = %q", name, b)
		}
	}
	if fi, err := os.Lstat(filepath.Join(data, "web")); err != nil || !fi.IsDir() {
		t.Errorf("web is not a folder: %v %v", fi, err)
	}
	// An existing file is replaced.
	if err := writeDataFile(data, "key.pem", []byte("KEY2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "key.pem")); string(b) != "KEY2" {
		t.Errorf("key.pem = %q", b)
	}
}
