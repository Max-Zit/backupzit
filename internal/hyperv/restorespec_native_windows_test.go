package hyperv

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// Opt-in, like TestRestoreStagingNative: creates disposable, disconnected,
// OS-less VMs from a Spec below the explicitly selected root and removes
// them again. Requires admin and Hyper-V.
func TestRestoreSpecNative(t *testing.T) {
	root := os.Getenv("BACKUPZIT_TEST_RESTORE_ROOT")
	if root == "" {
		t.Skip("BACKUPZIT_TEST_RESTORE_ROOT required for disposable Hyper-V fixtures")
	}
	if !filepath.IsAbs(root) {
		t.Fatal("fixture root must be absolute")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		spec  vmspec.Spec
		check string // PowerShell that prints OK for the new VM $vm
	}{
		{"gen1", vmspec.Spec{Platform: vmspec.Proxmox, Sockets: 1, Cores: 2, MemoryMB: 512, Firmware: vmspec.BIOS, OS: vmspec.OSLinux},
			`if ($vm.Generation -eq 1 -and $vm.ProcessorCount -eq 2 -and -not $vm.DynamicMemoryEnabled -and "$((Get-VMHardDiskDrive -VM $vm)[0].ControllerType)" -eq 'IDE') { 'OK' }`},
		{"gen2", vmspec.Spec{Platform: vmspec.VMware, Sockets: 1, Cores: 1, MemoryMB: 512, Firmware: vmspec.UEFI, SecureBoot: true, TPM: true, OS: vmspec.OSLinux},
			`$fw = Get-VMFirmware -VM $vm; if ($vm.Generation -eq 2 -and "$($fw.SecureBoot)" -eq 'On' -and $fw.SecureBootTemplate -eq 'MicrosoftUEFICertificateAuthority' -and "$($fw.BootOrder[0].BootType)" -eq 'Drive') { 'OK' }`},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			dir, err := os.MkdirTemp(root, "BZSPEC-")
			if err != nil {
				t.Fatal(err)
			}
			be, err := backend.OpenLocal(filepath.Join(dir, "repo"))
			if err != nil {
				t.Fatal(err)
			}
			r, err := repo.Init(ctx, be)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			payload := bytes.Repeat([]byte{0x5a}, diskimg.BlockSize)
			dataID, _, err := r.SaveBlob(ctx, repo.DataBlob, payload)
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]repo.ID, 64)
			ids[0] = dataID
			maps, err := r.SaveBlockMap(ctx, ids)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			sn := &repo.Snapshot{Time: time.Now(), Images: []repo.DiskImage{{Size: 64 << 20, Style: "raw", Partitions: []repo.PartitionImage{{Length: 64 << 20, BlockSize: diskimg.BlockSize, Blocks: 64, Maps: maps, Included: true}}}}}
			s := c.spec
			s.Name = filepath.Base(dir) + "-" + c.name
			s.Disks = []vmspec.Disk{{Image: 0, Size: 64 << 20, Key: "disk0"}}
			s.NICs = []vmspec.NIC{{MAC: "00:15:5d:aa:bb:01"}}
			res, err := RestoreSpec(ctx, r, sn, s, SpecOptions{Folder: dir, KeepMACs: true, Log: func(msg string, kv ...any) { t.Log(msg, kv) }})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
				defer stop()
				if _, err := ps(cleanup, `$vm = Get-VM -Id `+psq(res.ID)+`; if ($vm.Name -ne `+psq(s.Name)+`) { throw 'fixture identity mismatch' }; Remove-VM -VM $vm -Force`); err != nil {
					t.Error(err)
				}
			}()
			t.Logf("restored: %+v", res)
			out, err := ps(ctx, `$vm = Get-VM -Id `+psq(res.ID)+`; `+c.check)
			if err != nil || strings.TrimSpace(string(out)) != "OK" {
				t.Fatalf("VM settings: %q, %v", out, err)
			}
			out, err = ps(ctx, `(Get-VMNetworkAdapter -VM (Get-VM -Id `+psq(res.ID)+`)).MacAddress`)
			if err != nil || strings.TrimSpace(string(out)) != "00155DAABB01" {
				t.Errorf("MAC: %q, %v", out, err)
			}
		})
	}
}
