package pve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// specEnv is a fake Proxmox VE node for RestoreSpec: storage.cfg, bridges,
// a guest list and the qm/pvesm/pvesh calls.
type specEnv struct {
	calls    []string
	writes   []string // volumes written
	guests   string   // JSON of /cluster/resources
	failOn   string   // a call prefix that fails
	failMsg  string   // the command's message for failOn, like command reports it
	writeErr error
	nextID   string
	nextIDs  []string // answered first, one per call
	allocN   int
}

func newSpecEnv(t *testing.T) *specEnv {
	t.Helper()
	oldDir, oldCmd, oldLocks, oldWrite, oldNet := ConfigDir, command, vmlock.Dir, writeDiskFn, netDir
	t.Cleanup(func() {
		ConfigDir, command, vmlock.Dir, writeDiskFn, netDir = oldDir, oldCmd, oldLocks, oldWrite, oldNet
	})
	ConfigDir, vmlock.Dir, netDir = t.TempDir(), t.TempDir(), t.TempDir()
	cfg := "dir: local\n\tpath /var/lib/vz\n\tcontent iso,vztmpl\n\nlvmthin: local-lvm\n\tthinpool data\n\tvgname pve\n\tcontent images,rootdir\n\nzfspool: tank\n\tpool tank\n\tcontent images\n"
	if err := os.WriteFile(filepath.Join(ConfigDir, "storage.cfg"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"vmbr0", "vmbr1"} {
		if err := os.Mkdir(filepath.Join(netDir, b), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e := &specEnv{guests: fmt.Sprintf(`[{"vmid":100,"name":"web","type":"qemu","node":%q,"status":"running"}]`, LocalNode()), nextID: "105"}
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		c := strings.TrimSpace(name + " " + strings.Join(args, " "))
		switch {
		case strings.HasPrefix(c, "pvesh get /cluster/resources"):
			return []byte(e.guests), nil
		case c == "pvesh get /cluster/nextid":
			if len(e.nextIDs) > 0 {
				id := e.nextIDs[0]
				e.nextIDs = e.nextIDs[1:]
				return []byte(`"` + id + `"`), nil
			}
			return []byte(`"` + e.nextID + `"`), nil
		case c == "pveversion":
			return []byte("pve-manager/9.2.21"), nil
		case strings.HasPrefix(c, "pvesm status --storage"):
			return []byte("Name Type Status Total Used Available %\n" + args[2] + " lvmthin active 354275328 227763608 126511719 64.29%\n"), nil
		}
		e.calls = append(e.calls, c)
		if e.failOn != "" && strings.HasPrefix(c, e.failOn) {
			if e.failMsg != "" {
				return nil, fmt.Errorf("%s: exit status 255: %s", c, e.failMsg)
			}
			return nil, errors.New("failed")
		}
		if strings.HasPrefix(c, "pvesm alloc") {
			e.allocN++
			return []byte(fmt.Sprintf("successfully created '%s:vm-%s-disk-%d'", args[1], args[2], e.allocN)), nil
		}
		return nil, nil
	}
	writeDiskFn = func(_ context.Context, _ *repo.Repository, _ *repo.Snapshot, d repo.GuestDisk, _ storage, volid string, progress func(uint64)) error {
		e.writes = append(e.writes, fmt.Sprintf("%s=%d", volid, d.Image))
		progress(d.Size)
		return e.writeErr
	}
	return e
}

// call returns the first recorded call with this prefix.
func (e *specEnv) call(prefix string) string {
	for _, c := range e.calls {
		if strings.HasPrefix(c, prefix) {
			return c
		}
	}
	return ""
}

func specSnapshot(n int) *repo.Snapshot {
	sn := &repo.Snapshot{}
	for i := 0; i < n; i++ {
		sn.Images = append(sn.Images, repo.DiskImage{Size: 1 << 30, Partitions: []repo.PartitionImage{{Length: 1 << 30, Included: true}}})
	}
	return sn
}

func baseSpec() vmspec.Spec {
	return vmspec.Spec{Platform: vmspec.HyperV, Name: "SQL Server_01", Sockets: 1, Cores: 4, MemoryMB: 8192, Firmware: vmspec.BIOS,
		OS: vmspec.OSWindows, Disks: []vmspec.Disk{{Image: 0, Size: 1 << 30, Key: "sql.vhdx"}}, NICs: []vmspec.NIC{{MAC: "00155D010203"}}}
}

func TestRestoreSpec(t *testing.T) {
	for _, tc := range []struct {
		name    string
		spec    func(*vmspec.Spec)
		opts    SpecOptions
		images  int
		want    []string // substrings of the qm create call
		notWant []string
		set     string // the qm set call
		notes   []string
	}{
		{name: "BIOS Windows defaults", images: 1,
			want:    []string{"qm create 105 --name SQL-Server-01 --sockets 1 --cores 4 --memory 8192 --balloon 0 --ostype win10 --bios seabios", "--net0 e1000e,bridge=vmbr0", "--cpu x86-64-v2-AES"},
			notWant: []string{"--machine", "--efidisk0", "--tpmstate0", "--scsihw", "00:15:5D"},
			set:     "qm set 105 --sata0 local-lvm:vm-105-disk-1 --boot order=sata0",
			notes:   []string{`"SQL Server_01" is not valid on Proxmox VE and became "SQL-Server-01"`}},
		{name: "UEFI without Secure Boot", images: 1, spec: func(s *vmspec.Spec) { s.Firmware = vmspec.UEFI },
			want: []string{"--bios ovmf --machine q35 --efidisk0 local-lvm:1,efitype=4m,pre-enrolled-keys=0"}},
		{name: "UEFI Secure Boot TPM Windows 11", images: 1,
			spec: func(s *vmspec.Spec) {
				s.Firmware, s.SecureBoot, s.TPM, s.OSHint = vmspec.UEFI, true, true, "windows11_64Guest"
			},
			want:  []string{"--ostype win11", "--efidisk0 local-lvm:1,efitype=4m,pre-enrolled-keys=1", "--tpmstate0 local-lvm:1,version=v2.0"},
			notes: []string{"new, empty TPM"}},
		{name: "Linux on SCSI and VirtIO, other storage and bridge, own ID and name", images: 1,
			spec:  func(s *vmspec.Spec) { s.OS, s.Sockets, s.Cores = vmspec.OSLinux, 2, 2; s.Firmware = vmspec.UEFI },
			opts:  SpecOptions{NewVMID: 300, Name: "db1.lab", Storage: "tank", Network: "vmbr1", Controller: "scsi", NICModel: "virtio"},
			want:  []string{"qm create 300 --name db1.lab --sockets 2 --cores 2", "--ostype l26", "--efidisk0 tank:1,", "--scsihw virtio-scsi-pci", "--net0 virtio,bridge=vmbr1"},
			set:   "qm set 300 --scsi0 tank:vm-300-disk-1 --boot order=scsi0",
			notes: []string{"UEFI boot entries", "Linux may name"}},
		{name: "Windows with VirtIO gets the driver note", images: 1, opts: SpecOptions{Controller: "scsi", NICModel: "virtio"},
			notes: []string{"VirtIO drivers (virtio-win) for the VirtIO SCSI disk controller and VirtIO network adapter"}},
		{name: "multi-disk boot order is the Spec order", images: 3,
			spec: func(s *vmspec.Spec) {
				s.Disks = []vmspec.Disk{{Image: 2, Size: 1 << 30, Key: "boot"}, {Image: 0, Size: 1 << 30, Key: "data"}, {Image: 1, Size: 1 << 30, Key: "logs"}}
			},
			set: "qm set 105 --sata0 local-lvm:vm-105-disk-1 --sata1 local-lvm:vm-105-disk-2 --sata2 local-lvm:vm-105-disk-3 --boot order=sata0;sata1;sata2"},
		{name: "unknown OS with VirtIO gets the driver note too", images: 1, opts: SpecOptions{NICModel: "virtio"},
			spec:  func(s *vmspec.Spec) { s.OS = vmspec.OSOther },
			notes: []string{"if the guest is Windows, it needs the VirtIO drivers (virtio-win) for the VirtIO network adapter"}},
		{name: "KeepMACs keeps validated addresses", images: 1, opts: SpecOptions{KeepMACs: true},
			spec:  func(s *vmspec.Spec) { s.NICs = []vmspec.NIC{{MAC: "00155D010203"}, {MAC: "00-50-56-aa-bb-cc"}, {}} },
			want:  []string{"--net0 e1000e=00:15:5D:01:02:03,bridge=vmbr0", "--net1 e1000e=00:50:56:AA:BB:CC,bridge=vmbr0", "--net2 e1000e,bridge=vmbr0"},
			notes: []string{"network adapter 3 had no MAC address"}},
		{name: "Start", images: 1, opts: SpecOptions{Start: true}},
		{name: "VMware vCPUs without cores per socket fold into one socket", images: 1,
			spec:  func(s *vmspec.Spec) { s.Sockets, s.Cores = 24, 1 },
			want:  []string{"--sockets 1 --cores 24"},
			notes: []string{"24 sockets × 1 cores, more sockets than Proxmox VE allows (16); it gets the same 24 vCPUs as 1 socket(s) × 24 cores"}},
		{name: "folded vCPUs beyond a socket's cores", images: 1,
			spec: func(s *vmspec.Spec) { s.Sockets, s.Cores = 300, 1 },
			want: []string{"--sockets 2 --cores 150"}},
		// Automatic controller and NIC model by OS family (cloud-image
		// Linux kernels have no AHCI driver and hang on SATA).
		{name: "automatic Linux gets VirtIO SCSI and VirtIO", images: 1,
			spec: func(s *vmspec.Spec) { s.OS = vmspec.OSLinux },
			want: []string{"--scsihw virtio-scsi-pci", "--net0 virtio,bridge=vmbr0"}, notWant: []string{"e1000e"},
			set: "qm set 105 --scsi0 local-lvm:vm-105-disk-1 --boot order=scsi0"},
		{name: "automatic unknown OS gets SATA and e1000e", images: 1,
			spec: func(s *vmspec.Spec) { s.OS = vmspec.OSOther },
			want: []string{"--net0 e1000e,bridge=vmbr0"}, notWant: []string{"--scsihw", "virtio"},
			set: "qm set 105 --sata0 local-lvm:vm-105-disk-1 --boot order=sata0"},
		{name: "automatic Linux with seven disks fits on VirtIO SCSI", images: 7,
			spec: func(s *vmspec.Spec) {
				s.OS, s.Disks = vmspec.OSLinux, nil
				for i := 0; i < 7; i++ {
					s.Disks = append(s.Disks, vmspec.Disk{Image: i, Size: 1 << 30})
				}
			},
			want: []string{"--scsihw virtio-scsi-pci"}},
		{name: "explicit SATA and e1000e for Linux stay", images: 1, opts: SpecOptions{Controller: "sata", NICModel: "e1000e"},
			spec: func(s *vmspec.Spec) { s.OS = vmspec.OSLinux },
			want: []string{"--net0 e1000e,bridge=vmbr0"}, notWant: []string{"--scsihw", "virtio"},
			set: "qm set 105 --sata0 local-lvm:vm-105-disk-1 --boot order=sata0"},
		{name: "explicit SCSI with automatic NIC for Windows", images: 1, opts: SpecOptions{Controller: "scsi"},
			want:  []string{"--scsihw virtio-scsi-pci", "--net0 e1000e,bridge=vmbr0"},
			notes: []string{"VirtIO drivers (virtio-win) for the VirtIO SCSI disk controller:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSpecEnv(t)
			s := baseSpec()
			if tc.spec != nil {
				tc.spec(&s)
			}
			var last uint64
			tc.opts.Progress = func(done, total uint64) { last = done }
			res, err := RestoreSpec(context.Background(), nil, specSnapshot(tc.images), s, tc.opts)
			if err != nil {
				t.Fatalf("RestoreSpec: %v (calls %q)", err, e.calls)
			}
			create := e.call("qm create")
			for _, w := range tc.want {
				if !strings.Contains(create, w) {
					t.Errorf("create %q, want %q", create, w)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(create, w) {
					t.Errorf("create %q, unwanted %q", create, w)
				}
			}
			if tc.set != "" && e.call("qm set") != tc.set {
				t.Errorf("set %q, want %q", e.call("qm set"), tc.set)
			}
			if len(e.writes) != len(s.Disks) || last != uint64(len(s.Disks))<<30 || res.Bytes != last {
				t.Errorf("writes %q, progress %d, bytes %d", e.writes, last, res.Bytes)
			}
			// Each disk's own image is written to its volume, in Spec order.
			for i, d := range s.Disks {
				if !strings.HasSuffix(e.writes[i], fmt.Sprintf("-disk-%d=%d", i+1, d.Image)) {
					t.Errorf("write %d: %q", i, e.writes[i])
				}
			}
			all := strings.Join(res.Notes, " | ")
			if s.OS == vmspec.OSLinux && strings.Contains(all, "virtio-win") {
				t.Errorf("Linux got the Windows driver note: %q", all)
			}
			for _, n := range tc.notes {
				if !strings.Contains(all, n) {
					t.Errorf("notes %q, want %q", all, n)
				}
			}
			if e.call("qm destroy") != "" || e.call("pvesm free") != "" {
				t.Errorf("removed something on success: %q", e.calls)
			}
			if (e.call("qm start") != "") != tc.opts.Start || res.Started != tc.opts.Start {
				t.Errorf("start: calls %q, started %v", e.calls, res.Started)
			}
			if res.NewMACs == tc.opts.KeepMACs {
				t.Errorf("NewMACs %v with KeepMACs %v", res.NewMACs, tc.opts.KeepMACs)
			}
		})
	}
}

// Values that are refused before anything is created.
func TestRestoreSpecRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		spec   func(*vmspec.Spec)
		opts   SpecOptions
		images int
		want   string
	}{
		{name: "seven disks on SATA", images: 7, spec: func(s *vmspec.Spec) {
			s.Disks = nil
			for i := 0; i < 7; i++ {
				s.Disks = append(s.Disks, vmspec.Disk{Image: i, Size: 1 << 30})
			}
		}, want: "SATA controller takes at most 6: restore with the VirtIO SCSI controller"},
		{name: "ID taken", images: 1, opts: SpecOptions{NewVMID: 100}, want: "guest ID 100 is already in use"},
		{name: "ID too low", images: 1, opts: SpecOptions{NewVMID: 42}, want: "invalid guest ID 42"},
		{name: "invalid MAC", images: 1, opts: SpecOptions{KeepMACs: true}, spec: func(s *vmspec.Spec) { s.NICs[0].MAC = "00:15:5D:01:02:03,bridge=evil" }, want: "invalid MAC address"},
		{name: "multicast MAC", images: 1, opts: SpecOptions{KeepMACs: true}, spec: func(s *vmspec.Spec) { s.NICs[0].MAC = "01:00:5E:00:00:01" }, want: "multicast"},
		{name: "image index out of range", images: 1, spec: func(s *vmspec.Spec) { s.Disks[0].Image = 3 }, want: "has no image"},
		{name: "negative image index", images: 1, spec: func(s *vmspec.Spec) { s.Disks[0].Image = -1 }, want: "has no image"},
		{name: "same image twice", images: 1, spec: func(s *vmspec.Spec) { s.Disks = append(s.Disks, s.Disks[0]) }, want: "names an image twice"},
		{name: "no disks", images: 1, spec: func(s *vmspec.Spec) { s.Disks = nil }, want: "no disks"},
		{name: "memory too small", images: 1, spec: func(s *vmspec.Spec) { s.MemoryMB = 0 }, want: "not a valid size"},
		{name: "too many cores", images: 1, spec: func(s *vmspec.Spec) { s.Cores = 100000 }, want: "more than a Proxmox VE VM supports"},
		{name: "sockets that cannot fold", images: 1, spec: func(s *vmspec.Spec) { s.Sockets, s.Cores = 257, 1 }, want: "more than a Proxmox VE VM supports"},
		{name: "unknown firmware", images: 1, spec: func(s *vmspec.Spec) { s.Firmware = "coreboot" }, want: "unknown firmware"},
		{name: "invalid name", images: 1, opts: SpecOptions{Name: "web --delete 1"}, want: "invalid VM name"},
		{name: "bridge missing", images: 1, opts: SpecOptions{Network: "vmbr9"}, want: `bridge "vmbr9" does not exist`},
		{name: "bridge name with options", images: 1, opts: SpecOptions{Network: "vmbr0,tag=5"}, want: "invalid bridge name"},
		{name: "storage without VM disks", images: 1, opts: SpecOptions{Storage: "local"}, want: "does not hold VM disks"},
		{name: "unknown storage", images: 1, opts: SpecOptions{Storage: "nope"}, want: "not available on node"},
		{name: "unknown controller", images: 1, opts: SpecOptions{Controller: "ide"}, want: "unknown disk controller"},
		{name: "unknown NIC model", images: 1, opts: SpecOptions{NICModel: "rtl8139"}, want: "unknown network adapter model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSpecEnv(t)
			s := baseSpec()
			if tc.spec != nil {
				tc.spec(&s)
			}
			_, err := RestoreSpec(context.Background(), nil, specSnapshot(tc.images), s, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if len(e.calls) != 0 {
				t.Errorf("calls %q, want none", e.calls)
			}
		})
	}
}

// A failure after qm create removes the new VM and the volumes this call
// allocated, and nothing else (no unreferenced disks of the ID).
func TestRestoreSpecCleanup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failOn   string
		writeErr error
		freed    []string
	}{
		{name: "write fails on the second disk", writeErr: errors.New("blob not found"), freed: []string{"pvesm free local-lvm:vm-105-disk-1", "pvesm free local-lvm:vm-105-disk-2"}},
		{name: "allocation of the first disk fails", failOn: "pvesm alloc"},
		{name: "attaching fails", failOn: "qm set", freed: []string{"pvesm free local-lvm:vm-105-disk-1", "pvesm free local-lvm:vm-105-disk-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSpecEnv(t)
			e.failOn = tc.failOn
			s := baseSpec()
			s.Disks = append(s.Disks, vmspec.Disk{Image: 1, Size: 1 << 30})
			if tc.writeErr != nil {
				old := writeDiskFn
				writeDiskFn = func(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, d repo.GuestDisk, st storage, volid string, p func(uint64)) error {
					if d.Image == 1 {
						return tc.writeErr
					}
					return old(ctx, r, sn, d, st, volid, p)
				}
			}
			_, err := RestoreSpec(context.Background(), nil, specSnapshot(2), s, SpecOptions{Start: true})
			if err == nil || !strings.Contains(err.Error(), "the new VM 105 was removed again") {
				t.Fatalf("error %v (calls %q)", err, e.calls)
			}
			var freed []string
			for _, c := range e.calls {
				if strings.HasPrefix(c, "pvesm free") {
					freed = append(freed, c)
				}
			}
			if !slices.Equal(freed, tc.freed) {
				t.Errorf("freed %q, want %q", freed, tc.freed)
			}
			if d := e.call("qm destroy"); d != "qm destroy 105 --destroy-unreferenced-disks 0" {
				t.Errorf("destroy %q", d)
			}
			if e.call("qm start") != "" {
				t.Error("started after a failure")
			}
		})
	}

	// qm create itself fails (e.g. the ID was taken meanwhile): nothing is removed.
	e := newSpecEnv(t)
	e.failOn = "qm create"
	if _, err := RestoreSpec(context.Background(), nil, specSnapshot(1), baseSpec(), SpecOptions{}); err == nil {
		t.Fatal("no error")
	}
	if e.call("qm destroy") != "" || e.call("pvesm") != "" {
		t.Errorf("calls %q", e.calls)
	}
}

// The next free ID taken by a parallel restore between reading it and
// locking it: the ID is picked again. A chosen ID is never changed, and the
// picks are bounded.
func TestRestoreSpecNextIDTaken(t *testing.T) {
	e := newSpecEnv(t)
	e.nextIDs = []string{"100", "105"} // 100 is the running "web"
	res, err := RestoreSpec(context.Background(), nil, specSnapshot(1), baseSpec(), SpecOptions{NewVMID: -1})
	if err != nil {
		t.Fatal(err)
	}
	if res.VMID != 105 || !strings.HasPrefix(e.call("qm create"), "qm create 105 ") {
		t.Errorf("VMID %d, create %q", res.VMID, e.call("qm create"))
	}
	e = newSpecEnv(t)
	e.nextID = "100"
	if _, err := RestoreSpec(context.Background(), nil, specSnapshot(1), baseSpec(), SpecOptions{}); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Errorf("always taken: %v", err)
	}
	if e.call("qm create") != "" {
		t.Errorf("created with a taken ID: %q", e.calls)
	}
}

func TestSpecHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"SQL Server_01": "SQL-Server-01", "web.lab": "web.lab", "--x--": "x", "a..b": "a.b", "čćž": "", "": "",
		"ok-name": "ok-name", strings.Repeat("a", 70): strings.Repeat("a", 63),
	} {
		if got := specName(in); got != want {
			t.Errorf("specName(%q) = %q, want %q", in, got, want)
		}
	}
	for hint, want := range map[string]string{
		"windows2019srvNext_64Guest": "win11", "windows2019srv_64Guest": "win10", "windows9_64Guest": "win10",
		"windows8Server64Guest": "win8", "windows7Server64Guest": "win7", "": "win10",
	} {
		if got := specOSType(vmspec.Spec{OS: vmspec.OSWindows, OSHint: hint}); got != want {
			t.Errorf("ostype(%q) = %q, want %q", hint, got, want)
		}
	}
	if got := specOSType(vmspec.Spec{OS: vmspec.OSWindows, TPM: true}); got != "win11" {
		t.Errorf("Windows with TPM: %q", got)
	}
	if got := specOSType(vmspec.Spec{OS: vmspec.OSOther}); got != "other" {
		t.Errorf("other: %q", got)
	}
	if got := specOSType(vmspec.Spec{OS: "evil"}); got != "other" {
		t.Errorf("unknown: %q", got)
	}
	for _, bad := range []string{"", "00:00:00:00:00:00", "zz:15:5D:01:02:03", "00:15:5D:01:02", "00:15:5D:01:02:03:04"} {
		if _, err := normMAC(bad); err == nil {
			t.Errorf("normMAC(%q) accepted", bad)
		}
	}
}

// qm create with --cpu x86-64-v2-AES is tried again without it only when
// qm refused the CPU type; the command line in every error names --cpu
// (F3).
func TestCreateCPUFallback(t *testing.T) {
	for _, tc := range []struct {
		msg     string
		creates int
	}{
		{"400 Parameter verification failed. / cpu.cputype: Built-in cputype 'x86-64-v2-AES' is not defined (missing 'custom-' prefix?)", 2},
		{"400 Parameter verification failed. / cpu: value 'x86-64-v2-AES' does not have a value in the enumeration 'host, kvm64'", 2},
		{"storage 'local-lvm' does not exist", 1},
		{"unable to create VM 105 - VM 105 already exists on node 'pve'", 1},
	} {
		e := newSpecEnv(t)
		e.failOn, e.failMsg = "qm create", tc.msg
		if _, err := RestoreSpec(context.Background(), nil, specSnapshot(1), baseSpec(), SpecOptions{}); err == nil {
			t.Errorf("%s: no error", tc.msg)
		}
		n := 0
		for _, c := range e.calls {
			if strings.HasPrefix(c, "qm create") {
				n++
			}
		}
		if n != tc.creates {
			t.Errorf("%s: %d qm create calls, want %d", tc.msg, n, tc.creates)
		}
		if !cpuRefused(fmt.Errorf("qm create 105 --cpu x86-64-v2-AES: exit status 255: %s", tc.msg)) != (tc.creates == 1) {
			t.Errorf("%s: cpuRefused wrong", tc.msg)
		}
	}
}
