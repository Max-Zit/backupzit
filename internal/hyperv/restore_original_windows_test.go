package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/sys/windows"
)

var psQuoted = regexp.MustCompile(`'((?:[^']|'')*)'`)

// #97: a VM recreated after it was deleted, with no folder chosen, comes
// back where it was: its disks in their folders (also one outside the VM's
// folder), its configuration in its folder (New-VM -Path), its checkpoints
// and smart paging file in theirs. A folder that cannot be used leaves the
// VM in the host default folders, as before.
func TestRestoreOriginalFolders(t *testing.T) {
	// The restore makes folders only the system, administrators and
	// Hyper-V administrators may change, and checks the folders it uses.
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("the restore's own folders need an elevated test: run as administrator")
	}
	root := t.TempDir()
	for _, c := range []struct {
		name      string
		vmPath    string // the VM's folder at the backup ("" for the host's default)
		opts      RestoreOptions
		wantDisks []string // the disks' files, below root
		wantPath  string   // New-VM -Path below root ("" for none)
		wantSnap  string   // Set-VM -SnapshotFileLocation below root
		wantNote  string
		otherHost bool // the backup was made on another host
	}{
		{name: "back where it was", vmPath: `VMs\Win-VM1`,
			wantDisks: []string{`VMs\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`, `Data\Win-VM1-data.vhdx`},
			wantPath:  `VMs`, wantSnap: `Checkpoints`},
		{name: "original volume missing", vmPath: `Q:\VMs\Win-VM1`,
			wantDisks: []string{`Default\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`, `Default\Win-VM1\Win-VM1-data.vhdx`},
			wantSnap:  `Checkpoints`, wantNote: `the VM's original folder Q:\VMs\Win-VM1 cannot be used`},
		{name: "in the host default folder", vmPath: "",
			wantDisks: []string{`Default\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`, `Default\Win-VM1\Win-VM1-data.vhdx`},
			wantSnap:  `Checkpoints`},
		{name: "folder chosen", vmPath: `VMs\Win-VM1`, opts: RestoreOptions{Folder: `Chosen`},
			wantDisks: []string{`Chosen\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`, `Chosen\Win-VM1\Win-VM1-data.vhdx`}},
		// Our version: the folders of another host are not used.
		{name: "backup of another host", vmPath: `VMs\Win-VM1`, otherHost: true,
			wantDisks: []string{`Default\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`, `Default\Win-VM1\Win-VM1-data.vhdx`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(root, strings.ReplaceAll(c.name, " ", "-"))
			abs := func(p string) string {
				if p == "" || filepath.IsAbs(p) {
					return p
				}
				return filepath.Join(dir, p)
			}
			vmPath := abs(c.vmPath)
			sys := vmPath
			if sys == "" {
				sys = abs(`Default\Win-VM1`)
			}
			vm := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4", Name: "Win-VM1", Generation: 2, State: "Off",
				Path: vmPath, SnapshotPath: abs(`Checkpoints`),
				Disks: []vmDisk{
					{Type: "SCSI", Number: 0, Location: 0, Path: filepath.Join(sys, "Virtual Hard Disks", "Win-VM1.vhdx")},
					{Type: "SCSI", Number: 0, Location: 1, Path: abs(`Data\Win-VM1-data.vhdx`)},
				}}
			cfg, _ := json.Marshal(vm)
			here, _ := os.Hostname()
			if c.otherHost {
				here = "OTHER-HV"
			}
			sn := &repo.Snapshot{Hostname: here, Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
				Disks: []repo.GuestDisk{{Key: "scsi0:0", Image: 0, Size: 64 << 20}, {Key: "scsi0:1", Image: 1, Size: 32 << 20}}}},
				Images: []repo.DiskImage{{Size: 64 << 20}, {Size: 32 << 20}}}
			originalPS, originalWrite := ps, writeDisk
			defer func() { ps, writeDisk = originalPS, originalWrite }()
			writeDisk = func(context.Context, *repo.Repository, *repo.DiskImage, string, func(uint64)) error { return nil }
			var disks []string
			var newVM string
			ps = func(_ context.Context, script string) ([]byte, error) {
				switch {
				case strings.HasSuffix(script, ").Count"):
					return []byte("0"), nil // no VM has the new name yet
				case strings.Contains(script, psVMInfo), strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
					return nil, nil // the VM was deleted
				case script == `(Get-VMHost).VirtualHardDiskPath`:
					return []byte(abs("Default")), nil
				case strings.HasPrefix(script, "New-VHD -Path "):
					f := strings.ReplaceAll(newVHDPath.FindStringSubmatch(script)[1], "''", "'")
					disks = append(disks, f)
					return nil, os.WriteFile(f, nil, 0o600)
				case strings.HasPrefix(script, "$vm = New-VM "):
					newVM = script
					return []byte("ID:" + vm.ID), nil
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
			for i, want := range c.wantDisks {
				if i >= len(disks) || !strings.EqualFold(disks[i], abs(want)) {
					t.Errorf("disks %q, want %q below %s", disks, c.wantDisks, dir)
					break
				}
			}
			path := regexp.MustCompile(`-NoVHD -Path ('(?:[^']|'')*')`).FindStringSubmatch(newVM)
			switch {
			case c.wantPath == "" && path != nil:
				t.Errorf("New-VM -Path %s, want none", path[1])
			case c.wantPath != "" && (path == nil || !strings.EqualFold(psQuoted.FindStringSubmatch(path[1])[1], abs(c.wantPath))):
				t.Errorf("New-VM: %s, want -Path %s", newVM, abs(c.wantPath))
			}
			snap := regexp.MustCompile(`-SnapshotFileLocation ('(?:[^']|'')*')`).FindStringSubmatch(newVM)
			switch {
			case c.wantSnap == "" && snap != nil:
				t.Errorf("checkpoints in %s, want the default", snap[1])
			case c.wantSnap != "" && (snap == nil || !strings.EqualFold(psQuoted.FindStringSubmatch(snap[1])[1], abs(c.wantSnap))):
				t.Errorf("New-VM: %s, want -SnapshotFileLocation %s", newVM, abs(c.wantSnap))
			}
			if strings.Contains(newVM, "-SmartPagingFilePath") {
				t.Errorf("smart paging folder set although none was recorded: %s", newVM)
			}
			if notes := strings.Join(res.Notes, "\n"); c.wantNote != "" && !strings.Contains(notes, c.wantNote) {
				t.Errorf("notes %q, want %q", notes, c.wantNote)
			}
		})
	}
}
