package vmspec

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// A Windows 11 VM on Proxmox VE 8 as cleanConfig stores it: OVMF with
// pre-enrolled keys, TPM, boot from sata1 before scsi0, a cloud-init drive,
// a CD-ROM and a disk excluded with backup=0.
const pveWin11 = `agent: enabled=1
balloon: 2048
bios: ovmf
boot: order=sata1;ide0;net0;scsi0
cores: 4
cpu: x86-64-v2-AES
efidisk0: local-lvm:vm-120-disk-0,efitype=4m,pre-enrolled-keys=1,size=4M
ide0: local:iso/Win11_24H2.iso,media=cdrom,size=5683264K
ide2: local-lvm:vm-120-cloudinit,media=cdrom
machine: pc-q35-9.0
memory: 8192
meta: creation-qemu=9.0.2,ctime=1790000000
name: win11-desk
net0: e1000e=BC:24:11:4A:5B:6C,bridge=vmbr0,firewall=1
net1: virtio=bc:24:11:00:00:01,bridge=vmbr1,tag=20
numa: 0
ostype: win11
sata1: local-lvm:vm-120-disk-1,size=64G
scsi0: local-lvm:vm-120-disk-2,size=200G
scsi1: local-lvm:vm-120-disk-3,backup=0,size=1T
scsihw: virtio-scsi-single
smbios1: uuid=0f6f1c5e-9a3e-4b8e-9c2b-1d2e3f405060
sockets: 2
tpmstate0: local-lvm:vm-120-disk-4,size=4M,version=v2.0
vmgenid: ec511402-8209-41e2-a98a-f6812a0942a4
`

// A Debian VM with SeaBIOS, the legacy bootdisk key, VirtIO block disks and
// a passed-through PCI device.
const pveDebian = `bootdisk: virtio1
cores: 2
hostpci0: 0000:01:00.0,pcie=1
memory: current=2048
name: deb-db
net0: virtio=BC:24:11:DB:BB:E9,bridge=vmbr0
ostype: l26
virtio0: ceph:vm-130-disk-0,size=32G
virtio1: ceph:vm-130-disk-1,size=8G
vcpus: 1
`

func gib(n uint64) uint64 { return n << 30 }

func hvConfigJSON(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func vmwConfigJSON(t *testing.T, vm map[string]any, vmx string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"vm": vm, "vmx": vmx, "host": "esx1.lab"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func diskKeys(s Spec) string {
	var k []string
	for _, d := range s.Disks {
		k = append(k, d.Key)
	}
	return strings.Join(k, ",")
}

func macs(s Spec) string {
	var k []string
	for _, n := range s.NICs {
		k = append(k, n.MAC)
	}
	return strings.Join(k, ",")
}

func hasNote(s Spec, sub string) bool {
	for _, n := range s.Notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

func TestFromGuest(t *testing.T) {
	type want struct {
		sockets, cores, mem int
		fw                  string
		sb, tpm             bool
		os, hint            string
		disks               string
		images              []int
		macs                string
		notes               []string
	}
	cases := []struct {
		name string
		g    repo.Guest
		want want
	}{
		{
			name: "proxmox windows 11 uefi tpm boot order",
			g: repo.Guest{Platform: "proxmox", Type: "qemu", VMID: 120, Name: "win11-desk", Config: pveWin11,
				Disks: []repo.GuestDisk{
					{Key: "efidisk0", Size: 4 << 20, Image: 0},
					{Key: "sata1", Size: gib(64), Image: 1},
					{Key: "scsi0", Size: gib(200), Image: 2},
					{Key: "tpmstate0", Size: 4 << 20, Image: 3},
				}},
			want: want{sockets: 2, cores: 4, mem: 8192, fw: UEFI, sb: true, tpm: true, os: OSWindows, hint: "win11",
				disks: "sata1,scsi0", images: []int{1, 2}, macs: "BC:24:11:4A:5B:6C,BC:24:11:00:00:01",
				notes: []string{"ballooned memory (2048–8192 MB)", "TPM", "disk scsi1 was not in the backup", "cloud-init"}},
		},
		{
			name: "proxmox debian seabios bootdisk virtio",
			g: repo.Guest{Platform: "proxmox", Type: "qemu", VMID: 130, Name: "deb-db", Config: pveDebian,
				Disks: []repo.GuestDisk{
					{Key: "virtio0", Size: gib(32), Image: 0},
					{Key: "virtio1", Size: gib(8), Image: 1},
				}},
			want: want{sockets: 1, cores: 2, mem: 2048, fw: BIOS, os: OSLinux, hint: "l26",
				disks: "virtio1,virtio0", images: []int{1, 0}, macs: "BC:24:11:DB:BB:E9",
				notes: []string{"1 of its 2 vCPUs", "passed-through devices are left out: hostpci0"}},
		},
		{
			name: "hyperv gen2 windows secure boot dynamic memory tpm",
			g: repo.Guest{Platform: "hyperv", Type: "vm", Name: "DC01", Config: hvConfigJSON(t, map[string]any{
				"id": "5c1e4a7e-0000-4000-8000-000000000001", "name": "DC01", "state": "Running", "generation": 2, "version": "11.0",
				"cpu": 4, "memory": 4 << 30, "dynamic": true, "memmin": 512 << 20, "memmax": 16 << 30,
				"secureboot": "On", "template": "MicrosoftWindows", "tpm": true, "gueststate": "ab12",
				"nics":  []map[string]any{{"switch": "External", "mac": "00155D0A0B0C", "dynamicmac": true, "vlan": 0}},
				"disks": []map[string]any{{"type": "SCSI", "num": 0, "loc": 1, "path": `D:\VMs\DC01\data.vhdx`}, {"type": "SCSI", "num": 0, "loc": 0, "path": `D:\VMs\DC01\os.vhdx`}},
			}), Disks: []repo.GuestDisk{
				{Key: "scsi0:1", Size: gib(100), Image: 0},
				{Key: "scsi0:0", Size: gib(80), Image: 1},
			}},
			want: want{sockets: 1, cores: 4, mem: 16384, fw: UEFI, sb: true, tpm: true, os: OSWindows,
				disks: "scsi0:0,scsi0:1", images: []int{1, 0}, macs: "00:15:5D:0A:0B:0C",
				notes: []string{"dynamic memory (startup 4096 MB, maximum 16384 MB) becomes a fixed 16384 MB", "TPM"}},
		},
		{
			name: "hyperv gen1 ide boot excluded data disk unbounded dynamic memory",
			g: repo.Guest{Platform: "hyperv", Type: "vm", Name: "legacy-app", Config: hvConfigJSON(t, map[string]any{
				"generation": 1, "cpu": 2, "memory": 2 << 30, "dynamic": true, "memmax": uint64(1) << 40, "secureboot": "", "tpm": false,
				"nics": []map[string]any{{"mac": "000000000000"}, {"mac": "00155D010203"}},
			}), Disks: []repo.GuestDisk{
				{Key: "scsi0:0", Size: gib(500), Image: 0},
				{Key: "ide0:1", Size: gib(10), Image: 1},
				{Key: "ide0:0", Size: gib(40), Image: 2},
			}, ExcludedDisks: []repo.ExcludedDisk{{Key: "scsi0:1", Path: `E:\big.vhdx`}}},
			want: want{sockets: 1, cores: 2, mem: 2048, fw: BIOS, os: OSOther,
				disks: "ide0:0,ide0:1,scsi0:0", images: []int{2, 1, 0}, macs: ",00:15:5D:01:02:03",
				notes: []string{"without a set maximum becomes a fixed 2048 MB", "disk scsi0:1 was not in the backup (excluded by the job)"}},
		},
		{
			name: "hyperv gen2 linux uefi ca secure boot",
			g: repo.Guest{Platform: "hyperv", Type: "vm", Name: "ubu", Config: hvConfigJSON(t, map[string]any{
				"generation": 2, "cpu": 1, "memory": 1 << 30, "secureboot": "On", "template": "MicrosoftUEFICertificateAuthority",
			}), Disks: []repo.GuestDisk{{Key: "scsi0:0", Size: gib(20), Image: 0}}},
			want: want{sockets: 1, cores: 1, mem: 1024, fw: UEFI, sb: true, os: OSLinux, disks: "scsi0:0", images: []int{0}},
		},
		{
			name: "hyperv gen2 secure boot off template does not tell the os",
			g: repo.Guest{Platform: "hyperv", Type: "vm", Name: "x", Config: hvConfigJSON(t, map[string]any{
				"generation": 2, "cpu": 2, "memory": 2 << 30, "secureboot": "Off", "template": "MicrosoftWindows",
			}), Disks: []repo.GuestDisk{{Key: "scsi0:0", Size: gib(20), Image: 0}}},
			want: want{sockets: 1, cores: 2, mem: 2048, fw: UEFI, os: OSOther, disks: "scsi0:0", images: []int{0}},
		},
		{
			name: "vmware windows server efi secure boot vtpm cores per socket",
			g: repo.Guest{Platform: "vmware", Type: "vm", Name: "SQL01", Config: vmwConfigJSON(t, map[string]any{
				"uuid": "5009a1b2-0000-0000-0000-000000000001", "name": "SQL01", "guest_id": "windows2019srv_64Guest", "cpus": 8, "memory_mb": 32768,
				"firmware": "efi", "snapshots": true,
				"nics": []map[string]any{{"label": "Network adapter 1", "network": "VM Network", "mac": "00:50:56:9a:01:02", "type": "vmxnet3"}},
			}, `.encoding = "UTF-8"
config.version = "8"
virtualHW.version = "19"
numvcpus = "8"
cpuid.coresPerSocket = "4"
memSize = "32768"
firmware = "efi"
uefi.secureBoot.enabled = "TRUE"
vtpm.present = "TRUE"
guestOS = "windows2019srv-64"
scsi0.present = "TRUE"
scsi0.virtualDev = "lsisas1068"
scsi0:0.fileName = "SQL01.vmdk"
scsi0:1.fileName = "SQL01_1.vmdk"
nvme0:0.fileName = "SQL01_2.vmdk"
ethernet0.present = "TRUE"
ethernet0.virtualDev = "vmxnet3"
ethernet0.addressType = "vpx"
ethernet0.generatedAddress = "00:50:56:9a:01:02"
`), Disks: []repo.GuestDisk{
				{Key: "nvme0:0", Size: gib(50), Image: 0},
				{Key: "scsi0:1", Size: gib(500), Image: 1},
				{Key: "scsi0:0", Size: gib(90), Image: 2},
			}},
			want: want{sockets: 2, cores: 4, mem: 32768, fw: UEFI, sb: true, tpm: true, os: OSWindows, hint: "windows2019srv-64",
				// UEFI: NVMe before SCSI (no boot order in the VMX).
				disks: "nvme0:0,scsi0:0,scsi0:1", images: []int{0, 2, 1}, macs: "00:50:56:9A:01:02",
				notes: []string{"TPM", "snapshots are not carried"}},
		},
		{
			name: "vmware linux bios hddOrder independent disk and vmx macs",
			g: repo.Guest{Platform: "vmware", Type: "vm", Name: "web", Config: vmwConfigJSON(t, map[string]any{
				"name": "web", "guest_id": "ubuntu64Guest", "cpus": 2, "memory_mb": 4096, "firmware": "bios",
			}, `numvcpus = "2"
memSize = "4096"
guestOS = "ubuntu-64"
bios.hddOrder = "scsi0:1"
bios.bootOrder = "hdd,cdrom"
ethernet0.present = "TRUE"
ethernet0.addressType = "static"
ethernet0.address = "00:50:56:00:00:0A"
ethernet1.present = "FALSE"
ethernet1.generatedAddress = "00:0c:29:aa:bb:cc"
ethernet2.present = "TRUE"
ethernet2.generatedAddress = "00:0c:29:aa:bb:cd"
`), Disks: []repo.GuestDisk{
				{Key: "scsi0:0", Size: gib(16), Image: 0},
				{Key: "scsi0:1", Size: gib(30), Image: 1},
			}, ExcludedDisks: []repo.ExcludedDisk{{Key: "scsi0:2", Path: "[ds1] web/web_2.vmdk", Reason: "independent"}}},
			want: want{sockets: 2, cores: 1, mem: 4096, fw: BIOS, os: OSLinux, hint: "ubuntu-64",
				disks: "scsi0:1,scsi0:0", images: []int{1, 0}, macs: "00:50:56:00:00:0A,00:0C:29:AA:BB:CD",
				notes: []string{"disk scsi0:2 was not in the backup (an independent disk"}},
		},
		{
			name: "vmware bios without hddOrder keeps bus order, nvme last",
			g: repo.Guest{Platform: "vmware", Type: "vm", Name: "b", Config: vmwConfigJSON(t, map[string]any{
				"name": "b", "guest_id": "otherGuest64", "cpus": 1, "memory_mb": 1024, "firmware": "bios",
			}, "numvcpus = \"1\"\n"), Disks: []repo.GuestDisk{
				{Key: "nvme0:0", Size: gib(10), Image: 0},
				{Key: "sata0:0", Size: gib(10), Image: 1},
			}},
			want: want{sockets: 1, cores: 1, mem: 1024, fw: BIOS, os: OSOther, hint: "otherGuest64",
				disks: "sata0:0,nvme0:0", images: []int{1, 0}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := FromGuest(c.g)
			if err != nil {
				t.Fatal(err)
			}
			w := c.want
			if s.Platform != c.g.Platform || s.Name != c.g.Name {
				t.Errorf("platform/name = %s/%s", s.Platform, s.Name)
			}
			if s.Sockets != w.sockets || s.Cores != w.cores || s.MemoryMB != w.mem {
				t.Errorf("cpu/mem = %d×%d %d MB, want %d×%d %d MB", s.Sockets, s.Cores, s.MemoryMB, w.sockets, w.cores, w.mem)
			}
			if s.Firmware != w.fw || s.SecureBoot != w.sb || s.TPM != w.tpm {
				t.Errorf("firmware = %s sb=%v tpm=%v, want %s sb=%v tpm=%v", s.Firmware, s.SecureBoot, s.TPM, w.fw, w.sb, w.tpm)
			}
			if s.OS != w.os || s.OSHint != w.hint {
				t.Errorf("os = %s (%s), want %s (%s)", s.OS, s.OSHint, w.os, w.hint)
			}
			if got := diskKeys(s); got != w.disks {
				t.Errorf("disks = %s, want %s", got, w.disks)
			}
			for i, d := range s.Disks {
				if i < len(w.images) && d.Image != w.images[i] {
					t.Errorf("disk %s image = %d, want %d", d.Key, d.Image, w.images[i])
				}
				if d.Size == 0 {
					t.Errorf("disk %s without size", d.Key)
				}
			}
			if got := macs(s); got != w.macs {
				t.Errorf("macs = %q, want %q", got, w.macs)
			}
			for _, n := range w.notes {
				if !hasNote(s, n) {
					t.Errorf("no note with %q in %q", n, s.Notes)
				}
			}
		})
	}
}

func TestFromGuestRefuses(t *testing.T) {
	disk := []repo.GuestDisk{{Key: "scsi0", Size: gib(8), Image: 0}}
	cases := []struct {
		name    string
		g       repo.Guest
		convErr bool // errors.Is ErrNotConvertible
		sub     string
	}{
		{"lxc", repo.Guest{Platform: "proxmox", Type: "lxc", Config: "rootfs: local-lvm:vm-200-disk-0,size=4G\n",
			Disks: []repo.GuestDisk{{Key: "rootfs", Image: -1, Path: "lxc/200/rootfs"}}}, true, "container"},
		{"no images", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "memory: 1024\nscsi0: x:vm-1-disk-0,size=8G\n"}, true, "no disk image"},
		{"only efidisk", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "bios: ovmf\nmemory: 1024\nefidisk0: x:vm-1-disk-0,size=4M\n",
			Disks: []repo.GuestDisk{{Key: "efidisk0", Size: 4 << 20, Image: 0}}}, true, "no disk image"},
		{"unknown platform", repo.Guest{Platform: "xen", Type: "vm", Disks: disk}, true, "unknown platform"},
		{"huge config", repo.Guest{Platform: "proxmox", Type: "qemu", Config: strings.Repeat("x", maxConfig+1), Disks: disk}, false, "too large"},
		{"bad sockets", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "sockets: 1000\ncores: 8\nmemory: 1024\nscsi0: x:d,size=8G\n", Disks: disk}, false, "CPU count"},
		{"bad cores text", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "cores: lots\nmemory: 1024\nscsi0: x:d,size=8G\n", Disks: disk}, false, "cores"},
		{"bad memory", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "memory: 99999999999\nscsi0: x:d,size=8G\n", Disks: disk}, false, "memory"},
		{"zero disk size", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "memory: 1024\nscsi0: x:d,size=8G\n",
			Disks: []repo.GuestDisk{{Key: "scsi0", Size: 0, Image: 0}}}, false, "invalid size"},
		{"shared image", repo.Guest{Platform: "proxmox", Type: "qemu", Config: "memory: 1024\nscsi0: x:d,size=8G\nscsi1: x:e,size=8G\n",
			Disks: []repo.GuestDisk{{Key: "scsi0", Size: gib(8), Image: 0}, {Key: "scsi1", Size: gib(8), Image: 0}}}, false, "image reference"},
		{"hyperv bad json", repo.Guest{Platform: "hyperv", Type: "vm", Config: "{", Disks: disk}, false, "Hyper-V configuration"},
		{"hyperv generation 3", repo.Guest{Platform: "hyperv", Type: "vm", Config: `{"generation":3,"cpu":1,"memory":1073741824}`, Disks: disk}, false, "generation 3"},
		{"hyperv too many nics", repo.Guest{Platform: "hyperv", Type: "vm",
			Config: `{"generation":2,"cpu":1,"memory":1073741824,"nics":[` + strings.TrimSuffix(strings.Repeat(`{"mac":"00155D000001"},`, maxNICs+1), ",") + `]}`, Disks: disk}, false, "network adapters"},
		{"hyperv cpu count", repo.Guest{Platform: "hyperv", Type: "vm", Config: `{"generation":2,"cpu":100000,"memory":1073741824}`, Disks: disk}, false, "CPU count"},
		{"vmware bad json", repo.Guest{Platform: "vmware", Type: "vm", Config: "nope", Disks: disk}, false, "VMware configuration"},
		{"vmware vcpus", repo.Guest{Platform: "vmware", Type: "vm", Config: `{"vm":{"cpus":5000,"memory_mb":1024},"vmx":""}`, Disks: disk}, false, "vCPUs"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := FromGuest(c.g)
			if err == nil {
				t.Fatal("no error")
			}
			if errors.Is(err, ErrNotConvertible) != c.convErr {
				t.Errorf("errors.Is(ErrNotConvertible) = %v: %v", !c.convErr, err)
			}
			if !strings.Contains(err.Error(), c.sub) {
				t.Errorf("error %q does not contain %q", err, c.sub)
			}
		})
	}
}

func TestFromGuestTooManyDisks(t *testing.T) {
	var conf strings.Builder
	conf.WriteString("memory: 1024\n")
	var disks []repo.GuestDisk
	for i := 0; i < maxDisks+1; i++ {
		k := "scsi" + strconv.Itoa(i)
		conf.WriteString(k + ": x:vm-1-disk-" + strconv.Itoa(i) + ",size=1G\n")
		disks = append(disks, repo.GuestDisk{Key: k, Size: gib(1), Image: i})
	}
	_, err := FromGuest(repo.Guest{Platform: "proxmox", Type: "qemu", Config: conf.String(), Disks: disks})
	if err == nil || !strings.Contains(err.Error(), "disks") {
		t.Fatalf("err = %v", err)
	}
}

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{
		"BC:24:11:DB:BB:E9":       "BC:24:11:DB:BB:E9",
		"bc-24-11-db-bb-e9":       "BC:24:11:DB:BB:E9",
		"00155D0A0B0C":            "00:15:5D:0A:0B:0C",
		"0050.569a.0102":          "00:50:56:9A:01:02",
		"000000000000":            "",
		"01:00:5E:00:00:01":       "", // multicast
		"FF:FF:FF:FF:FF:FF":       "",
		"BC:24:11:DB:BB":          "",
		"BC:24:11:DB:BB:ZZ":       "",
		"BC:24:11:DB:BB:E9;rm -r": "",
		"":                        "",
	} {
		if got := NormalizeMAC(in); got != want {
			t.Errorf("NormalizeMAC(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanName(t *testing.T) {
	s, err := FromGuest(repo.Guest{Platform: "proxmox", Type: "qemu", Name: "evil\u202e\nname" + strings.Repeat("x", 300),
		Config: "memory: 1024\nscsi0: x:d,size=8G\n", Disks: []repo.GuestDisk{{Key: "scsi0", Size: gib(8), Image: 0}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(s.Name, "\n\u202e") || len([]rune(s.Name)) != maxNameLen {
		t.Fatalf("name = %q", s.Name)
	}
}
