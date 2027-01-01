package hyperv

import "strings"

// newGenerationID is the script that gives the VM id, which is off, another
// generation ID. An Active Directory domain controller (and other software that
// must know) tells by it that it was taken back in time. Hyper-V gives a new one
// to a new or imported VM and when a checkpoint is applied, but not when the
// disks of a VM are exchanged, as a restore in place does, and it offers no way
// to set one (lab test on Windows 11, 0.89). So a checkpoint of the VM is made
// and applied before the restored disks are attached: nothing in it differs from
// the VM, and disks that stay attached are merged back unchanged.
func newGenerationID(id string) string {
	vm := `(Get-VM -Id ` + psq(id) + `)`
	return strings.Join([]string{
		`$vm = ` + vm,
		`$type = $vm.CheckpointType`,
		`$disks = { (@(Get-VMHardDiskDrive -VM $vm | ForEach-Object { $_.Path }) | Sort-Object) -join "|" }; $before = & $disks`,
		// Checkpoints can be switched off, or be production ones only.
		`Set-VM -VM $vm -CheckpointType Standard`,
		`try { $name = 'BackupZit restore ' + [guid]::NewGuid()`,
		`Checkpoint-VM -VM $vm -SnapshotName $name`,
		`try { Get-VMSnapshot -VM $vm -Name $name | Restore-VMSnapshot -Confirm:$false } ` +
			`finally { Get-VMSnapshot -VM $vm -Name $name -ErrorAction SilentlyContinue | Remove-VMSnapshot -Confirm:$false`,
		`$t = 0; while (("$(` + vm + `.Status)" -match 'Merg' -or (& $disks) -ne $before) -and $t -lt 600) { Start-Sleep 1; $t++ }`,
		`if ($t -ge 600) { throw 'the checkpoint was not merged' } }`,
		`} finally { Set-VM -VM $vm -CheckpointType $type }`,
	}, "; ")
}
