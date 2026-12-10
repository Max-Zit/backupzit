package hyperv

import (
	"context"
	"errors"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// RestoreSpec creates a new Hyper-V VM from s (BIOS: generation 1, UEFI:
// generation 2) and writes the disk images of sn as VHDX files. It never
// touches an existing VM.
func RestoreSpec(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, s vmspec.Spec, o SpecOptions) (*RestoreResult, error) {
	return nil, errors.New("restore to Hyper-V from another hypervisor: not implemented yet")
}
