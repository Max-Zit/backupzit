package sysbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// fakeTarget plays the machine that restores: its /dev is a folder, the LVM
// tools make the volumes lvs (by volume group), and what formats or mounts is
// written down.
func fakeTarget(t *testing.T, lvs map[string][]string) (done *[]string) {
	t.Helper()
	oldDev, oldCmd := devDir, command
	t.Cleanup(func() { devDir, command = oldDev, oldCmd })
	devDir = t.TempDir()
	done = &[]string{}
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		last := ""
		if len(args) > 0 {
			last = args[len(args)-1]
		}
		switch {
		case name == "vgs":
			return nil, errors.New("not found") // no group of that name here
		case name == "lvs" && last == "pve":
			return []byte("  data|thin-pool|3221225472|4194304|65536\n  root|linear|5368709120||0\n  swap|linear|536870912||0\n  vm-101-disk-0|thin|2147483648||0\n"), nil
		case name == "vgchange" && slices.Contains(args, "-ay"):
			for _, lv := range lvs[last] {
				addVolume(t, last, lv)
			}
		case strings.HasPrefix(name, "mk"):
			*done = append(*done, name+" "+strings.TrimPrefix(last, devDir+"/"))
		case name == "mount":
			*done = append(*done, "mount "+strings.TrimPrefix(args[len(args)-2], devDir+"/"))
		}
		return nil, nil
	}
	return done
}

// addVolume makes the nodes of a logical volume as udev does.
func addVolume(t *testing.T, vg, lv string) {
	t.Helper()
	double := func(s string) string { return strings.ReplaceAll(s, "-", "--") }
	node := "dm-" + vg + "." + lv
	for _, d := range []string{"mapper", vg} {
		if err := os.MkdirAll(filepath.Join(devDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(devDir, node), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{filepath.Join("mapper", double(vg)+"-"+double(lv)), filepath.Join(vg, lv)} {
		if err := os.Symlink("../"+node, filepath.Join(devDir, l)); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
}

// restoreLayout runs the steps of a restore that touch file systems.
func restoreLayout(t *testing.T, lay *repo.SystemLayout, disk, target string) (*restoreJob, error) {
	t.Helper()
	j := &restoreJob{ctx: context.Background(), lay: lay, opts: RestoreOptions{Disk: disk}, res: &RestoreResult{}, dev: filepath.Join(devDir, target),
		parts: map[int]repo.SystemPartition{}, sizes: map[int]uint64{}}
	if err := checkLayout(lay); err != nil {
		return j, err
	}
	if err := j.pickDisk(); err != nil {
		return j, err
	}
	for n := range j.parts {
		if err := os.WriteFile(j.partDev(n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if j.tmp != "" {
			_ = os.RemoveAll(j.tmp)
		}
	})
	for _, step := range []func() error{j.lvm, j.mkfs, j.mount} { // as Restore does
		if err := step(); err != nil {
			return j, err
		}
	}
	return j, nil
}

func part(n int, content, vg string) repo.SystemPartition {
	return repo.SystemPartition{Number: n, Content: content, VG: vg, PVUUID: "x"}
}

// The layouts system backups have had so far are recreated on the devices they
// always were.
func TestLayoutsOfBackups(t *testing.T) {
	fs := func(dev, typ, mp string) repo.SystemFS { return repo.SystemFS{Device: dev, Type: typ, MountPoint: mp} }
	swap := func(dev string) []repo.SystemFS { return []repo.SystemFS{fs(dev, "swap", "")} }
	vgs := func(names ...string) (l []repo.SystemVG) {
		for _, n := range names {
			l = append(l, repo.SystemVG{Name: n, Config: vgText(n, map[string]uint64{"x": 5})})
		}
		return l
	}
	for _, c := range []struct {
		name   string
		lay    repo.SystemLayout
		disk   string
		target string
		lvs    map[string][]string
		want   string
	}{
		{name: "partitions", target: "vdb",
			lay: repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "sda", Partitions: []repo.SystemPartition{part(1, "fs", ""), part(2, "fs", ""), part(3, "swap", "")}}},
				FileSystems: []repo.SystemFS{fs("sda2", "ext4", "/"), fs("sda1", "vfat", "/boot/efi")}, Swap: swap("sda3")},
			want: "mkfs.ext4 vdb2, mkfs.vfat vdb1, mkswap vdb3, mount vdb2, mount vdb1"},
		{name: "NVMe onto NVMe", target: "nvme1n1",
			lay: repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "nvme0n1", Partitions: []repo.SystemPartition{part(1, "fs", ""), part(2, "fs", "")}}},
				FileSystems: []repo.SystemFS{fs("nvme0n1p2", "xfs", "/"), fs("nvme0n1p1", "ext4", "/boot")}},
			want: "mkfs.xfs nvme1n1p2, mkfs.ext4 nvme1n1p1, mount nvme1n1p2, mount nvme1n1p1"},
		{name: "old RAID controller", target: "sda",
			lay: repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "cciss/c0d0", Partitions: []repo.SystemPartition{part(1, "fs", "")}}},
				FileSystems: []repo.SystemFS{fs("cciss/c0d0p1", "ext3", "/")}},
			want: "mkfs.ext3 sda1, mount sda1"},
		{name: "LVM with dashes in the names", target: "sdb", lvs: map[string][]string{"ubuntu-vg": {"ubuntu-lv", "home+1", "swap_1"}},
			lay: repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "sda", Partitions: []repo.SystemPartition{part(1, "bios_grub", ""), part(2, "fs", ""), part(3, "lvm", "ubuntu-vg")}}},
				VGs: vgs("ubuntu-vg"), FileSystems: []repo.SystemFS{fs("ubuntu-vg/ubuntu-lv", "ext4", "/"), fs("sda2", "ext4", "/boot"), fs("ubuntu-vg/home+1", "xfs", "/home")},
				Swap: swap("ubuntu-vg/swap_1")},
			want: "mkfs.ext4 ubuntu-vg/ubuntu-lv, mkfs.ext4 sdb2, mkfs.xfs ubuntu-vg/home+1, mkswap ubuntu-vg/swap_1, mount ubuntu-vg/ubuntu-lv, mount sdb2, mount ubuntu-vg/home+1"},
		{name: "Proxmox VE", target: "sdb", lvs: map[string][]string{"pve": {"root", "swap"}},
			lay: repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "sda", Partitions: []repo.SystemPartition{part(1, "bios_grub", ""), part(2, "fs", ""), part(3, "lvm", "pve")}}},
				VGs: vgs("pve"), FileSystems: []repo.SystemFS{fs("pve/root", "ext4", "/"), fs("sda2", "vfat", "/boot/efi")}, Swap: swap("pve/swap")},
			want: "mkfs.ext4 pve/root, mkfs.vfat sdb2, mkswap pve/swap, mount pve/root, mount sdb2"},
		{name: "one of two disks", disk: "sda", target: "sdc", lvs: map[string][]string{"sys": {"root"}},
			lay: repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "sda", Partitions: []repo.SystemPartition{part(1, "lvm", "sys")}},
				{Name: "sdb", Partitions: []repo.SystemPartition{part(1, "lvm", "data"), part(2, "fs", "")}}},
				VGs: vgs("data", "sys"), FileSystems: []repo.SystemFS{fs("sys/root", "ext4", "/"), fs("data/srv", "ext4", "/srv"), fs("sdb2", "ext4", "/opt")}, Swap: swap("data/swap")},
			want: "mkfs.ext4 sys/root, mount sys/root"},
	} {
		t.Run(c.name, func(t *testing.T) {
			done := fakeTarget(t, c.lvs)
			j, err := restoreLayout(t, &c.lay, c.disk, c.target)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(*done, ", "); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
			if notes := strings.Join(j.res.Notes, "\n"); strings.Contains(notes, "/srv was on a volume of another disk") != (c.disk != "") {
				t.Errorf("notes: %s", notes)
			}
		})
	}
}

// A volume of the machine that restores is never formatted or mounted, however
// the layout names it.
func TestForeignVolumesNotTouched(t *testing.T) {
	disk := func(vg string) []repo.SystemDisk {
		return []repo.SystemDisk{{Name: "sda", Partitions: []repo.SystemPartition{part(1, "fs", ""), part(2, "lvm", vg)}}}
	}
	root := repo.SystemFS{Device: "sda1", Type: "ext4", MountPoint: "/"}
	for name, c := range map[string]struct {
		vg, device string
		fails      bool // else it is skipped
	}{
		"another volume group":           {"mine", "pve/vm-100-disk-0", false},
		"a partition of another disk":    {"mine", "sdz1", false},
		"a path to a device":             {"mine", "mapper/../sdz1", true},
		"a path upwards":                 {"mine", "../dev/sdz1", true},
		"three parts":                    {"mine", "disk/by-id/x", true},
		"an option":                      {"mine", "mine/-x", true},
		"a group named like a folder":    {"mapper", "mapper/pve-vm--100--disk--0", true},
		"a group name that is a path":    {"../dev", "sdz1", true},
		"a group name that is an option": {"--all", "sdz1", true},
	} {
		for _, swap := range []bool{false, true} {
			lvs := map[string][]string{"mine": {"root"}, "mapper": {"pve-vm--100--disk--0"}}
			done := fakeTarget(t, lvs)
			addVolume(t, "pve", "vm-100-disk-0") // a disk of a VM here
			if err := os.WriteFile(filepath.Join(devDir, "sdz1"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			lay := &repo.SystemLayout{Disks: disk(c.vg), VGs: []repo.SystemVG{{Name: c.vg, Config: vgText(c.vg, map[string]uint64{"x": 5})}}, FileSystems: []repo.SystemFS{root}}
			if swap {
				lay.Swap = []repo.SystemFS{{Device: c.device, Type: "swap"}}
			} else {
				lay.FileSystems = append(lay.FileSystems, repo.SystemFS{Device: c.device, Type: "ext4", MountPoint: "/x"})
			}
			_, err := restoreLayout(t, lay, "", "sdb")
			if (err != nil) != c.fails {
				t.Errorf("%s (swap %v): %v", name, swap, err)
			}
			for _, d := range *done {
				if d != "mkfs.ext4 sdb1" && d != "mount sdb1" {
					t.Errorf("%s (swap %v): %s", name, swap, d)
				}
			}
		}
	}
}

// The root file system on a volume of a disk that is not restored: refused
// before anything is written.
func TestRootVolumeOnAnotherDisk(t *testing.T) {
	done := fakeTarget(t, nil)
	lay := &repo.SystemLayout{Disks: []repo.SystemDisk{{Name: "sda", Partitions: []repo.SystemPartition{part(1, "lvm", "sys")}}, {Name: "sdb", Partitions: []repo.SystemPartition{part(1, "fs", "")}}},
		VGs:         []repo.SystemVG{{Name: "sys"}},
		FileSystems: []repo.SystemFS{{Device: "sys/root", Type: "ext4", MountPoint: "/"}, {Device: "sdb1", Type: "ext4", MountPoint: "/srv"}}}
	if _, err := restoreLayout(t, lay, "sdb", "sdc"); err == nil || !strings.Contains(err.Error(), "not on the disk sdb") || len(*done) != 0 {
		t.Errorf("%v, %q", err, *done)
	}
}
