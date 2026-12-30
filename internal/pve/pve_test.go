package pve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

const qemuConf = `agent: enabled=1
boot: order=scsi0
ide2: local-lvm:vm-100-cloudinit,media=cdrom
ide0: local:iso/debian.iso,media=cdrom
memory: 1024
name: deb-vm
net0: virtio=BC:24:11:DB:BB:E9,bridge=vmbr0
parent: before-upgrade
scsi0: local-lvm:vm-100-disk-0,size=8G
scsi1: local-lvm:vm-100-disk-1,backup=0,size=100G
scsi2: /dev/disk/by-id/ata-XYZ,size=500G
efidisk0: local-lvm:vm-100-disk-2,efitype=4m,size=4M
vmgenid: ec511402-8209-41e2-a98a-f6812a0942a4

[before-upgrade]
scsi0: local-lvm:vm-100-disk-0,size=4G
snaptime: 1790000000

[backupzit_1790000001]
snaptime: 1790000001
`

func TestConfigDisks(t *testing.T) {
	disks, skipped := configDisks("qemu", qemuConf)
	var keys []string
	for _, d := range disks {
		keys = append(keys, d.Key)
	}
	if got := strings.Join(keys, ","); got != "ide2,scsi0,efidisk0" {
		t.Fatalf("disks = %s", got)
	}
	if !disks[0].CloudInit || disks[1].CloudInit {
		t.Fatalf("cloud-init detection wrong: %+v", disks)
	}
	if len(skipped) != 2 || !strings.Contains(skipped[0], "backup=0") || !strings.Contains(skipped[1], "device") {
		t.Fatalf("skipped = %q", skipped)
	}
	if n := snapshotNames(qemuConf); len(n) != 2 || n[1] != "backupzit_1790000001" {
		t.Fatalf("snapshots = %v", n)
	}
	clean := cleanConfig(qemuConf)
	if strings.Contains(clean, "parent:") || strings.Contains(clean, "snaptime") || !strings.Contains(clean, "scsi0: local-lvm:vm-100-disk-0,size=8G") {
		t.Fatalf("cleanConfig:\n%s", clean)
	}

	lxc := "arch: amd64\nhostname: ct\nrootfs: local-lvm:vm-200-disk-0,size=4G\nmp0: local-lvm:vm-200-disk-1,mp=/data,size=10G\nmp1: /mnt/host,mp=/host\n"
	disks, skipped = configDisks("lxc", lxc)
	if len(disks) != 2 || disks[1].Key != "mp0" || len(skipped) != 1 {
		t.Fatalf("lxc disks %+v skipped %v", disks, skipped)
	}
}

func TestParseStorage(t *testing.T) {
	st := parseStorage("dir: local\n\tpath /var/lib/vz\n\tcontent iso,vztmpl,backup\n\nlvmthin: local-lvm\n\tthinpool data\n\tvgname pve\n\tcontent rootdir,images\n\nzfspool: tank\n\tpool tank/data\n\tcontent images\n\tnodes pve2\n")
	if st["local-lvm"].Type != "lvmthin" || st["local-lvm"].Props["vgname"] != "pve" || !st["local-lvm"].has("images") {
		t.Fatalf("local-lvm: %+v", st["local-lvm"])
	}
	if st["local"].has("images") {
		t.Fatal("local has no images")
	}
	if st["tank"].usable("pve") || !st["tank"].usable("pve2") {
		t.Fatal("nodes restriction ignored")
	}
	if !snapshotCapable(st["local-lvm"], "vm-100-disk-0") || snapshotCapable(st["local"], "100/vm-100-disk-0.raw") ||
		!snapshotCapable(st["local"], "100/vm-100-disk-0.qcow2") || !snapshotCapable(st["tank"], "subvol-200-disk-0") {
		t.Fatal("snapshotCapable wrong")
	}
}

func TestSizes(t *testing.T) {
	for in, want := range map[string]uint64{"8G": 8 << 30, "4M": 4 << 20, "512": 512, "1.5G": 3 << 29, "2T": 2 << 40} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v", in, got, err)
		}
	}
	for in, want := range map[uint64]string{8 << 30: "8G", 4 << 20: "4M", 1536 << 20: "1536M", 1000: "1000"} {
		if got := formatSize(in); got != want {
			t.Errorf("formatSize(%d) = %s", in, got)
		}
	}
}

func TestRestoreConfig(t *testing.T) {
	g := &repo.Guest{Type: "qemu", VMID: 100, Config: cleanConfig(qemuConf), Disks: []repo.GuestDisk{
		{Key: "scsi0", Volume: "local-lvm:vm-100-disk-0", Storage: "local-lvm", Size: 8 << 30},
		{Key: "efidisk0", Volume: "local-lvm:vm-100-disk-2", Storage: "local-lvm", Size: 4 << 20},
	}}
	conf, ci, notes := restoreConfig(g, map[string]string{"scsi0": "ceph:vm-150-disk-0", "efidisk0": "ceph:vm-150-disk-1"}, "copy", true, hostRule{keep: true})
	for _, want := range []string{"scsi0: ceph:vm-150-disk-0,size=8G\n", "efidisk0: ceph:vm-150-disk-1,efitype=4m,size=4M\n", "name: copy\n", "ide0: local:iso/debian.iso,media=cdrom\n"} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q:\n%s", want, conf)
		}
	}
	for _, bad := range []string{"BC:24:11:DB:BB:E9", "ec511402", "vm-100-disk-1", "ata-XYZ", "cloudinit"} {
		if strings.Contains(conf, bad) {
			t.Errorf("config still contains %q:\n%s", bad, conf)
		}
	}
	if ci["ide2"] != "local-lvm" {
		t.Errorf("cloud-init drives = %v", ci)
	}
	if len(notes) != 2 {
		t.Errorf("notes = %v", notes)
	}
	// Unused disks, the snapshot parent and snapshot sections belong to the
	// original: deleting the copy must never delete the original's volumes.
	g2 := *g
	g2.Config = "name: deb-vm\nscsi0: local-lvm:vm-100-disk-0,size=8G\nunused0: local-lvm:vm-100-disk-9\nparent: before-update\n\n[before-update]\nscsi0: local-lvm:vm-100-disk-0,size=8G\nunused1: local-lvm:vm-100-disk-8\n"
	conf, _, _ = restoreConfig(&g2, map[string]string{"scsi0": "local-lvm:vm-150-disk-0"}, "", true, hostRule{keep: true})
	for _, bad := range []string{"unused", "parent", "[before-update]", "vm-100-disk"} {
		if strings.Contains(conf, bad) {
			t.Errorf("config of the copy contains %q:\n%s", bad, conf)
		}
	}
	// Restoring in place keeps MAC addresses.
	conf, _, _ = restoreConfig(g, map[string]string{"scsi0": "local-lvm:vm-100-disk-0", "efidisk0": "local-lvm:vm-100-disk-1"}, "", false, hostRule{keep: true})
	if !strings.Contains(conf, "virtio=BC:24:11:DB:BB:E9,bridge=vmbr0") || !strings.Contains(conf, "name: deb-vm") {
		t.Errorf("in-place restore changed identity:\n%s", conf)
	}
}

func TestBootTestConfig(t *testing.T) {
	if !hasGuestAgent("agent: 1\nname: x\n") || !hasGuestAgent("agent: enabled=1,fstrim_cloned_disks=1\n") || hasGuestAgent("agent: 0\n") || hasGuestAgent("name: x\n[snap]\nagent: 1\n") {
		t.Error("hasGuestAgent wrong")
	}
	got, left := isolateConfig("name: x\nonboot: 1\nnet0: virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0\nnet1: e1000=AA:BB:CC:DD:EE:00,bridge=vmbr1,link_down=1\n")
	want := "name: x\nnet0: virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0,link_down=1\nnet1: e1000=AA:BB:CC:DD:EE:00,bridge=vmbr1,link_down=1\n"
	if got != want || len(left) != 0 {
		t.Errorf("isolateConfig:\n%s %v", got, left)
	}
	// A9: settings that reach outside the VM are left out (also in
	// snapshot sections); a serial port that is a socket stays.
	got, left = isolateConfig("name: x\nhookscript: local:snippets/hook.pl\nargs: -netdev user,id=n9 -device e1000,netdev=n9\n" +
		"hostpci0: 0000:01:00.0,pcie=1\nusb0: host=1234:5678\nserial0: socket\nserial1: /dev/ttyS0\nparallel0: /dev/parport0\n" +
		"virtiofs0: share1\nnet0: virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0\n[snap1]\nargs: -foo\nhostpci0: 0000:02:00.0\n")
	want = "name: x\nserial0: socket\nnet0: virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0,link_down=1\n[snap1]\n"
	wantLeft := "hookscript,args,hostpci0,usb0,serial1,parallel0,virtiofs0"
	if got != want || strings.Join(left, ",") != wantLeft {
		t.Errorf("isolateConfig with host settings:\n%s\nleft out %v", got, left)
	}
}

// The instant recovery storage is not offered for restores and replicas.
func TestInventorySkipsInstantStorage(t *testing.T) {
	oldDir, oldCmd := ConfigDir, command
	defer func() { ConfigDir, command = oldDir, oldCmd }()
	ConfigDir = t.TempDir()
	cfg := "dir: local\n\tpath /var/lib/vz\n\tcontent iso,images,rootdir\n\n" +
		"lvmthin: local-lvm\n\tthinpool data\n\tvgname pve\n\tcontent rootdir,images\n\n" +
		"zfspool: local-zfs\n\tpool rpool/data\n\tcontent rootdir\n\n" +
		"dir: " + InstantStorage + "\n\tpath /var/lib/backupzit-instant\n\tcontent images\n"
	if err := os.WriteFile(filepath.Join(ConfigDir, "storage.cfg"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "pvesh" {
			return []byte("[]"), nil
		}
		return nil, errors.New("not here")
	}
	inv, err := GetInventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(inv.Storage, ",") != "local,local-lvm,local-zfs" {
		t.Errorf("storages %v", inv.Storage)
	}
	// The restore form offers each guest the storages it can go to.
	want := []StorageInfo{{ID: "local", Type: "dir", VMs: true, Containers: true}, {ID: "local-lvm", Type: "lvmthin", VMs: true, Containers: true},
		{ID: "local-zfs", Type: "zfspool", Containers: true}}
	if fmt.Sprint(inv.StorageInfo) != fmt.Sprint(want) {
		t.Errorf("storage info %+v", inv.StorageInfo)
	}
}
