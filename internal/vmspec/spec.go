// Package vmspec describes a backed-up VM independently of the hypervisor it
// was backed up on, so that a VM restore can create it on another platform
// (0.74: Proxmox VE, Hyper-V and VMware in every direction).
//
// FromGuest reads the platform's own configuration stored with the backup
// (repo.Guest.Config) into a Spec; a target platform's RestoreSpec creates a
// VM from the Spec and writes the backed-up disk images
// (repo.Snapshot.Images) into its own disk format. A Spec never carries
// anything that only means something on the source host (paths, storage IDs,
// passed-through devices, hook scripts): the target chooses those.
package vmspec

// Platforms.
const (
	Proxmox = "proxmox"
	HyperV  = "hyperv"
	VMware  = "vmware"
)

// Firmware.
const (
	BIOS = "bios"
	UEFI = "uefi"
)

// OS families.
const (
	OSWindows = "windows"
	OSLinux   = "linux"
	OSOther   = "other"
)

// Spec is what a target platform needs to create the VM.
type Spec struct {
	// Platform is the platform the backup was made on.
	Platform string `json:"platform"`
	// Name is the VM's name on the source.
	Name string `json:"name"`
	// Sockets and Cores: the virtual CPUs are Sockets × Cores (Sockets ≥ 1).
	Sockets int `json:"sockets"`
	Cores   int `json:"cores"`
	// MemoryMB is the memory to give the VM. Dynamic / ballooned memory on
	// the source becomes this fixed size: its maximum, or the startup size
	// when the maximum is unbounded (a Note says so).
	MemoryMB int `json:"memory_mb"`
	// Firmware is BIOS or UEFI.
	Firmware   string `json:"firmware"`
	SecureBoot bool   `json:"secure_boot,omitempty"`
	// TPM: the source VM had a virtual TPM. Its state never moves to another
	// platform (BitLocker or other keys sealed to it need their recovery
	// key); the target adds an empty TPM when it can.
	TPM bool `json:"tpm,omitempty"`
	// OS is OSWindows, OSLinux or OSOther; OSHint the source's own type
	// string (Proxmox ostype, VMware guestOS, Hyper-V: empty).
	OS     string `json:"os"`
	OSHint string `json:"os_hint,omitempty"`
	// Disks in boot order: the first is the boot disk.
	Disks []Disk `json:"disks"`
	NICs  []NIC  `json:"nics"`
	// Notes are things the user must know about the conversion (dynamic
	// memory made fixed, TPM state not carried, checkpoints not carried,
	// devices left out). Targets add their own to the restore result.
	Notes []string `json:"notes,omitempty"`
}

// NoteTPM is the note FromGuest adds when the source VM had a virtual TPM.
// A target that reports what became of the TPM says it again in its own
// words; the restore then shows only the target's note.
const NoteTPM = "the virtual TPM's state is not carried: BitLocker and other keys sealed to it need their recovery key"

// Disk is one virtual disk of the VM.
type Disk struct {
	// Image is the index of the disk's data in repo.Snapshot.Images.
	Image int `json:"image"`
	// Size is the disk's size in bytes (the image's size).
	Size uint64 `json:"size"`
	// Key is the disk's name on the source (scsi0, "Hard disk 1", the VHDX
	// file name), for messages.
	Key string `json:"key"`
}

// NIC is one network adapter.
type NIC struct {
	// MAC is the source's address ("" when it had none recorded). Targets
	// keep it only when the restore asks to (KeepMACs): a VM restored next
	// to its running original must not share its address.
	MAC string `json:"mac,omitempty"`
}

// VCPUs is the number of virtual CPUs.
func (s Spec) VCPUs() int {
	n := s.Sockets * s.Cores
	if n < 1 {
		return 1
	}
	return n
}
