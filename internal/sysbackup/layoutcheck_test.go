package sysbackup

import (
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// S10: the layout of a backup is checked before a system restore writes
// anything: mount points are clean absolute paths, and mkfs gets only the
// options the capture records.
func TestCheckLayout(t *testing.T) {
	good := repo.SystemLayout{
		FileSystems: []repo.SystemFS{
			{Device: "sda2", Type: "ext4", MountPoint: "/", MkfsArgs: []string{"-b", "4096", "-I", "256", "-O", "none,has_journal,ext_attr,64bit,metadata_csum"}},
			{Device: "sda1", Type: "vfat", MountPoint: "/boot/efi", MkfsArgs: []string{"-F", "32"}},
			{Device: "vg/data", Type: "xfs", MountPoint: "/srv/my data", MkfsArgs: []string{"-m", "crc=1,finobt=1,reflink=1,bigtime=0"}},
			{Device: "sda3", Type: "ext2", MountPoint: "/boot"},
		},
		Swap: []repo.SystemFS{{Device: "sda4", Type: "swap"}},
	}
	if err := checkLayout(&good); err != nil {
		t.Fatalf("good layout refused: %v", err)
	}
	for name, change := range map[string]func(l *repo.SystemLayout){
		"relative mount point":   func(l *repo.SystemLayout) { l.FileSystems[1].MountPoint = "boot/efi" },
		"empty mount point":      func(l *repo.SystemLayout) { l.FileSystems[1].MountPoint = "" },
		"dot-dot mount point":    func(l *repo.SystemLayout) { l.FileSystems[1].MountPoint = "/../../etc" },
		"inner dot-dot":          func(l *repo.SystemLayout) { l.FileSystems[1].MountPoint = "/boot/../../root" },
		"trailing slash":         func(l *repo.SystemLayout) { l.FileSystems[1].MountPoint = "/boot/" },
		"mke2fs populate":        func(l *repo.SystemLayout) { l.FileSystems[0].MkfsArgs = []string{"-d", "/root"} },
		"mke2fs extended":        func(l *repo.SystemLayout) { l.FileSystems[0].MkfsArgs = []string{"-E", "root_owner=0:0"} },
		"feature with space":     func(l *repo.SystemLayout) { l.FileSystems[0].MkfsArgs = []string{"-O", "none -d /root"} },
		"odd number":             func(l *repo.SystemLayout) { l.FileSystems[0].MkfsArgs = []string{"-b"} },
		"block size not numeric": func(l *repo.SystemLayout) { l.FileSystems[0].MkfsArgs = []string{"-b", "4096x"} },
		"fat size":               func(l *repo.SystemLayout) { l.FileSystems[1].MkfsArgs = []string{"-F", "64"} },
		"fat other option":       func(l *repo.SystemLayout) { l.FileSystems[1].MkfsArgs = []string{"-C", "x"} },
		"xfs other option":       func(l *repo.SystemLayout) { l.FileSystems[2].MkfsArgs = []string{"-p", "/tmp/proto"} },
		"xfs sub-option":         func(l *repo.SystemLayout) { l.FileSystems[2].MkfsArgs = []string{"-m", "crc=1,uuid=x"} },
		"xfs value":              func(l *repo.SystemLayout) { l.FileSystems[2].MkfsArgs = []string{"-m", "crc=yes"} },
		"swap options":           func(l *repo.SystemLayout) { l.Swap[0].MkfsArgs = []string{"-c"} },
	} {
		l := good
		l.FileSystems = make([]repo.SystemFS, len(good.FileSystems))
		for i, fs := range good.FileSystems {
			fs.MkfsArgs = append([]string(nil), fs.MkfsArgs...)
			l.FileSystems[i] = fs
		}
		l.Swap = []repo.SystemFS{good.Swap[0]}
		change(&l)
		if err := checkLayout(&l); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Device names of a layout are partitions or volumes with plain names.
func TestCheckLayoutDevices(t *testing.T) {
	for dev, ok := range map[string]bool{
		"sda2": true, "nvme0n1p2": true, "cciss/c0d0p1": true, "pve/root": true, "ubuntu-vg/ubuntu-lv": true, "vg_a.b+c/lv_1": true,
		"a/b/c": false, "../x": false, "vg/..": false, "vg/-x": false, "-x/lv": false, "vg/": false, "/lv": false, "/dev/sdb1": false, "vg/a b": false,
	} {
		for _, swap := range []bool{false, true} {
			lay := repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "cciss/c0d0", Partitions: []repo.SystemPartition{{Number: 1}}}},
				FileSystems: []repo.SystemFS{{Device: "sda1", Type: "ext4", MountPoint: "/"}}}
			if swap {
				lay.Swap = []repo.SystemFS{{Device: dev, Type: "swap"}}
			} else {
				lay.FileSystems[0].Device = dev
			}
			if err := checkLayout(&lay); (err == nil) != ok {
				t.Errorf("%s (swap %v): %v", dev, swap, err)
			}
		}
	}
}
