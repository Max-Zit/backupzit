package fsutil

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A new folder gets the access of the folder it lies in, not more: with an
// access control list the group bits are its mask, and the sticky bit stays.
func TestNewFolderAsParent(t *testing.T) {
	p := t.TempDir()
	parent, err := OpenExisting(p)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	mode := func(name string) os.FileMode {
		t.Helper()
		d, err := parent.NewSub(name)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		if err := d.AsParent(parent); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(filepath.Join(p, name))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode()
	}
	if err := os.Chmod(p, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if m := mode("sticky"); m&os.ModeSticky == 0 || m.Perm() != 0o777 {
		t.Errorf("mode %v", m)
	}
	// user::rwx user:12345:rwx group::--- mask::rwx other::---
	acl := []byte{2, 0, 0, 0,
		1, 0, 7, 0, 255, 255, 255, 255,
		2, 0, 7, 0, 0x39, 0x30, 0, 0,
		4, 0, 0, 0, 255, 255, 255, 255,
		16, 0, 7, 0, 255, 255, 255, 255,
		32, 0, 0, 0, 255, 255, 255, 255}
	if err := unix.Setxattr(p, aclAttr, acl, 0); err != nil {
		t.Skip("no access control lists here: ", err)
	}
	mode("list")
	buf := make([]byte, 1024)
	n, err := unix.Getxattr(filepath.Join(p, "list"), aclAttr, buf)
	if err != nil || string(buf[:n]) != string(acl) {
		t.Errorf("the list was not copied: % x %v", buf[:max(n, 0)], err)
	}
}

// A folder that was moved to the name while it was made is refused.
func TestNewFolderNotEmpty(t *testing.T) {
	p := t.TempDir()
	if err := os.MkdirAll(filepath.Join(p, "x", "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := OpenExisting(filepath.Join(p, "x"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if ok, err := d.justMade(); err != nil || ok {
		t.Errorf("taken for a new folder: %v", err)
	}
}
