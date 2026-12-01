package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/max-zit/backupzit/internal/repo"
)

// maxGuestState bounds the guest state file read into memory (Hyper-V
// creates them with 4 MiB).
const maxGuestState = 256 << 20

// saveTPM stores the vTPM of a Generation 2 VM: its guest state file (VMGS,
// which holds the vTPM and the UEFI variables) as a blob, and its key
// protector, in vm.GuestState and vm.KeyProtector.
func saveTPM(ctx context.Context, r *repo.Repository, vm *vmInfo) error {
	out, err := ps(ctx, `$vm = Get-VM -Id `+psq(vm.ID)+`; [pscustomobject]@{ kp = [Convert]::ToBase64String((Get-VMKeyProtector -VM $vm));
 gs = "$(@(Get-ChildItem (Join-Path $vm.ConfigurationLocation 'Virtual Machines') -Filter ($vm.Id.Guid + '.vmgs'))[0].FullName)" } | ConvertTo-Json -Compress`)
	if err != nil {
		return err
	}
	var info struct{ KP, GS string }
	if err := json.Unmarshal(out, &info); err != nil {
		return err
	}
	if info.KP == "" || info.GS == "" {
		return errors.New("no key protector or guest state file")
	}
	f, err := os.Open(info.GS) // shared with the running VM
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGuestState+1))
	if err != nil {
		return err
	}
	if len(data) > maxGuestState {
		return fmt.Errorf("guest state file %s is larger than %d MiB", info.GS, maxGuestState>>20)
	}
	id, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
	if err != nil {
		return err
	}
	vm.GuestState, vm.KeyProtector = id.String(), info.KP
	return nil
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
