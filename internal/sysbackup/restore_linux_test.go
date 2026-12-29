package sysbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// A volume group on another disk whose name begins like the target's is found
// before anything is erased; one on the target itself is no conflict.
func TestSameVGExactNames(t *testing.T) {
	for _, x := range []struct {
		pv, disk string
		own      bool
	}{
		{"/dev/sda", "/dev/sda", true}, {"/dev/sda3", "/dev/sda", true}, {"/dev/sda12", "/dev/sda", true},
		{"/dev/sdaa", "/dev/sda", false}, {"/dev/sdaa3", "/dev/sda", false}, {"/dev/sdap1", "/dev/sda", false}, {"/dev/sda3", "/dev/sdaa", false},
		{"/dev/nvme0n1p3", "/dev/nvme0n1", true}, {"/dev/nvme0n10", "/dev/nvme0n1", false}, {"/dev/nvme0n10p3", "/dev/nvme0n1", false},
		{"/dev/mmcblk0p2", "/dev/mmcblk0", true}, {"/dev/mmcblk0boot0", "/dev/mmcblk0", false}, {"/dev/mmcblk01", "/dev/mmcblk0", false},
		{"/dev/loop1p2", "/dev/loop1", true}, {"/dev/loop10", "/dev/loop1", false}, {"/dev/loop10p2", "/dev/loop1", false},
		{"/dev/dm-1", "/dev/dm-1", true}, {"/dev/dm-10", "/dev/dm-1", false},
		{"/dev/mapper/mpatha-part3", "/dev/mapper/mpatha", true}, {"/dev/mapper/mpathap3", "/dev/mapper/mpatha", true}, {"/dev/mapper/mpathaa3", "/dev/mapper/mpatha", false},
		{"/dev/disk/by-id/ata-X_12-part3", "/dev/disk/by-id/ata-X_12", true}, {"/dev/disk/by-id/ata-X_123-part3", "/dev/disk/by-id/ata-X_12", false},
		{"/dev/disk/by-id/ata-X3", "/dev/disk/by-id/ata-X", false},
		{"[unknown]", "/dev/sda", false}, {"", "/dev/sda", false}, {"/dev/sda3", "", false},
	} {
		if got := onDisk(x.pv, x.disk); got != x.own {
			t.Errorf("%s on %s: %v", x.pv, x.disk, got)
		}
		old := command
		command = func(context.Context, string, ...string) ([]byte, error) {
			return []byte("  /dev/zz1|other\n  " + x.pv + "|pve\n"), nil
		}
		j := &restoreJob{ctx: t.Context(), dev: x.disk, disk: &repo.SystemDisk{Partitions: []repo.SystemPartition{{Content: "lvm", VG: "pve"}}}}
		if err := j.sameVG(); (err == nil) != x.own {
			t.Errorf("%s, restore to %s: %v", x.pv, x.disk, err)
		}
		command = old
	}

	// By the link that names the disk.
	dir := t.TempDir()
	link := func(name, to string) string {
		f := filepath.Join(dir, to)
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		l := filepath.Join(dir, name)
		if err := os.Symlink(f, l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	disk, part, other := link("wwn-1", "sda"), link("part", "sda3"), link("wwn-1-other", "sdaa3")
	if !onDisk(part, disk) || !onDisk(filepath.Join(dir, "sda3"), disk) || onDisk(other, disk) {
		t.Error("the disk behind the link is not compared")
	}
}

// 0.72 review R1-3: when lsblk cannot list a device's mounts, the restore
// does not take it for unused; a plain file still is.
func TestInUseFailsSafe(t *testing.T) {
	old := command
	t.Cleanup(func() { command = old })
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("lsblk: unknown column")
	}
	if _, err := os.Stat("/dev/null"); err == nil {
		if _, err := inUse("/dev/null"); err == nil {
			t.Error("device with unreadable mounts taken for unused")
		}
	}
	f := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := inUse(f); err != nil || m != "" {
		t.Errorf("image file: %q, %v", m, err)
	}
}

// An older lsblk refuses MOUNTPOINTS: MOUNTPOINT is asked for instead,
// also when its --help could not be read.
func TestInUseFallsBackToMountpoint(t *testing.T) {
	if _, err := os.Stat("/dev/null"); err != nil {
		t.Skip("no /dev/null")
	}
	old := command
	t.Cleanup(func() { command = old })
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		a := strings.Join(args, " ")
		switch {
		case a == "--help":
			return []byte("Verfügbare Ausgabespalten:\n NAME x\n"), nil
		case strings.Contains(a, "MOUNTPOINTS"):
			return nil, errors.New("lsblk: unknown column: MOUNTPOINTS")
		default:
			return []byte(`{"blockdevices":[{"name":"null","mountpoint":"/data","type":"disk"}]}`), nil
		}
	}
	m, err := inUse("/dev/null")
	if err != nil || !strings.Contains(m, "/data") {
		t.Fatalf("got %q, %v", m, err)
	}
}

// The parsed tools run with LC_ALL=C.
func TestCommandCLocale(t *testing.T) {
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	out, err := command(context.Background(), "sh", "-c", "echo $LC_ALL")
	if err != nil {
		t.Skip(err)
	}
	if strings.TrimSpace(string(out)) != "C" {
		t.Fatalf("LC_ALL=%q", out)
	}
}
