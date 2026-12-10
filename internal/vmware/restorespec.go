package vmware

import (
	"context"
	"errors"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// SpecOptions are the options of a restore of a VM backed up on another
// hypervisor (0.74).
type SpecOptions struct {
	Name       string // "" = the source VM's name, made valid
	Datastore  string // "" = the datastore with the most free space
	Node       string // ESXi host under vCenter ("" = first connected)
	Network    string // port group ("" = "VM Network" or the first)
	Controller string // "lsisas" (default) or "pvscsi"
	NICModel   string // "e1000e" (default) or "vmxnet3"
	KeepMACs   bool
	Start      bool
	Progress   func(done, total uint64)
	Log        func(msg string, kv ...any)
}

// RestoreSpec creates a new VM from s on the host and uploads the disk
// images of sn as VMDK files. It never touches an existing VM.
func (c *Client) RestoreSpec(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, s vmspec.Spec, o SpecOptions) (*RestoreResult, error) {
	return nil, errors.New("restore to VMware from another hypervisor: not implemented yet")
}
