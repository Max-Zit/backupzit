package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// "fingerprint" makes the certificate as root: never through a link, and
// readable for the service afterwards.
func TestFingerprintCreatesCertificate(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	for _, n := range []string{"key.pem", "cert.pem"} {
		if err := os.Symlink(victim, filepath.Join(dir, n)); err != nil {
			t.Fatal(err)
		}
		if err := cmdFingerprint([]string{"--config-dir", dir}); err == nil {
			t.Errorf("%s as a link was accepted", n)
		}
		if _, err := os.Lstat(victim); err == nil {
			t.Fatal("written through a link")
		}
		for _, f := range []string{"key.pem", "cert.pem"} {
			_ = os.Remove(filepath.Join(dir, f))
		}
	}
	if err := cmdFingerprint([]string{"--config-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if err := cmdFingerprint([]string{"--config-dir", dir}); err != nil { // the one that is there
		t.Fatal(err)
	}
	want := map[string]os.FileMode{"key.pem": 0o600, "cert.pem": 0o644}
	if os.Geteuid() == 0 {
		want = map[string]os.FileMode{"key.pem": 0o640, "cert.pem": 0o640}
	}
	for n, m := range want {
		if fi, err := os.Lstat(filepath.Join(dir, n)); err != nil || fi.Mode() != m {
			t.Errorf("%s: %v %v, want %v", n, fi.Mode(), err, m)
		}
	}
}

// fixOwner changes the files of the folder only, not what a link or a second
// name leads to (needs root).
func TestFixOwnerLeavesLinksAlone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	const uid = 12345
	base := t.TempDir()
	dir := filepath.Join(base, "conf")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a", "b", "conf/own"} {
		if err := os.WriteFile(filepath.Join(base, p), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "a"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(base, "b"), filepath.Join(dir, "second")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, uid, uid); err != nil {
		t.Fatal(err)
	}
	fixOwner(filepath.Join(dir, "link"), filepath.Join(dir, "second"), filepath.Join(dir, "own"))
	for p, want := range map[string]uint32{"a": 0, "b": 0, "conf/own": uid} {
		fi, err := os.Lstat(filepath.Join(base, p))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Sys().(*syscall.Stat_t).Uid; got != want {
			t.Errorf("%s belongs to %d, want %d", p, got, want)
		}
	}
}
