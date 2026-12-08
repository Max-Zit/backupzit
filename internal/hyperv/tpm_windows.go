package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// maxGuestState bounds the guest state file read into memory (Hyper-V
// creates them with 4 MiB).
const maxGuestState = 256 << 20

// maxVMConfig bounds the VM's configuration file read into memory (a
// Hyper-V configuration is tens of KiB).
const maxVMConfig = 16 << 20

// readVMConfig reads the VM's configuration file (VMCX). It runs before the
// backup's checkpoint is created: Hyper-V writes every checkpoint into the
// configuration, and a configuration that names a checkpoint that is not
// part of the backup cannot be imported back (#100). Between backups (the
// previous checkpoint removed, its disks merged) the file references no
// checkpoint of BackupZit's; user checkpoints still do, and such a restore
// creates the VM anew.
func readVMConfig(ctx context.Context, vm vmInfo) ([]byte, error) {
	out, err := ps(ctx, `$vm = Get-VM -Id `+psq(vm.ID)+`; "$(@(Get-ChildItem (Join-Path $vm.ConfigurationLocation 'Virtual Machines') -Filter ($vm.Id.Guid + '.vmcx'))[0].FullName)"`)
	if err != nil {
		return nil, err
	}
	p := strings.TrimSpace(string(out))
	if p == "" {
		return nil, errors.New("no configuration file found")
	}
	f, err := os.Open(p) // #nosec G304 -- the path is the one Hyper-V reports for this VM's configuration (Get-VM); the agent runs on the Hyper-V host
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxVMConfig+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxVMConfig {
		return nil, fmt.Errorf("configuration file %s is larger than %d MiB", p, maxVMConfig>>20)
	}
	return data, nil
}

// saveTPM stores the vTPM of a Generation 2 VM: its guest state file (VMGS,
// which holds the vTPM and the UEFI variables) as a blob, its key protector
// and its configuration file (VMCX, read by readVMConfig before the
// backup's checkpoint), in vm.GuestState, vm.KeyProtector and vm.VMConfig.
//
// The guest state comes from the backup's own checkpoint (checkpoint, its
// name) when the disks were read from one: Hyper-V writes that copy when
// the checkpoint is taken, while the file in the VM's own folder is written
// when the VM starts, so keys the guest created since may be missing from
// it (#100). The checkpoint's runtime state file (VMRS) goes with them: the
// configuration names one, and Import-VM refuses one that is missing or
// empty. Without a checkpoint of the backup ("") the VM's own files are
// used, never another (older, user's) checkpoint's (0.72 review R1-7). The
// configuration is what brings a deleted VM back by Import-VM, which is the
// only way Hyper-V keeps the vTPM.
func saveTPM(ctx context.Context, r *repo.Repository, vm *vmInfo, vmcx []byte, checkpoint string) error {
	cpSel := `$cp = $null;`
	if checkpoint != "" {
		cpSel = `$cp = @(Get-VMSnapshot -VM $vm | Where-Object Name -eq ` + psq(checkpoint) + `)[0];`
	}
	out, err := ps(ctx, `$vm = Get-VM -Id `+psq(vm.ID)+`; `+cpSel+`
[pscustomobject]@{ kp = [Convert]::ToBase64String((Get-VMKeyProtector -VM $vm));
 gs = "$(@(Get-ChildItem (Join-Path $vm.ConfigurationLocation 'Virtual Machines') -Filter ($vm.Id.Guid + '.vmgs'))[0].FullName)";
 rs = "$(@(Get-ChildItem (Join-Path $vm.ConfigurationLocation 'Virtual Machines') -Filter ($vm.Id.Guid + '.VMRS'))[0].FullName)";
 cpgs = $(if (-not $cp) { "" } else { try { "$((Join-Path (Join-Path $cp.Path 'Snapshots') ("$($cp.Id)" + '.vmgs')))" } catch { "" } });
 cprs = $(if (-not $cp) { "" } else { try { "$((Join-Path (Join-Path $cp.Path 'Snapshots') ("$($cp.Id)" + '.VMRS')))" } catch { "" } }) } | ConvertTo-Json -Compress`)
	if err != nil {
		return err
	}
	var info struct{ KP, GS, RS, CPGS, CPRS string }
	if err := json.Unmarshal(out, &info); err != nil {
		return err
	}
	if info.KP == "" || info.GS == "" {
		return errors.New("no key protector or guest state file")
	}
	gsPath, rsPath := info.GS, info.RS
	if info.CPGS != "" {
		if _, err := os.Stat(info.CPGS); err == nil {
			gsPath = info.CPGS // the checkpoint's copy is the fresh one
			rsPath = info.CPRS
		}
	}
	f, err := os.Open(gsPath) // #nosec G304 -- the path is the one Hyper-V reports for this VM (Get-VM/Get-VMSnapshot); the agent runs on the Hyper-V host
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGuestState+1))
	if err != nil {
		return err
	}
	if len(data) > maxGuestState {
		return fmt.Errorf("guest state file %s is larger than %d MiB", gsPath, maxGuestState>>20)
	}
	id, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
	if err != nil {
		return err
	}
	vm.GuestState, vm.KeyProtector = id.String(), info.KP
	if len(vmcx) > 0 {
		cxID, _, err := r.SaveBlob(ctx, repo.DataBlob, vmcx)
		if err != nil {
			return err
		}
		vm.VMConfig = cxID.String()
	}
	// The runtime state file of the VM's own folder: small for a VM that is
	// off (T4 of the lab test), as big as the memory for one that runs (then
	// the checkpoint's own is used above, or there is no runtime state to
	// save).
	if rsPath != "" {
		if rs, err := readSmallFile(rsPath, maxGuestState); err == nil {
			if rsID, _, err := r.SaveBlob(ctx, repo.DataBlob, rs); err == nil {
				vm.RuntimeState = rsID.String()
			}
		}
	}
	return nil
}

// readSmallFile reads a file up to limit bytes; a bigger one is an error.
func readSmallFile(p string, limit int64) ([]byte, error) {
	f, err := os.Open(p) // #nosec G304 -- the path is the one Hyper-V reports for this VM (Get-VMSnapshot); the agent runs on the Hyper-V host
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d MiB", p, limit>>20)
	}
	return data, nil
}

// tpmRestoreScript returns the PowerShell that gives the new VM $vm a
// vTPM (it prints TPM:new: and the reason). Hyper-V does not take over the
// vTPM of a VM from its guest state file (VMGS) copied into a VM defined
// anew: the VM gets a new vTPM anyway (new endorsement key, persistent keys
// and sealed objects gone; #100, reproduced with tpm2-tools by gtawelt). The
// copy also carried the old VM's UEFI boot entries, which point at devices
// the new VM does not have, so the restored VM did not boot (Linux guests
// without a fallback boot path). Until the VM can be brought back with
// Import-VM, which keeps the vTPM, the new VM gets a new vTPM and the
// restore says so. The backup still saves the guest state for that.
// setup goes where the VM is configured; finish and cleanup are empty.
func tpmRestoreScript(_ context.Context, _ *repo.Repository, cfg vmInfo, _ string) (setup, finish string, cleanup func(), err error) {
	newTPM := `Set-VMKeyProtector -VM $vm -NewLocalKeyProtector; Enable-VMTPM -VM $vm; `
	if cfg.GuestState == "" || cfg.KeyProtector == "" {
		return newTPM + `'TPM:new:the backup has no vTPM state (made before BackupZit 0.48)'; `, "", func() {}, nil
	}
	return newTPM + `'TPM:new:'; `, "", func() {}, nil
}
