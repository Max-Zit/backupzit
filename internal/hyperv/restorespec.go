package hyperv

import "github.com/max-zit/backupzit/internal/vmspec"

// SpecOptions are the options of a restore of a VM backed up on another
// hypervisor (0.74).
type SpecOptions struct {
	Name     string // "" = the source VM's name, made valid
	Folder   string // folder for the VM and its disks ("" = the host's defaults)
	Network  string // virtual switch ("" = the first external switch, else none)
	KeepMACs bool
	Start    bool
	// Cluster: make the new VM a role of the host's failover cluster.
	Cluster  bool
	Log      func(msg string, kv ...any)
	Progress func(done, total uint64)
}

var _ = vmspec.HyperV
