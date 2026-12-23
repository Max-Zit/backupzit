package server

import (
	"crypto/ecdsa"
	"os"
	"path/filepath"
	"testing"
)

// The account key is created once; one that exists but cannot be read is an
// error, not a reason to write a new one over it.
func TestACMEAccountKey(t *testing.T) {
	w := &webTLS{dir: filepath.Join(t.TempDir(), "web")}
	a, err := w.accountKey()
	if err != nil {
		t.Fatal(err)
	}
	b, err := w.accountKey()
	if err != nil {
		t.Fatal(err)
	}
	if !a.Public().(*ecdsa.PublicKey).Equal(b.Public()) {
		t.Fatal("the key changed")
	}
	dir := &webTLS{dir: t.TempDir()}
	if err := os.Mkdir(filepath.Join(dir.dir, "acme-account.key"), 0o700); err != nil { // reading it fails
		t.Fatal(err)
	}
	if _, err := dir.accountKey(); err == nil {
		t.Error("an unreadable key was replaced")
	}
}
