//go:build linux

package recovery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemovableDevice(t *testing.T) {
	sys := t.TempDir()
	add := func(dev, path, removable string) {
		t.Helper()
		disk := filepath.Join(sys, "devices", path)
		if err := os.MkdirAll(filepath.Join(disk, "p1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(disk, "removable"), []byte(removable+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(sys, "dev", "block"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(disk, "p1"), filepath.Join(sys, "dev", "block", dev)); err != nil {
			t.Fatal(err)
		}
	}
	add("8:1", "pci0/ata1/block/sda", "0")
	add("8:17", "pci0/usb2/2-1/block/sdb", "0") // a USB disk says it is not removable
	add("11:1", "pci0/ata2/block/sr0", "1")
	for dev, want := range map[string]bool{"8:1": false, "8:17": true, "11:1": true, "9:9": false} {
		if got := removableDevice(sys, dev); got != want {
			t.Errorf("%s: %v, want %v", dev, got, want)
		}
	}
}

func TestMountDevice(t *testing.T) {
	const mi = "24 1 8:1 / / rw - ext4 /dev/sda1 rw\n30 24 11:0 / /run/live/medium ro - iso9660 /dev/sr0 ro\n31 24 8:2 / /run/live/medium2 ro - ext4 /dev/sda2 ro\n"
	if got := mountDevice(mi, "/run/live/medium"); got != "11:0" {
		t.Errorf("got %q", got)
	}
	if got := mountDevice(mi, "/mnt"); got != "" {
		t.Errorf("got %q", got)
	}
}
