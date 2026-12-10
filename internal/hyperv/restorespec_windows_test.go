package hyperv

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

const specTestID = "3f2b6c1e-9a4d-4e8f-b1c2-7d6e5f4a3b2c"

// specFake is a fake Hyper-V host for RestoreSpec: it answers the
// PowerShell calls and records them.
type specFake struct {
	t         *testing.T
	taken     bool   // a VM has the name already
	switches  string // answer to the switch query ("EXT:External" or "SW:1")
	createErr bool   // the create script fails after New-VM
	writeErr  bool   // writing a disk fails
	vhds      []string
	create    string
	removed   string
	started   bool
}

func (f *specFake) install(t *testing.T) {
	f.t = t
	oldPS, oldWrite := ps, writeDisk
	t.Cleanup(func() { ps, writeDisk = oldPS, oldWrite })
	ps = func(_ context.Context, script string) ([]byte, error) {
		switch {
		case strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
			if f.taken {
				return []byte("1"), nil
			}
			return []byte("0"), nil
		case strings.HasPrefix(script, "$h = Get-VMHost; "):
			return []byte("CPU:16\r\n" + f.switches + "\r\n"), nil
		case strings.HasPrefix(script, "New-VHD -Path "):
			m := newVHDPath.FindStringSubmatch(script)
			if m == nil {
				t.Fatalf("New-VHD: %s", script)
			}
			p := strings.ReplaceAll(m[1], "''", "'")
			f.vhds = append(f.vhds, p)
			return nil, os.WriteFile(p, []byte("vhdx"), 0o600)
		case strings.HasPrefix(script, "$vm = New-VM "):
			f.create = script
			if f.createErr {
				return []byte("NEWID:" + specTestID + "\r\n"), errors.New("exit status 1: Add-VMHardDiskDrive failed")
			}
			out := "NEWID:" + specTestID + "\r\n"
			if strings.Contains(script, "Enable-VMTPM") {
				out += "TPM:new\r\n"
			}
			return []byte(out + "ID:" + specTestID + "\r\n"), nil
		case strings.HasPrefix(script, "Get-VM -Id ") && strings.Contains(script, "Remove-VM -Force"):
			f.removed = script
			return nil, nil
		case strings.HasPrefix(script, "Start-VM "):
			f.started = true
			return nil, nil
		}
		t.Errorf("unexpected PowerShell call: %s", script)
		return nil, errors.New("unexpected PowerShell call")
	}
	writeDisk = func(_ context.Context, _ *repo.Repository, img *repo.DiskImage, file string, progress func(uint64)) error {
		if f.writeErr {
			return errors.New("read error")
		}
		progress(img.Size)
		return nil
	}
}

func specSnapshot(sizes ...uint64) *repo.Snapshot {
	sn := &repo.Snapshot{}
	for _, s := range sizes {
		sn.Images = append(sn.Images, repo.DiskImage{Size: s})
	}
	return sn
}

func specDisks(n int) []vmspec.Disk {
	var ds []vmspec.Disk
	for i := 0; i < n; i++ {
		ds = append(ds, vmspec.Disk{Image: i, Size: 64 << 20, Key: "scsi" + string(rune('0'+i%10))})
	}
	return ds
}

// The VM a Spec describes: BIOS becomes generation 1 with the boot disk on
// IDE 0:0, UEFI generation 2 with all disks on SCSI and the boot order of
// the description; Secure Boot with the template of the guest's OS; an
// empty TPM on generation 2 only; fixed memory and the processor count.
func TestRestoreSpecCreatesVM(t *testing.T) {
	for _, c := range []struct {
		name    string
		spec    vmspec.Spec
		opts    SpecOptions
		want    []string // in the create script
		notWant []string
		notes   []string // parts of the result's notes
	}{
		{
			name: "bios windows two disks",
			spec: vmspec.Spec{Platform: vmspec.Proxmox, Name: "win2k19", Sockets: 2, Cores: 2, MemoryMB: 4096, Firmware: vmspec.BIOS, OS: vmspec.OSWindows,
				Disks: specDisks(2), NICs: []vmspec.NIC{{MAC: "BC:24:11:00:00:01"}}},
			want: []string{
				`New-VM -Name 'win2k19' -Generation 1 -MemoryStartupBytes 4294967296 -NoVHD -Path '`,
				`Set-VMMemory -VM $vm -DynamicMemoryEnabled $false -StartupBytes 4294967296;`,
				`Set-VMProcessor -VM $vm -Count 4;`,
				`Get-VMDvdDrive -VM $vm | Remove-VMDvdDrive;`,
				`-ControllerType IDE -ControllerNumber 0 -ControllerLocation 0 -Path '`,
				`-ControllerType IDE -ControllerNumber 0 -ControllerLocation 1 -Path '`,
				`Set-VMBios -VM $vm -StartupOrder @('IDE', 'CD', 'LegacyNetworkAdapter', 'Floppy');`,
				`Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter 1' -SwitchName 'External';`,
			},
			notWant: []string{"Set-VMFirmware", "Enable-VMTPM", "StaticMacAddress", "Add-VMScsiController"},
		},
		{
			name: "bios six disks",
			spec: vmspec.Spec{Platform: vmspec.VMware, Name: "big", Sockets: 1, Cores: 1, MemoryMB: 2048, Firmware: vmspec.BIOS, OS: vmspec.OSLinux, Disks: specDisks(6)},
			want: []string{
				`-ControllerType IDE -ControllerNumber 1 -ControllerLocation 0 `,
				`-ControllerType IDE -ControllerNumber 1 -ControllerLocation 1 `,
				`while (@(Get-VMScsiController -VM $vm).Count -le 0) { Add-VMScsiController -VM $vm }; $disks += Add-VMHardDiskDrive -VM $vm -ControllerType SCSI -ControllerNumber 0 -ControllerLocation 0 `,
				`-ControllerType SCSI -ControllerNumber 0 -ControllerLocation 1 `,
			},
			notWant: []string{"Add-VMNetworkAdapter -VM $vm -Name"},
			notes:   []string{"disks after the fourth are on SCSI"},
		},
		{
			name: "uefi windows secure boot tpm",
			spec: vmspec.Spec{Platform: vmspec.VMware, Name: "win11", Sockets: 1, Cores: 4, MemoryMB: 8192, Firmware: vmspec.UEFI, SecureBoot: true, TPM: true, OS: vmspec.OSWindows,
				Disks: specDisks(2), NICs: []vmspec.NIC{{MAC: "00:50:56:aa:bb:cc"}, {}}},
			opts: SpecOptions{KeepMACs: true},
			want: []string{
				`-Generation 2 `,
				`-ControllerType SCSI -ControllerNumber 0 -ControllerLocation 0 `,
				`-ControllerType SCSI -ControllerNumber 0 -ControllerLocation 1 `,
				`Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate 'MicrosoftWindows';`,
				`Set-VMFirmware -VM $vm -BootOrder (@($disks) + @(Get-VMNetworkAdapter -VM $vm));`,
				`Set-VMKeyProtector -VM $vm -NewLocalKeyProtector; Enable-VMTPM -VM $vm;`,
				`Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter 1' -SwitchName 'External' -StaticMacAddress '005056AABBCC';`,
				`Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter 2' -SwitchName 'External';`,
			},
			notWant: []string{"IDE", "Set-VMBios", "Remove-VMDvdDrive"},
			notes:   []string{"new, empty virtual TPM", "network adapter 2 had no recorded MAC address"},
		},
		{
			name: "uefi linux secure boot",
			spec: vmspec.Spec{Platform: vmspec.Proxmox, Name: "deb", Sockets: 1, Cores: 2, MemoryMB: 2048, Firmware: vmspec.UEFI, SecureBoot: true, OS: vmspec.OSLinux, Disks: specDisks(1)},
			want: []string{`-SecureBootTemplate 'MicrosoftUEFICertificateAuthority';`},
		},
		{
			name: "uefi other secure boot",
			spec: vmspec.Spec{Platform: vmspec.Proxmox, Name: "bsd", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, SecureBoot: true, OS: vmspec.OSOther, Disks: specDisks(1)},
			want: []string{`-SecureBootTemplate 'MicrosoftUEFICertificateAuthority';`},
		},
		{
			name:    "uefi secure boot off",
			spec:    vmspec.Spec{Platform: vmspec.Proxmox, Name: "deb", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1)},
			want:    []string{`Set-VMFirmware -VM $vm -EnableSecureBoot Off;`},
			notWant: []string{"SecureBootTemplate", "Enable-VMTPM"},
		},
		{
			name:    "bios tpm",
			spec:    vmspec.Spec{Platform: vmspec.VMware, Name: "old", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.BIOS, TPM: true, OS: vmspec.OSWindows, Disks: specDisks(1)},
			notWant: []string{"Enable-VMTPM", "Set-VMKeyProtector"},
			notes:   []string{"generation 1 (BIOS) VM cannot have a virtual TPM"},
		},
		{
			name: "macs not kept",
			spec: vmspec.Spec{Platform: vmspec.VMware, Name: "copy", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1),
				NICs: []vmspec.NIC{{MAC: "00:50:56:aa:bb:cc"}}},
			want:    []string{`Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter 1' -SwitchName 'External';`},
			notWant: []string{"StaticMacAddress"},
		},
		{
			name: "invalid macs kept",
			spec: vmspec.Spec{Platform: vmspec.VMware, Name: "m", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1),
				NICs: []vmspec.NIC{{MAC: "01:00:5e:00:00:01"}, {MAC: "00:15:5d:01:02:03'; Remove-VM *; '"}}},
			opts:    SpecOptions{KeepMACs: true},
			notWant: []string{"StaticMacAddress", "Remove-VM *"},
			notes:   []string{"network adapter 1: MAC address", "network adapter 2: MAC address"},
		},
		{
			name: "chosen switch and name",
			spec: vmspec.Spec{Platform: vmspec.Proxmox, Name: "src", Sockets: 1, Cores: 1, MemoryMB: 100, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1), NICs: []vmspec.NIC{{}}},
			opts: SpecOptions{Name: "web ’; Stop-Computer; ’", Network: "LAN 'A'"},
			want: []string{
				`New-VM -Name 'web ’’; Stop-Computer; ’’' -Generation 2 -MemoryStartupBytes 536870912 `,
				`-SwitchName 'LAN ''A''';`,
			},
			notes: []string{"memory set to 512 MB"},
		},
		{
			name:  "processors capped to the host",
			spec:  vmspec.Spec{Platform: vmspec.Proxmox, Name: "cpu", Sockets: 4, Cores: 8, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1)},
			want:  []string{`Set-VMProcessor -VM $vm -Count 16;`},
			notes: []string{"this host has 16 logical processors"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &specFake{switches: "EXT:External"}
			if c.opts.Network != "" {
				f.switches = "SW:1"
			}
			f.install(t)
			folder := t.TempDir()
			o := c.opts
			o.Folder = folder
			var last uint64
			o.Progress = func(done, total uint64) { last = done }
			sn := specSnapshot(64<<20, 64<<20, 64<<20, 64<<20, 64<<20, 64<<20)
			res, err := RestoreSpec(context.Background(), nil, sn, c.spec, o)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !strings.Contains(f.create, w) {
					t.Errorf("create script lacks %q:\n%s", w, f.create)
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(f.create, w) {
					t.Errorf("create script has %q:\n%s", w, f.create)
				}
			}
			all := strings.Join(res.Notes, "\n")
			for _, n := range c.notes {
				if !strings.Contains(all, n) {
					t.Errorf("notes lack %q: %q", n, res.Notes)
				}
			}
			if res.ID != specTestID || len(res.Disks) != len(c.spec.Disks) || len(f.vhds) != len(c.spec.Disks) || f.removed != "" {
				t.Errorf("result %+v, VHDs %q, removed %q", res, f.vhds, f.removed)
			}
			if want := uint64(len(c.spec.Disks)) * 64 << 20; last != want || res.Bytes != want {
				t.Errorf("progress %d, bytes %d, want %d", last, res.Bytes, want)
			}
			if res.NewMACs == c.opts.KeepMACs {
				t.Errorf("NewMACs %v with KeepMACs %v", res.NewMACs, c.opts.KeepMACs)
			}
			// The disks are in a new folder of the VM, in the order of the
			// description (the boot disk first).
			for i, v := range f.vhds {
				if filepath.Dir(filepath.Dir(v)) != folder {
					t.Errorf("disk %d at %s, not in a folder of its own in %s", i, v, folder)
				}
				if !strings.Contains(f.create, psq(v)) {
					t.Errorf("disk %s not attached", v)
				}
			}
			if len(f.vhds) > 1 && strings.Index(f.create, psq(f.vhds[0])) > strings.Index(f.create, psq(f.vhds[1])) {
				t.Error("the boot disk is not attached first")
			}
		})
	}
}

// The folder of the VM: named after the VM in the folder chosen, the
// configuration next to the disks (New-VM -Path adds the VM's name).
func TestRestoreSpecFolder(t *testing.T) {
	f := &specFake{switches: "EXT:External"}
	f.install(t)
	folder := t.TempDir()
	s := vmspec.Spec{Platform: vmspec.Proxmox, Name: "Web 1", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1)}
	if _, err := RestoreSpec(context.Background(), nil, specSnapshot(64<<20), s, SpecOptions{Folder: folder, Start: true}); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(folder, "Web 1", "Web 1-disk0.vhdx"); len(f.vhds) != 1 || f.vhds[0] != want {
		t.Errorf("disk %q, want %s", f.vhds, want)
	}
	if !strings.Contains(f.create, `-NoVHD -Path `+psq(folder)+`;`) {
		t.Errorf("configuration not in the VM's folder: %s", f.create)
	}
	if !f.started {
		t.Error("not started")
	}
	// A name the folder cannot have: the folder gets a safe name, and the
	// configuration goes into it.
	f2 := &specFake{switches: "EXT:External"}
	f2.install(t)
	s.Name = "Wéb~1"
	if _, err := RestoreSpec(context.Background(), nil, specSnapshot(64<<20), s, SpecOptions{Folder: folder}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(folder, "W_b_1")
	if len(f2.vhds) != 1 || filepath.Dir(f2.vhds[0]) != dir || !strings.Contains(f2.create, `-NoVHD -Path `+psq(dir)+`;`) {
		t.Errorf("disks %q, script %s", f2.vhds, f2.create)
	}
}

// No folder chosen: the disks go into a new folder in the host's default
// folder for virtual hard disks, the configuration into its default folder
// for VMs (no -Path).
func TestRestoreSpecDefaultFolder(t *testing.T) {
	vhd := t.TempDir()
	f := &specFake{switches: "VHD:" + vhd + "\r\nEXT:External"}
	f.install(t)
	s := vmspec.Spec{Platform: vmspec.Proxmox, Name: "vm2", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1)}
	if _, err := RestoreSpec(context.Background(), nil, specSnapshot(64<<20), s, SpecOptions{}); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(vhd, "vm2", "vm2-disk0.vhdx"); len(f.vhds) != 1 || f.vhds[0] != want {
		t.Errorf("disk %q, want %s", f.vhds, want)
	}
	if strings.Contains(f.create, "-NoVHD -Path") {
		t.Errorf("configuration not in the default folder: %s", f.create)
	}
}

// RestoreSpec never touches what exists:a name a VM has, or a folder that
// exists, stops it before any disk is written; a switch that does not
// exist, an invalid description too.
func TestRestoreSpecRefuses(t *testing.T) {
	good := vmspec.Spec{Platform: vmspec.Proxmox, Name: "vm1", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSLinux, Disks: specDisks(1)}
	for _, c := range []struct {
		name   string
		mutate func(*vmspec.Spec, *SpecOptions, *specFake, string)
		want   string
	}{
		{"name taken", func(_ *vmspec.Spec, _ *SpecOptions, f *specFake, _ string) { f.taken = true }, "already exists"},
		{"folder exists", func(_ *vmspec.Spec, _ *SpecOptions, _ *specFake, folder string) {
			if err := os.Mkdir(filepath.Join(folder, "vm1"), 0o700); err != nil {
				panic(err)
			}
		}, "exists already"},
		{"switch missing", func(_ *vmspec.Spec, o *SpecOptions, f *specFake, _ string) { o.Network = "Nope"; f.switches = "SW:0" }, "does not exist"},
		{"bad firmware", func(s *vmspec.Spec, _ *SpecOptions, _ *specFake, _ string) { s.Firmware = "efi'; x" }, "unknown firmware"},
		{"no disks", func(s *vmspec.Spec, _ *SpecOptions, _ *specFake, _ string) { s.Disks = nil }, "no virtual hard disks"},
		{"image missing", func(s *vmspec.Spec, _ *SpecOptions, _ *specFake, _ string) {
			s.Disks = []vmspec.Disk{{Image: 3, Size: 64 << 20}}
		}, "missing"},
		{"size mismatch", func(s *vmspec.Spec, _ *SpecOptions, _ *specFake, _ string) {
			s.Disks = []vmspec.Disk{{Image: 0, Size: 1 << 20}}
		}, "invalid"},
		{"duplicate image", func(s *vmspec.Spec, _ *SpecOptions, _ *specFake, _ string) {
			s.Disks = []vmspec.Disk{{Image: 0, Size: 64 << 20}, {Image: 0, Size: 64 << 20}}
		}, "duplicate"},
		{"memory too big", func(s *vmspec.Spec, _ *SpecOptions, _ *specFake, _ string) {
			s.Firmware = vmspec.BIOS
			s.MemoryMB = 2 << 20
		}, "memory"},
		{"bad name", func(_ *vmspec.Spec, o *SpecOptions, _ *specFake, _ string) { o.Name = "a\nb" }, "not a valid VM name"},
		{"relative folder", func(_ *vmspec.Spec, o *SpecOptions, _ *specFake, _ string) { o.Folder = `rel\dir` }, "not an absolute path"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &specFake{switches: "EXT:External"}
			f.install(t)
			folder := t.TempDir()
			s := good
			s.Disks = append([]vmspec.Disk(nil), good.Disks...)
			o := SpecOptions{Folder: folder}
			c.mutate(&s, &o, f, folder)
			_, err := RestoreSpec(context.Background(), nil, specSnapshot(64<<20), s, o)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if len(f.vhds) != 0 || f.create != "" {
				t.Errorf("disks %q or VM created before the refusal", f.vhds)
			}
			if c.name == "folder exists" {
				if entries, _ := os.ReadDir(filepath.Join(folder, "vm1")); len(entries) != 0 {
					t.Errorf("existing folder changed")
				}
			}
		})
	}
}

// A failed restore removes what it made and nothing else: the new VM (by
// its Id), its disk files and its folder; a file next to it stays.
func TestRestoreSpecCleanup(t *testing.T) {
	for _, c := range []struct {
		name      string
		writeErr  bool
		createErr bool
	}{
		{"write fails", true, false},
		{"create fails", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &specFake{switches: "EXT:External", writeErr: c.writeErr, createErr: c.createErr}
			f.install(t)
			folder := t.TempDir()
			other := filepath.Join(folder, "other.vhdx")
			if err := os.WriteFile(other, []byte("someone else's"), 0o600); err != nil {
				t.Fatal(err)
			}
			s := vmspec.Spec{Platform: vmspec.VMware, Name: "vm1", Sockets: 1, Cores: 1, MemoryMB: 1024, Firmware: vmspec.UEFI, OS: vmspec.OSWindows, Disks: specDisks(2)}
			if _, err := RestoreSpec(context.Background(), nil, specSnapshot(64<<20, 64<<20), s, SpecOptions{Folder: folder}); err == nil {
				t.Fatal("expected the restore to fail")
			}
			if c.createErr {
				if !regexp.MustCompile(`^Get-VM -Id '` + specTestID + `' `).MatchString(f.removed) {
					t.Errorf("the new VM was not removed by its Id: %q", f.removed)
				}
			} else if f.removed != "" {
				t.Errorf("removed a VM though none was made: %s", f.removed)
			}
			var left []string
			_ = filepath.WalkDir(folder, func(p string, d fs.DirEntry, err error) error {
				if rel, _ := filepath.Rel(folder, p); rel != "." && err == nil {
					left = append(left, rel)
				}
				return nil
			})
			if strings.Join(left, "|") != "other.vhdx" {
				t.Errorf("left after the failed restore: %q", left)
			}
		})
	}
}

func TestStaticMAC(t *testing.T) {
	for in, want := range map[string]string{
		"00:15:5d:01:02:03": "00155D010203",
		"00-50-56-AA-BB-CC": "005056AABBCC",
		"bc2411000001":      "BC2411000001",
		"01:00:5e:00:00:01": "", // multicast
		"00:00:00:00:00:00": "",
		"00:15:5d:01:02":    "",
		"00:15:5d:01:02:0g": "",
		"00155D010203'; x":  "",
		"":                  "",
	} {
		got, ok := staticMAC(in)
		if got != want || ok != (want != "") {
			t.Errorf("staticMAC(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestSpecVMName(t *testing.T) {
	for _, c := range []struct{ chosen, src, want string }{
		{"", "web01", "web01"},
		{"", "  web\x00\n01 ", "web01"},
		{"", "", "restored-vm"},
		{"", "\x01\x02", "restored-vm"},
		{"", strings.Repeat("x", 150), strings.Repeat("x", 100)},
		{" chosen ", "src", "chosen"},
		// From another console's backup: nothing that could move New-VM's
		// folder out of the path given.
		{"", "..", "restored-vm"},
		{"", `..\..\Windows`, `_.._Windows`},
		{"", `../x`, `_x`},
		{"", `a:b*c?"d"<e>|[f]/g`, `a_b_c__d__e___f__g`},
		{"", " . .web", "web"},
	} {
		got, err := specVMName(c.chosen, c.src)
		if err != nil || got != c.want {
			t.Errorf("specVMName(%q, %q) = %q, %v; want %q", c.chosen, c.src, got, err, c.want)
		}
	}
	for _, bad := range []string{"a\tb", strings.Repeat("y", 101), "x\u200by", "..", `..\x`, "a/b", "a[1]", ".hidden"} {
		if _, err := specVMName(bad, "src"); err == nil {
			t.Errorf("specVMName(%q) accepted", bad)
		}
	}
	for name, want := range map[string]string{"Web 1": "Web 1", "a:b": "a_b", "CON": "restored-vm", "x.": "x", "日本": "_"} {
		if got := specFolder(name); got != want {
			t.Errorf("specFolder(%q) = %q, want %q", name, got, want)
		}
	}
}
