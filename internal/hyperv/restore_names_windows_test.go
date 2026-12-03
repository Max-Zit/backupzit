package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/sys/windows"
)

// #97: the files a restore chooses for its disks. A name that is taken (a
// file of an earlier VM, or another disk of the same restore) gets a
// suffix; a folder that cannot be used leaves the disk in the VM's folder.
func TestDiskPlacer(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Data"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{`Data\a.vhdx`, "scsi0-2.vhdx", "notafolder.vhdx", "c.vhdx"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	vf, err := fsutil.PinFolder(root, false)
	if err != nil {
		t.Fatal(err)
	}
	var held []*fsutil.Pinned
	defer func() {
		for _, h := range held {
			_ = h.Close()
		}
		_ = vf.Close()
	}()
	p := newDiskPlacer(vf, true, func(h *fsutil.Pinned) { held = append(held, h) })
	suffix := `-\d{10}`
	// An existing folder is used only if nobody but administrators may
	// change it: whether the test user's own folder counts depends on the
	// user (an administrator's does).
	data, err := fsutil.PinFolder(filepath.Join(root, "Data"), false)
	if err != nil {
		t.Fatal(err)
	}
	dataOK := !data.OthersMayChange()
	_ = data.Close()
	wantData, wantNotes := `Data\\a`+suffix+`\.vhdx`, 1
	if !dataOK {
		wantData, wantNotes = `a\.vhdx`, 2
	}
	for _, c := range []struct {
		key  string
		rel  []string
		want string // regular expression for the path below root
	}{
		{"scsi0:0", []string{"Virtual Hard Disks", "Win-VM1.vhdx"}, `Virtual Hard Disks\\Win-VM1\.vhdx`},
		// Same name from another folder of the original VM, other case.
		{"scsi0:1", []string{"virtual hard disks", "WIN-VM1.vhdx"}, `Virtual Hard Disks\\WIN-VM1` + suffix + `\.vhdx`},
		// A file of an earlier VM in an existing folder.
		{"scsi1:0", []string{"Data", "a.vhdx"}, wantData},
		// Old backups and unusable names: named after the controller.
		{"scsi0:3", nil, `scsi0-3\.vhdx`},
		{"scsi0:2", nil, `scsi0-2` + suffix + `\.vhdx`},
		// A "folder" that is a file: the disk goes into the VM's folder.
		{"ide0:0", []string{"notafolder.vhdx", "b.vhdx"}, `b\.vhdx`},
		// Too long for Windows paths: as before.
		{"ide0:1", []string{strings.Repeat("x", 100), strings.Repeat("y", 100), strings.Repeat("z", 95) + ".vhdx"}, `ide0-1\.vhdx`},
		// Taken twice: a counter after the suffix.
		{"scsi2:0", []string{"c.vhdx"}, `c` + suffix + `\.vhdx`},
		{"scsi2:1", []string{"C.vhdx"}, `C` + suffix + `-2\.vhdx`},
	} {
		got, err := p.file(c.key, c.rel)
		if err != nil {
			t.Fatalf("%s: %v", c.key, err)
		}
		rel, err := filepath.Rel(root, got)
		if err != nil || !regexp.MustCompile(`^`+c.want+`$`).MatchString(rel) {
			t.Errorf("%s %q: file %s, want %s below the VM's folder", c.key, c.rel, got, c.want)
		}
	}
	if len(p.made) != 1 || p.made[0] != filepath.Join(root, "Virtual Hard Disks") {
		t.Errorf("folders made: %q", p.made)
	}
	if fi, err := os.Stat(filepath.Join(root, "Virtual Hard Disks")); err != nil || !fi.IsDir() {
		t.Errorf("Virtual Hard Disks: %v", err)
	}
	if len(p.notes) != wantNotes || !strings.Contains(p.notes[len(p.notes)-1], "notafolder.vhdx cannot be used") {
		t.Errorf("notes: %q", p.notes)
	}
}

var newVHDPath = regexp.MustCompile(`^New-VHD -Path '((?:[^']|'')*)' `)

// #97: a VM restored after it was deleted, or as a new VM, gets its disk
// back under its own name in its own folder below the VM's folder; when
// the restore fails, the disk and the folder made for it are removed
// again. A restore in place keeps naming the disks after their controller
// location in its staging folder.
func TestRestoreKeepsDiskNames(t *testing.T) {
	// The restore makes folders only the system and administrators may
	// change; without elevation it falls back to a staging folder.
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("the restore's own folders need an elevated test: run as administrator")
	}
	for _, c := range []struct {
		name   string
		exists bool // the original VM is still there
		opts   RestoreOptions
		want   string // regular expression for the disk's path below the folder for the disks
	}{
		{"recreate", false, RestoreOptions{}, `Win-VM1\\Virtual Hard Disks\\Win-VM1\.vhdx`},
		{"as new", true, RestoreOptions{AsNew: true, Name: "Win-VM1 copy"}, `Win-VM1 copy\\Virtual Hard Disks\\Win-VM1\.vhdx`},
		{"in place", true, RestoreOptions{Overwrite: true}, `backupzit-restore-[0-9a-f]{16}\\scsi0-0\.vhdx`},
	} {
		t.Run(c.name, func(t *testing.T) {
			folder := t.TempDir()
			orig := filepath.Join(folder, "Win-VM1")
			if c.exists {
				// The original VM's disk, in the layout of the issue.
				if err := os.MkdirAll(filepath.Join(orig, "Virtual Hard Disks"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(orig, "Virtual Hard Disks", "Win-VM1.vhdx"), []byte("original disk"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			vm := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca3", Name: "Win-VM1", Generation: 2, State: "Running", Path: orig,
				Disks: []vmDisk{{Type: "SCSI", Path: filepath.Join(orig, "Virtual Hard Disks", "Win-VM1.vhdx")}}}
			cfg, _ := json.Marshal(vm)
			sn := &repo.Snapshot{Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
				Disks: []repo.GuestDisk{{Key: "scsi0:0", Volume: vm.Disks[0].Path, Image: 0, Size: 64 << 20}}}},
				Images: []repo.DiskImage{{Size: 64 << 20}}}
			originalPS := ps
			defer func() { ps = originalPS }()
			var created string
			ps = func(_ context.Context, script string) ([]byte, error) {
				switch {
				case strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
					return []byte("0"), nil // the name of the restored VM is free
				case strings.Contains(script, psVMInfo), strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
					if c.exists && strings.Contains(script, psVMInfo) {
						return cfg, nil
					}
					return nil, nil // the VM was deleted
				case strings.HasPrefix(script, "New-VHD -Path "):
					m := newVHDPath.FindStringSubmatch(script)
					if m == nil {
						t.Fatalf("New-VHD: %s", script)
					}
					created = strings.ReplaceAll(m[1], "''", "'")
					// Not a VHD: writing it fails, as a failed restore would.
					return nil, os.WriteFile(created, []byte("invalid VHD"), 0o600)
				}
				t.Errorf("unexpected PowerShell call: %s", script)
				return nil, errors.New("unexpected PowerShell call")
			}
			opts := c.opts
			opts.VMID = 42
			if !opts.Overwrite {
				opts.Folder = folder
			}
			if _, err := Restore(context.Background(), nil, sn, opts); err == nil {
				t.Fatal("expected the write to fail")
			}
			base := folder
			if opts.Overwrite {
				base = filepath.Join(orig, "Virtual Hard Disks") // next to the VM's disks
			}
			if rel, err := filepath.Rel(base, created); err != nil || !regexp.MustCompile(`^`+c.want+`$`).MatchString(rel) {
				t.Errorf("disk created as %s, want %s below %s", created, c.want, base)
			}
			// Only what was there before is left: the VM's folder (as before
			// 0.64) and the original disk.
			var left []string
			_ = filepath.WalkDir(folder, func(p string, d fs.DirEntry, err error) error {
				if rel, _ := filepath.Rel(folder, p); rel != "." && err == nil {
					left = append(left, rel)
				}
				return nil
			})
			want := `Win-VM1`
			switch {
			case c.exists && opts.Overwrite:
				want = `Win-VM1|Win-VM1\Virtual Hard Disks|Win-VM1\Virtual Hard Disks\Win-VM1.vhdx`
			case c.exists:
				want = `Win-VM1|Win-VM1\Virtual Hard Disks|Win-VM1\Virtual Hard Disks\Win-VM1.vhdx|Win-VM1 copy`
			}
			if got := strings.Join(left, "|"); got != want {
				t.Errorf("left after the failed restore: %s, want %s", got, want)
			}
		})
	}
}

// S2 (0.69): a restore as a new VM with a name a VM on the host already has
// stops before it makes a folder or reads a disk.
func TestRestoreAsNewRefusesTakenNameFirst(t *testing.T) {
	folder := t.TempDir()
	vm := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca3", Name: "Win-VM1", Generation: 2, State: "Running", Path: filepath.Join(folder, "Win-VM1"),
		Disks: []vmDisk{{Type: "SCSI", Path: filepath.Join(folder, "Win-VM1", "Win-VM1.vhdx")}}}
	cfg, _ := json.Marshal(vm)
	sn := &repo.Snapshot{Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
		Disks: []repo.GuestDisk{{Key: "scsi0:0", Volume: vm.Disks[0].Path, Image: 0, Size: 64 << 20}}}},
		Images: []repo.DiskImage{{Size: 64 << 20}}}
	originalPS := ps
	defer func() { ps = originalPS }()
	ps = func(_ context.Context, script string) ([]byte, error) {
		switch {
		case strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq 'Taken VM')"):
			return []byte("1"), nil
		case strings.Contains(script, psVMInfo):
			return cfg, nil
		}
		t.Errorf("unexpected PowerShell call before the name check: %s", script)
		return nil, errors.New("unexpected PowerShell call")
	}
	_, err := Restore(context.Background(), nil, sn, RestoreOptions{VMID: 42, AsNew: true, Name: "Taken VM", Folder: folder})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("restore with a taken name: %v", err)
	}
	if entries, _ := os.ReadDir(folder); len(entries) != 0 {
		t.Errorf("left in the folder: %d entries", len(entries))
	}
}
