// Package hypinv holds the hypervisor inventory model that the agent
// programs of Proxmox VE, Hyper-V and VMware share: what a node agent
// reports to the console (Inventory, Guest), and the checks a boot test
// runs in the booted copy (Check, ParseChecks). The three hypervisor
// packages fill and consume this model; the package holds no platform
// code of its own, so none of them depends on another.
package hypinv

import "time"

// Guest is a VM or container as listed in the inventory.
type Guest struct {
	VMID int `json:"vmid"`
	// ID is the hypervisor's own identifier when it is not a number
	// (Hyper-V VM GUID); VMID is then derived from it.
	ID string `json:"id,omitempty"`
	// FormerVMID is an earlier number of the same VM (VMware: before
	// vCenter gave it an instance UUID); jobs still naming it are updated.
	FormerVMID int `json:"former_vmid,omitempty"`
	// BIOSUUID (VMware) finds the VM a proxy agent runs in, and so its ESXi
	// host (backups over several proxies).
	BIOSUUID string `json:"bios_uuid,omitempty"`
	Name     string `json:"name"`
	Type     string `json:"type"` // qemu | lxc
	Node     string `json:"node"`
	Status   string `json:"status"`
	MaxDisk  uint64 `json:"maxdisk"`
	MaxMem   uint64 `json:"maxmem"`
	Template bool   `json:"template,omitempty"`
	// Clustered marks a Hyper-V VM that is a role of a failover cluster: it
	// moves between the nodes.
	Clustered bool `json:"clustered,omitempty"`
	// BackupSnapshots are the BackupZit snapshots the VM has now (VMware
	// inventory, 0.56): one that stays after its backup is a leftover the
	// console lists.
	BackupSnapshots []SnapRef `json:"backup_snapshots,omitempty"`
}

// SnapRef is a snapshot by name and creation time.
type SnapRef struct {
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
}

// Inventory is what a node agent reports to the console.
type Inventory struct {
	// Platform is "proxmox" (also when empty), "hyperv" or "vmware".
	Platform string `json:"platform,omitempty"`
	Node     string `json:"node"`
	Cluster  bool   `json:"cluster,omitempty"`
	// ClusterName is the Hyper-V failover cluster this host is a node of.
	ClusterName string   `json:"cluster_name,omitempty"`
	Version     string   `json:"version,omitempty"`
	Guests      []Guest  `json:"guests"`
	Storage     []string `json:"storage"` // storages usable for guest disks on this node
	// StorageInfo describes the storages of Storage (agents 0.53 and newer):
	// the restore form offers each guest only the storages it can go to.
	StorageInfo []StorageInfo `json:"storage_info,omitempty"`
	// Hosts are the ESXi hosts of a vCenter, where VMs can be restored.
	Hosts []string `json:"hosts,omitempty"`
}

// StorageInfo is a storage of a node as the restore form needs it.
type StorageInfo struct {
	ID   string `json:"id"`
	Type string `json:"type"` // zfspool, lvmthin, dir, rbd, ...
	// VMs and Containers tell whether it holds VM disks (content images)
	// and container volumes (rootdir).
	VMs        bool `json:"vms,omitempty"`
	Containers bool `json:"containers,omitempty"`
}
