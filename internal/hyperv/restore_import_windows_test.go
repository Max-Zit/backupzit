package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/sys/windows"
)

// #100: a deleted VM with a vTPM comes back with it only by importing the
// configuration saved with the backup. The restore imports it when the VM
// is recreated in its own folder (recreated after it was deleted, no folder
// chosen, same host) and the backup has the configuration; everything else
// creates the VM anew, with a new vTPM, as before. A failed import falls
// back the same way and leaves nothing behind.
func TestRestoreImportsDeletedVM(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("the restore's own folders need an elevated test: run as administrator")
	}
	tpmVM := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4", Name: "Win-VM1", Generation: 2, State: "Off",
		Path: `VMs\Win-VM1`, TPM: true,
		GuestState: "gs-blob", KeyProtector: "a2V5", VMConfig: "cx-blob", RuntimeState: "rs-blob",
		Disks: []vmDisk{{Type: "SCSI", Number: 0, Location: 0, Path: `VMs\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`}}}
	for _, c := range []struct {
		name     string
		vm       vmInfo
		opts     RestoreOptions
		wantDiff bool // an import is attempted at all
		wantKeep bool // the import succeeds (TPM:kept)
	}{
		{name: "deleted VM, configuration in the backup", vm: tpmVM, wantDiff: true, wantKeep: true},
		{name: "backup without the configuration (older agent)",
			vm: func() vmInfo { v := tpmVM; v.VMConfig, v.RuntimeState = "", ""; return v }()},
		{name: "restore as new (a copy gets a new vTPM)",
			vm: tpmVM, opts: RestoreOptions{AsNew: true}},
		{name: "folder chosen",
			vm: tpmVM, opts: RestoreOptions{Folder: `Chosen`}},
		// 0.72 review R1-8: the import keeps the configuration's name.
		{name: "another name",
			vm: tpmVM, opts: RestoreOptions{Name: "Win-VM1 restored"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			abs := func(p string) string {
				if p == "" || filepath.IsAbs(p) {
					return p
				}
				return filepath.Join(dir, p)
			}
			vm := c.vm
			vm.Path = abs(`VMs\Win-VM1`)
			vm.Disks[0].Path = filepath.Join(vm.Path, "Virtual Hard Disks", "Win-VM1.vhdx")
			cfg, _ := json.Marshal(vm)
			here, _ := os.Hostname()
			sn := &repo.Snapshot{Hostname: here, Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
				Disks: []repo.GuestDisk{{Key: "scsi0:0", Image: 0, Size: 64 << 20}}}},
				Images: []repo.DiskImage{{Size: 64 << 20}}}
			originalPS, originalWrite, originalLoad := ps, writeDisk, loadImportBlobs
			defer func() { ps, writeDisk, loadImportBlobs = originalPS, originalWrite, originalLoad }()
			writeDisk = func(context.Context, *repo.Repository, *repo.DiskImage, string, func(uint64)) error { return nil }
			loadImportBlobs = func(context.Context, *repo.Repository, vmInfo) ([]byte, []byte, []byte, error) {
				return []byte("config"), []byte("guest state"), []byte("runtime state"), nil
			}
			var importScript, newVM string
			ps = func(_ context.Context, script string) ([]byte, error) {
				switch {
				case strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq ") && strings.HasSuffix(script, ").Count"):
					return []byte("0"), nil // the name is free
				case strings.Contains(script, psVMInfo), strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
					return nil, nil // the VM was deleted
				case script == `(Get-VMHost).VirtualHardDiskPath`:
					return []byte(abs("Default")), nil
				case strings.Contains(script, "Compare-VM -Path "):
					importScript = script
					if c.wantKeep {
						return []byte("ID:" + vm.ID + "\nTPM:kept"), nil
					}
					return nil, errors.New("Hyper-V refused the configuration")
				case strings.HasPrefix(script, "New-VHD -Path "):
					f := newVHDPath.FindStringSubmatch(script)[1]
					return nil, os.WriteFile(strings.ReplaceAll(f, "''", "'"), nil, 0o600)
				case strings.HasPrefix(script, "$vm = New-VM "):
					newVM = script
					return []byte("ID:" + vm.ID + "\nTPM:new:"), nil
				}
				t.Errorf("unexpected PowerShell call: %s", script)
				return nil, errors.New("unexpected PowerShell call")
			}
			opts := c.opts
			opts.VMID = 42
			opts.Folder = abs(opts.Folder)
			res, err := Restore(context.Background(), nil, sn, opts)
			if err != nil {
				t.Fatal(err)
			}
			notes := strings.Join(res.Notes, "\n")
			if c.wantDiff {
				if importScript == "" {
					t.Fatalf("no import, notes: %s", notes)
				}
				if strings.Contains(importScript, "New-VM ") {
					t.Errorf("the import also creates a VM anew: %s", importScript)
				}
				cx := abs(filepath.Join(`VMs\Win-VM1`, "Virtual Machines", vm.ID+".vmcx"))
				if !strings.Contains(importScript, psq(cx)) {
					t.Errorf("the import does not use the saved configuration %s", cx)
				}
				if !strings.Contains(importScript, "Remove-VMHardDiskDrive") {
					t.Errorf("the import does not detach disks the backup left out")
				}
			}
			if c.wantKeep {
				if newVM != "" {
					t.Errorf("the import also created a VM anew: %s", newVM)
				}
				if !strings.Contains(notes, "its vTPM is the one of the backup") {
					t.Errorf("notes %q, want the kept vTPM", notes)
				}
				if _, err := os.Stat(abs(filepath.Join(`VMs\Win-VM1`, "Virtual Machines", vm.ID+".vmcx"))); err != nil {
					t.Errorf("the saved configuration is gone after the import: %v", err)
				}
			} else {
				if newVM == "" {
					t.Errorf("no restore creating the VM anew, notes: %s", notes)
				}
				if !strings.Contains(notes, "new, empty vTPM") {
					t.Errorf("notes %q, want the new vTPM", notes)
				}
				if c.wantDiff {
					if !strings.Contains(notes, "could not come back by importing") {
						t.Errorf("notes %q, want the import fallback", notes)
					}
					if _, err := os.Stat(abs(filepath.Join(`VMs\Win-VM1`, "Virtual Machines", vm.ID+".vmcx"))); !os.IsNotExist(err) {
						t.Errorf("the files of the failed import are still there")
					}
				}
			}
		})
	}
}

// The note of a vTPM that came back by import says what is kept.
func TestTPMKeptNote(t *testing.T) {
	kept := tpmNote("TPM:kept")
	if !strings.Contains(kept, "its vTPM is the one of the backup") || !strings.Contains(kept, "BIOS GUID and serial numbers are the same") {
		t.Errorf("TPM:kept note: %s", kept)
	}
	if !strings.Contains(tpmNote("TPM:new:"), "new, empty vTPM") {
		t.Errorf("TPM:new note changed")
	}
}
