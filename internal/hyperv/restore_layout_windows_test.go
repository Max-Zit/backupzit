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
)

// newVHDPath is the file a New-VHD script creates.
func newVHDPath(t *testing.T, script string) string {
	t.Helper()
	rest, ok := strings.CutPrefix(script, "New-VHD -Path '")
	i := strings.Index(rest, "' -SizeBytes ")
	if !ok || i < 0 {
		t.Fatalf("unexpected New-VHD script: %s", script)
	}
	return strings.ReplaceAll(rest[:i], "''", "'")
}

// restoreUntilNewVHD runs a restore of a VM that no longer exists on the
// host up to its first New-VHD, which fails; it returns the file New-VHD was
// asked to create.
func restoreUntilNewVHD(t *testing.T, defaultFolder string, original string, opts RestoreOptions) string {
	t.Helper()
	vm := vmInfo{ID: "5f0c1d2e-3a4b-4c5d-8e9f-0a1b2c3d4e5f", Name: "Win-VM1", Generation: 2, State: "Off", Disks: []vmDisk{{Type: "SCSI", Path: original}}}
	cfg, _ := json.Marshal(vm)
	sn := &repo.Snapshot{Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
		Disks: []repo.GuestDisk{{Key: "scsi0:0", Volume: original, Storage: dirOf(original), Image: 0, Size: 64 << 20}}}}, Images: []repo.DiskImage{{Size: 64 << 20}}}
	originalPS := ps
	t.Cleanup(func() { ps = originalPS })
	var file string
	ps = func(_ context.Context, script string) ([]byte, error) {
		switch {
		case strings.Contains(script, psVMInfo):
			return []byte("[]"), nil // the VM is gone
		case strings.Contains(script, "Where-Object Name -eq"):
			return nil, nil
		case script == `(Get-VMHost).VirtualHardDiskPath`:
			return []byte(defaultFolder + "\r\n"), nil
		case strings.HasPrefix(script, "New-VHD -Path "):
			file = newVHDPath(t, script)
			return nil, errors.New("injected New-VHD failure")
		}
		t.Errorf("unexpected PowerShell call: %s", script)
		return nil, errors.New("unexpected PowerShell call")
	}
	opts.VMID = 42
	if _, err := Restore(context.Background(), nil, sn, opts); err == nil || !strings.Contains(err.Error(), "injected New-VHD failure") {
		t.Fatalf("expected the injected failure, got %v", err)
	}
	if file == "" {
		t.Fatal("New-VHD was not called")
	}
	return file
}

// inFolder reports whether file is directly in dir, or in a staging folder
// of ours directly in dir (used where others may change dir).
func inFolder(file, dir string) bool {
	d := filepath.Dir(file)
	return strings.EqualFold(d, dir) || strings.EqualFold(filepath.Dir(d), dir) && strings.HasPrefix(filepath.Base(d), "backupzit-restore-")
}

func TestRecreatedVMGetsItsDisksBackWhereTheyWere(t *testing.T) {
	root := t.TempDir()
	def := filepath.Join(root, "default")
	if err := os.Mkdir(def, 0o700); err != nil {
		t.Fatal(err)
	}
	origDir := filepath.Join(root, "VMs", "Win-VM1", "Virtual Hard Disks")
	original := filepath.Join(origDir, "Win-VM1.vhdx")

	t.Run("original folder and name", func(t *testing.T) {
		file := restoreUntilNewVHD(t, def, original, RestoreOptions{})
		if filepath.Base(file) != "Win-VM1.vhdx" || !inFolder(file, origDir) {
			t.Fatalf("disk written to %s, want %s", file, original)
		}
		// The failed restore removes the folders it created, and nothing
		// went into the default folder.
		if _, err := os.Stat(filepath.Join(root, "VMs")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("folders created by the failed restore are left: %v", err)
		}
		if e, _ := os.ReadDir(def); len(e) != 0 {
			t.Errorf("default folder used: %v", e)
		}
	})

	t.Run("an existing file is kept", func(t *testing.T) {
		if err := os.MkdirAll(origDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(original, []byte("left from the deleted VM"), 0o600); err != nil {
			t.Fatal(err)
		}
		file := restoreUntilNewVHD(t, def, original, RestoreOptions{})
		if strings.EqualFold(file, original) || !strings.HasPrefix(filepath.Base(file), "Win-VM1-") || filepath.Ext(file) != ".vhdx" || !inFolder(file, origDir) {
			t.Fatalf("disk written to %s, want a new name next to %s", file, original)
		}
		if b, err := os.ReadFile(original); err != nil || string(b) != "left from the deleted VM" {
			t.Fatalf("existing file changed: %q, %v", b, err)
		}
	})

	t.Run("a chosen folder wins, with the original name", func(t *testing.T) {
		chosen := filepath.Join(root, "chosen")
		file := restoreUntilNewVHD(t, def, original, RestoreOptions{Folder: chosen})
		if filepath.Base(file) != "Win-VM1.vhdx" || !inFolder(file, filepath.Join(chosen, "Win-VM1")) {
			t.Fatalf("disk written to %s, want it in %s", file, filepath.Join(chosen, "Win-VM1"))
		}
	})

	t.Run("a new VM goes to the default folder", func(t *testing.T) {
		file := restoreUntilNewVHD(t, def, original, RestoreOptions{AsNew: true, Name: "Copy"})
		if filepath.Base(file) != "Win-VM1.vhdx" || !inFolder(file, filepath.Join(def, "Copy")) {
			t.Fatalf("disk written to %s, want it in %s", file, filepath.Join(def, "Copy"))
		}
	})

	t.Run("an unusable original folder falls back to the default folder", func(t *testing.T) {
		file := restoreUntilNewVHD(t, def, `Q:\no such drive\Win-VM1.vhdx`, RestoreOptions{})
		if filepath.Base(file) != "Win-VM1.vhdx" || !inFolder(file, filepath.Join(def, "Win-VM1")) {
			t.Fatalf("disk written to %s, want it in %s", file, filepath.Join(def, "Win-VM1"))
		}
	})
}

func TestRecreatedVMKeepsItsFolders(t *testing.T) {
	root := t.TempDir()
	def := filepath.Join(root, "default")
	vmDir := filepath.Join(root, "VMs", "Win-VM1")
	original := filepath.Join(vmDir, "Virtual Hard Disks", "Win-VM1_8C2D6E3F-1A2B-4C5D-9E8F-0123456789AB.avhdx")
	vm := vmInfo{ID: "5f0c1d2e-3a4b-4c5d-8e9f-0a1b2c3d4e5f", Name: "Win-VM1", Generation: 1, State: "Off",
		Disks: []vmDisk{{Type: "SCSI", Path: original}}, ConfigPath: vmDir, SnapshotPath: vmDir, PagingPath: vmDir}
	cfg, _ := json.Marshal(vm)
	sn := &repo.Snapshot{Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
		Disks: []repo.GuestDisk{{Key: "scsi0:0", Volume: original, Image: 0, Size: 64 << 20}}}}, Images: []repo.DiskImage{{Size: 64 << 20}}}
	originalPS, originalWrite := ps, writeDisk
	t.Cleanup(func() { ps, writeDisk = originalPS, originalWrite })
	writeDisk = func(context.Context, *repo.Repository, *repo.DiskImage, string, func(uint64)) error { return nil }
	var create string
	ps = func(_ context.Context, script string) ([]byte, error) {
		switch {
		case strings.Contains(script, psVMInfo):
			return []byte("[]"), nil
		case strings.Contains(script, "Where-Object Name -eq"):
			return nil, nil
		case script == `(Get-VMHost).VirtualHardDiskPath`:
			return []byte(def), nil
		case strings.HasPrefix(script, "New-VHD -Path "):
			return nil, os.WriteFile(newVHDPath(t, script), nil, 0o600)
		case strings.Contains(script, "New-VM -Name "):
			create = script
			return []byte("ID:" + vm.ID), nil
		}
		t.Errorf("unexpected PowerShell call: %s", script)
		return nil, errors.New("unexpected PowerShell call")
	}
	res, err := Restore(context.Background(), nil, sn, RestoreOptions{VMID: 42})
	if err != nil {
		t.Fatal(err)
	}
	// Folders that others may change (as a user's temp folder) are not
	// handed to Hyper-V: then the notes say so.
	others := false
	for _, n := range res.Notes {
		others = others || strings.Contains(n, "other users may change")
	}
	for _, want := range []string{
		"New-VM -Name 'Win-VM1' -Generation 1 ",
		" -Path " + psq(filepath.Join(root, "VMs")) + ";",
		"Set-VM -VM $vm -SnapshotFileLocation " + psq(vmDir) + ";",
		"Set-VM -VM $vm -SmartPagingFilePath " + psq(vmDir) + ";",
	} {
		if !strings.Contains(create, want) && !(others && want != "New-VM -Name 'Win-VM1' -Generation 1 ") {
			t.Errorf("New-VM script lacks %q:\n%s", want, create)
		}
	}
	if len(res.Disks) != 1 || !strings.HasSuffix(res.Disks[0], `Win-VM1.vhdx`) {
		t.Errorf("disks: %v", res.Disks)
	}
	if others {
		t.Logf("temp folder may be changed by others here: %v", res.Notes)
	}
}
