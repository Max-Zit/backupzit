package pve

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/max-zit/backupzit/internal/vmlock"
)

// SystemVMOptions describe a new VM for restoring a physical or virtual
// machine into Proxmox VE (P2V / V2V).
type SystemVMOptions struct {
	VMID     int // 0 or negative: next free ID
	Name     string
	Storage  string
	DiskSize uint64 // bytes, at least the size of the original disk
	UEFI     bool
	Memory   int // MiB
	Cores    int
	Bridge   string
	Windows  bool
}

// CreateSystemVM creates a stopped VM with one empty VirtIO SCSI disk and
// returns its ID and the disk's device or file path. The VM has Proxmox VE's backup
// lock while the caller writes the disk, so that nobody starts it and no backup
// reads it half written: release gives it free, before the VM is started or
// destroyed. It is never nil and may be called more than once. With an error
// the VM is free already; an ID then is that of a VM to destroy.
func CreateSystemVM(ctx context.Context, o SystemVMOptions) (vmid int, disk string, release func(), err error) {
	release = func() {}
	defer func() {
		if err != nil {
			release()
		}
	}()
	if o.VMID <= 0 {
		id, err := NextID(ctx)
		if err != nil {
			return 0, "", release, err
		}
		o.VMID = id
	}
	unlockVM, err := vmlock.Lock(ctx, vmLockKey(o.VMID))
	if err != nil {
		return 0, "", release, err
	}
	release = sync.OnceFunc(unlockVM)
	if o.Memory <= 0 {
		o.Memory = 2048
	}
	if o.Cores <= 0 {
		o.Cores = 2
	}
	if o.Bridge == "" {
		o.Bridge = "vmbr0"
	}
	if o.Name == "" {
		o.Name = fmt.Sprintf("restored-%d", o.VMID)
	}
	stores, err := readStorage()
	if err != nil {
		return 0, "", release, err
	}
	st, ok := stores[o.Storage]
	if !ok || !st.usable(LocalNode()) || !st.has("images") {
		return 0, "", release, fmt.Errorf("storage %q cannot hold VM disks on this node", o.Storage)
	}
	// Round up with some room for the backup GPT and alignment.
	gib := (o.DiskSize + 64<<20 + (1<<30 - 1)) >> 30
	if gib == 0 {
		gib = 1
	}
	ostype := "l26"
	if o.Windows {
		ostype = "win11"
	}
	args := []string{"create", strconv.Itoa(o.VMID), "--name", o.Name, "--memory", strconv.Itoa(o.Memory), "--cores", strconv.Itoa(o.Cores),
		"--ostype", ostype, "--scsihw", "virtio-scsi-single", "--net0", "virtio,bridge=" + o.Bridge,
		"--scsi0", fmt.Sprintf("%s:%d", o.Storage, gib), "--boot", "order=scsi0", "--agent", "enabled=1",
		"--description", systemVMUnfinished}
	if o.UEFI {
		args = append(args, "--bios", "ovmf", "--machine", "q35", "--efidisk0", o.Storage+":1,efitype=4m,pre-enrolled-keys=0")
	}
	// x86-64-v2-AES is the CPU type Proxmox VE 8 and 9 give new VMs: RHEL 9 and
	// its clones, and Windows 11, do not boot on the old default kvm64 (the
	// kernel stops right after "Probing EDD"). Older Proxmox VE versions do
	// not know it and keep their default.
	if _, err := command(ctx, "qm", append(args, "--cpu", "x86-64-v2-AES")...); err != nil {
		if !cpuRefused(err) {
			return 0, "", release, err
		}
		if _, err := command(ctx, "qm", args...); err != nil {
			return 0, "", release, err
		}
	}
	g := Guest{VMID: o.VMID, Name: o.Name, Type: "qemu", Status: "stopped"}
	if err := lockGuest(ctx, g); err != nil {
		return o.VMID, "", release, err
	}
	release = sync.OnceFunc(func() { unlockGuest(g); unlockVM() })
	cfg, err := command(ctx, "qm", "config", strconv.Itoa(o.VMID))
	if err != nil {
		return o.VMID, "", release, err
	}
	m := regexp.MustCompile(`(?m)^scsi0: ([^,\s]+)`).FindSubmatch(cfg)
	if m == nil {
		return o.VMID, "", release, fmt.Errorf("new VM %d has no disk", o.VMID)
	}
	path, err := volumePath(ctx, string(m[1]))
	if err != nil {
		return o.VMID, "", release, err
	}
	if st.Type == "lvm" || st.Type == "lvmthin" {
		_, vol, _ := strings.Cut(string(m[1]), ":")
		_, _ = command(ctx, "lvchange", "-ay", st.Props["vgname"]+"/"+vol)
	}
	return o.VMID, path, release, nil
}

// systemVMUnfinished is the description of the VM until its restore has ended: after
// a crash or power loss in between it says what the VM is.
const systemVMUnfinished = "The restore by BackupZit into this VM was not finished. If none is running, delete the VM and restore again."

// FinishSystemVM says in the description of the VM, which is free again, that the
// restore is complete.
func FinishSystemVM(ctx context.Context, vmid int) error {
	_, err := command(ctx, "qm", "set", strconv.Itoa(vmid), "--description", "Restored by BackupZit")
	return err
}

// DestroyVM removes a VM created for a restore that failed.
func DestroyVM(ctx context.Context, vmid int) {
	_, _ = command(ctx, "qm", "destroy", strconv.Itoa(vmid), "--purge")
}

// StartVM starts a VM.
func StartVM(ctx context.Context, vmid int) error {
	_, err := command(ctx, "qm", "start", strconv.Itoa(vmid))
	return err
}

// cpuMention finds the cpu option (cpu, cpu.cputype, cputype) in a message.
var cpuMention = regexp.MustCompile(`(?i)\bcpu\b|cputype`)

// cpuRefused tells whether a failed qm create with --cpu x86-64-v2-AES was
// refused for the CPU type (an older Proxmox VE that does not know it), by
// qm's own message: the command line in the error names --cpu every time,
// and a missing storage or a taken ID must not be retried without it.
func cpuRefused(err error) bool {
	msg := err.Error()
	// --cpu x86-64-v2-AES is the last argument: qm's message follows it.
	if _, after, ok := strings.Cut(msg, "x86-64-v2-AES: "); ok {
		msg = after
	}
	return cpuMention.MatchString(msg)
}
