package sysbackup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within fails the test when f does not end soon (a named pipe opened for
// reading blocks for ever).
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: still running after 10 s", what)
	}
}

func put(t *testing.T, root, name, content string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fifo(t *testing.T, root, name string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, root, target, name string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// Configuration files of the restored system that are named pipes, endless
// devices or links out of it are neither read nor written.
func TestRestoredSystemFilesAreNotTrusted(t *testing.T) {
	root, host := t.TempDir(), t.TempDir()
	const netplan = "network:\n  match:\n    macaddress: aa:bb\n"
	put(t, host, "secret.yaml", netplan)
	fifo(t, root, "etc/netplan/1.yaml")
	link(t, root, "/dev/zero", "etc/netplan/2.yaml")
	link(t, root, filepath.Join(host, "secret.yaml"), "etc/netplan/3.yaml")
	put(t, root, "etc/netplan/4.yaml", netplan)
	put(t, root, "etc/netplan/5.yaml", netplan+strings.Repeat("#", maxConfigFile))
	fifo(t, root, "etc/network/interfaces")
	put(t, root, "etc/selinux/config", "SELINUX=enforcing\n")
	fifo(t, root, ".autorelabel")
	j := &restoreJob{mnt: root, res: &RestoreResult{}}
	within(t, "network settings", j.adaptNetwork)
	if len(j.res.Notes) != 1 || !strings.HasPrefix(j.res.Notes[0], "/etc/netplan/4.yaml: ") {
		t.Errorf("notes %q, want only 4.yaml changed", j.res.Notes)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/netplan/4.yaml")); !strings.Contains(string(b), `name: "e*"`) {
		t.Errorf("4.yaml not adapted: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(host, "secret.yaml")); string(b) != netplan {
		t.Error("a file outside the restored system was changed")
	}
	within(t, "SELinux", j.selinuxRelabel)
	if fi, err := os.Lstat(filepath.Join(root, ".autorelabel")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf(".autorelabel: %v, %v", fi, err)
	}

	for _, bad := range []func(string){
		func(r string) { fifo(t, r, "etc/selinux/config") },
		func(r string) { link(t, r, "/dev/zero", "etc/selinux/config") },
		func(r string) { fifo(t, r, "etc/netplan") },
	} {
		r := t.TempDir()
		bad(r)
		j := &restoreJob{mnt: r, res: &RestoreResult{}}
		within(t, "unusable files", func() { j.adaptNetwork(); j.selinuxRelabel() })
		if len(j.res.Notes) != 0 {
			t.Errorf("notes %q", j.res.Notes)
		}
	}
}

// The default boot loader is installed inside the restored system only, also
// when its EFI partition was on another disk and /boot/efi is a link.
func TestDefaultLoaderStaysInside(t *testing.T) {
	root, host := t.TempDir(), t.TempDir()
	esp := "boot/efi"
	put(t, root, esp+"/EFI/debian/shimx64.efi", "shim")
	put(t, root, esp+"/EFI/debian/grubx64.efi", "grub")
	fifo(t, root, esp+"/EFI/debian/mmx64.efi")
	link(t, root, filepath.Join(host, "victim"), esp+"/EFI/BOOT/BOOTX64.EFI")
	put(t, host, "victim", "host")
	j := &restoreJob{mnt: root, res: &RestoreResult{}}
	within(t, "boot loader", func() {
		if err := j.inRoot(func(r *os.Root) error { return j.defaultLoader(r, esp) }); err != nil {
			t.Error(err)
		}
	})
	for n, want := range map[string]string{"BOOTX64.EFI": "shim", "grubx64.efi": "grub"} {
		p := filepath.Join(root, esp, "EFI/BOOT", n)
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: %v", n, err)
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s = %q, want %q", n, b, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(host, "victim")); string(b) != "host" {
		t.Errorf("a file outside the restored system was written: %q", b)
	}

	// The whole partition as a link to the machine that restores.
	root = t.TempDir()
	put(t, host, "EFI/debian/shimx64.efi", "shim")
	link(t, root, host, esp)
	j = &restoreJob{mnt: root, res: &RestoreResult{}}
	_ = j.inRoot(func(r *os.Root) error { return j.defaultLoader(r, esp) })
	if _, err := os.Lstat(filepath.Join(host, "EFI/BOOT")); err == nil {
		t.Error("a boot loader was installed on the machine that restores")
	}
}
