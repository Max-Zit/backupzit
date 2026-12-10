package pve

import (
	"context"
	"errors"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// SpecOptions are the options of a restore of a VM backed up on another
// hypervisor (0.74).
type SpecOptions struct {
	// NewVMID: 0 or -1 = next free ID, otherwise this ID (must be free).
	NewVMID    int
	Name       string // "" = the source VM's name, made valid
	Storage    string // storage ID for the disks ("" = first that holds images)
	Network    string // bridge ("" = vmbr0)
	Controller string // "sata" (default) or "scsi" (VirtIO SCSI)
	NICModel   string // "e1000e" (default) or "virtio"
	KeepMACs   bool
	Start      bool
	Log        func(msg string, kv ...any)
	Progress   func(done, total uint64)
}

// RestoreSpec creates a new Proxmox VM from s and writes the disk images of
// sn into it. It never touches an existing guest.
func RestoreSpec(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, s vmspec.Spec, o SpecOptions) (*RestoreResult, error) {
	return nil, errors.New("restore to Proxmox VE from another hypervisor: not implemented yet")
}
