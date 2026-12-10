package pve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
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
	Controller string // "sata" or "scsi" (VirtIO SCSI); "" = by OS family (specDefaults)
	NICModel   string // "e1000e" or "virtio"; "" = by OS family (specDefaults)
	KeepMACs   bool
	Start      bool
	Log        func(msg string, kv ...any)
	Progress   func(done, total uint64)
}

// Limits of a VM created from a Spec. The Spec comes from a stored backup
// configuration (possibly from another console): every value is checked
// before it reaches a qm argument.
const (
	specMaxSATA    = 6  // sata0..sata5
	specMaxSCSI    = 31 // scsi0..scsi30
	specMaxNICs    = 32 // net0..net31
	specMaxSockets = 16
	specMaxCores   = 256
	specMaxVCPUs   = 1024
	specMinMemory  = 16      // MiB, Proxmox VE's minimum
	specMaxMemory  = 8 << 20 // MiB (8 TiB)
	specMaxDisk    = 1 << 50 // bytes (1 PiB)
	specIDAttempts = 5       // picks of the next free ID
)

// netDir lists the network interfaces of the node (tests replace it).
var netDir = "/sys/class/net"

var (
	// pveNameRe is Proxmox VE's dns-name format of a VM name.
	pveNameRe = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?\.)*[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?$`)
	bridgeRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)
	nameBadRe = regexp.MustCompile(`[^a-zA-Z0-9.-]+`)
)

// ValidSpecName reports whether RestoreSpec accepts n as the chosen VM name
// (the console checks the form with it).
func ValidSpecName(n string) bool {
	return len(n) <= 63 && pveNameRe.MatchString(n)
}

// ValidBridge reports whether RestoreSpec accepts b as a bridge name.
func ValidBridge(b string) bool {
	return bridgeRe.MatchString(b)
}

// specName makes a VM name from another platform valid for Proxmox VE: other
// characters become "-", labels start and end with a letter or digit.
func specName(s string) string {
	s = nameBadRe.ReplaceAllString(s, "-")
	var labels []string
	for _, l := range strings.Split(s, ".") {
		l = strings.Trim(l, "-")
		for strings.Contains(l, "--") {
			l = strings.ReplaceAll(l, "--", "-")
		}
		if l != "" {
			labels = append(labels, l)
		}
	}
	s = strings.Join(labels, ".")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-.")
	}
	if !pveNameRe.MatchString(s) {
		return ""
	}
	return s
}

// normMAC returns a MAC address as Proxmox VE writes it (AA:BB:CC:DD:EE:FF)
// from the forms the platforms store (colons, dashes or none); only unicast
// addresses other than all zeros are accepted.
func normMAC(s string) (string, error) {
	h := strings.NewReplacer(":", "", "-", "", ".", "").Replace(strings.TrimSpace(s))
	if len(h) != 12 {
		return "", fmt.Errorf("invalid MAC address %q", s)
	}
	b := make([]string, 6)
	for i := range b {
		v, err := strconv.ParseUint(h[2*i:2*i+2], 16, 8)
		if err != nil {
			return "", fmt.Errorf("invalid MAC address %q", s)
		}
		b[i] = fmt.Sprintf("%02X", v)
	}
	if strings.Join(b, "") == "000000000000" {
		return "", fmt.Errorf("invalid MAC address %q", s)
	}
	if first, _ := strconv.ParseUint(b[0], 16, 8); first&1 == 1 {
		return "", fmt.Errorf("MAC address %q is a multicast address", s)
	}
	return strings.Join(b, ":"), nil
}

// specOSType is the Proxmox VE ostype for a Spec's OS family and hint
// (Proxmox ostype, VMware guestId; Hyper-V gives none).
func specOSType(s vmspec.Spec) string {
	switch s.OS {
	case vmspec.OSLinux:
		return "l26"
	case vmspec.OSWindows:
	default:
		return "other"
	}
	h := strings.ToLower(s.OSHint)
	has := func(subs ...string) bool {
		for _, x := range subs {
			if strings.Contains(h, x) {
				return true
			}
		}
		return false
	}
	switch {
	// VMware: windows2019srvNext = Server 2022, windows2022srvNext = 2025.
	case has("srvnext", "2022", "2025", "windows11", "windows12", "win11"):
		return "win11"
	case has("windows9", "windows10", "2016", "2019", "win10"):
		return "win10"
	case has("windows8", "2012", "win8"):
		return "win8"
	case has("windows7", "2008", "win7"):
		return "win7"
	case s.TPM || s.SecureBoot:
		return "win11"
	}
	return "win10"
}

// specDefaults is the disk controller and network adapter model of a
// restore that leaves them on automatic: Linux gets VirtIO SCSI and VirtIO,
// which every current Linux kernel has (cloud-image kernels often lack the
// SATA/AHCI driver and then hang at boot); Windows and unknown families get
// SATA and e1000e, whose drivers Windows has built in.
func specDefaults(osFamily string) (bus, model string) {
	if osFamily == vmspec.OSLinux {
		return "scsi", "virtio"
	}
	return "sata", "e1000e"
}

// specStorage chooses the storage for the disks: the given one, or the first
// (by ID) on this node that holds VM disks.
func specStorage(stores map[string]storage, id, node string) (storage, error) {
	if id != "" {
		st, ok := stores[id]
		if !ok || !st.usable(node) {
			return st, fmt.Errorf("storage %q is not available on node %s; choose another storage", id, node)
		}
		if !st.has("images") {
			return st, fmt.Errorf("storage %q does not hold VM disks; choose another storage", id)
		}
		return st, nil
	}
	var ids []string
	for k, st := range stores {
		if k != InstantStorage && st.usable(node) && st.has("images") {
			ids = append(ids, k)
		}
	}
	if len(ids) == 0 {
		return storage{}, fmt.Errorf("no storage on node %s holds VM disks", node)
	}
	slices.Sort(ids)
	return stores[ids[0]], nil
}

// foldSockets lays out vcpus as at most specMaxSockets sockets: one socket
// with all cores if a socket can have them, else the fewest sockets that
// divide vcpus evenly.
func foldSockets(vcpus int) (sockets, cores int, ok bool) {
	for n := 1; n <= specMaxSockets; n++ {
		if vcpus%n == 0 && vcpus/n <= specMaxCores {
			return n, vcpus / n, true
		}
	}
	return 0, 0, false
}

// RestoreSpec creates a new Proxmox VM from s and writes the disk images of
// sn into it. It never touches an existing guest.
func RestoreSpec(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, s vmspec.Spec, o SpecOptions) (*RestoreResult, error) {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}

	// Everything from the Spec and the options is checked before anything
	// is created.
	defBus, defModel := specDefaults(s.OS)
	bus := o.Controller
	switch bus {
	case "":
		bus = defBus
	case "sata", "scsi":
	default:
		return nil, fmt.Errorf("unknown disk controller %q (sata or scsi)", o.Controller)
	}
	model := o.NICModel
	switch model {
	case "":
		model = defModel
	case "e1000e", "virtio":
	default:
		return nil, fmt.Errorf("unknown network adapter model %q (e1000e or virtio)", o.NICModel)
	}
	bridge := o.Network
	if bridge == "" {
		bridge = "vmbr0"
	}
	if !ValidBridge(bridge) {
		return nil, fmt.Errorf("invalid bridge name %q", bridge)
	}
	sockets, cores := max(s.Sockets, 1), max(s.Cores, 1)
	cpuNote := ""
	if sockets > specMaxSockets && cores <= specMaxCores && sockets*cores <= specMaxVCPUs {
		// VMware VMs without cores per socket have one socket per vCPU:
		// the same vCPUs as fewer sockets with more cores.
		if fs, fc, ok := foldSockets(sockets * cores); ok {
			cpuNote = fmt.Sprintf("the VM had %d sockets × %d cores, more sockets than Proxmox VE allows (%d); it gets the same %d vCPUs as %d socket(s) × %d cores",
				sockets, cores, specMaxSockets, sockets*cores, fs, fc)
			sockets, cores = fs, fc
		}
	}
	if sockets > specMaxSockets || cores > specMaxCores || sockets*cores > specMaxVCPUs {
		return nil, fmt.Errorf("the backup describes %d sockets × %d cores: more than a Proxmox VE VM supports here (%d sockets, %d cores, %d vCPUs)",
			s.Sockets, s.Cores, specMaxSockets, specMaxCores, specMaxVCPUs)
	}
	if s.MemoryMB < specMinMemory || s.MemoryMB > specMaxMemory {
		return nil, fmt.Errorf("the backup describes %d MiB of memory: not a valid size (%d to %d MiB)", s.MemoryMB, specMinMemory, specMaxMemory)
	}
	switch s.Firmware {
	case vmspec.BIOS, vmspec.UEFI:
	default:
		return nil, fmt.Errorf("unknown firmware %q in the backup", s.Firmware)
	}
	if len(s.Disks) == 0 {
		return nil, errors.New("the backup describes no disks for this VM")
	}
	if bus == "sata" && len(s.Disks) > specMaxSATA {
		return nil, fmt.Errorf("the VM has %d disks, a SATA controller takes at most %d: restore with the VirtIO SCSI controller", len(s.Disks), specMaxSATA)
	}
	if len(s.Disks) > specMaxSCSI {
		return nil, fmt.Errorf("the VM has %d disks, more than a Proxmox VE VM takes (%d)", len(s.Disks), specMaxSCSI)
	}
	disks := make([]repo.GuestDisk, len(s.Disks))
	seen := map[int]bool{}
	for i, d := range s.Disks {
		if d.Image < 0 || d.Image >= len(sn.Images) {
			return nil, fmt.Errorf("disk %d of the backup (%q) has no image in this restore point", i+1, d.Key)
		}
		if seen[d.Image] {
			return nil, fmt.Errorf("disk %d of the backup (%q) names an image twice", i+1, d.Key)
		}
		seen[d.Image] = true
		size := max(d.Size, sn.Images[d.Image].Size)
		if size == 0 || size > specMaxDisk {
			return nil, fmt.Errorf("disk %d of the backup (%q) has an invalid size %d", i+1, d.Key, size)
		}
		disks[i] = repo.GuestDisk{Key: fmt.Sprintf("%s%d", bus, i), Image: d.Image, Size: size}
	}
	if len(s.NICs) > specMaxNICs {
		return nil, fmt.Errorf("the VM has %d network adapters, more than a Proxmox VE VM takes (%d)", len(s.NICs), specMaxNICs)
	}
	var notes []string
	if cpuNote != "" {
		notes = append(notes, cpuNote)
	}
	macs := make([]string, len(s.NICs))
	if o.KeepMACs {
		for i, n := range s.NICs {
			if n.MAC == "" {
				notes = append(notes, fmt.Sprintf("network adapter %d had no MAC address in the backup and got a new one", i+1))
				continue
			}
			m, err := normMAC(n.MAC)
			if err != nil {
				return nil, fmt.Errorf("network adapter %d: %w", i+1, err)
			}
			macs[i] = m
		}
	}
	name := o.Name
	if name != "" && !ValidSpecName(name) {
		return nil, fmt.Errorf("invalid VM name %q: letters, digits, \"-\" and \".\" only", name)
	}

	stores, err := readStorage()
	if err != nil {
		return nil, fmt.Errorf("read storage configuration: %w", err)
	}
	node := LocalNode()
	st, err := specStorage(stores, o.Storage, node)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(filepath.Join(netDir, bridge)); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("bridge %q does not exist on node %s; choose another network", bridge, node)
	}

	// The next free ID is read before the ID's lock: a parallel restore may
	// have taken the same one meanwhile. Then the ID is picked again (a
	// chosen ID is never changed).
	var (
		target   int
		inv      *Inventory
		unlockVM func()
	)
	for attempt := 1; ; attempt++ {
		target = o.NewVMID
		if target <= 0 {
			if target, err = NextID(ctx); err != nil {
				return nil, fmt.Errorf("find a free ID: %w", err)
			}
		}
		if target < 100 || target > 999999999 {
			return nil, fmt.Errorf("invalid guest ID %d", target)
		}
		unlock, err := vmlock.Lock(ctx, vmLockKey(target))
		if err != nil {
			return nil, err
		}
		if inv, err = GetInventory(ctx); err != nil {
			unlock()
			return nil, fmt.Errorf("list guests: %w", err)
		}
		var taken *Guest
		for i, x := range inv.Guests {
			if x.VMID == target {
				taken = &inv.Guests[i]
			}
		}
		if taken == nil {
			unlockVM = unlock
			break
		}
		unlock()
		if o.NewVMID > 0 || attempt >= specIDAttempts {
			return nil, fmt.Errorf("guest ID %d is already in use (%s on node %s); restore with another ID", target, taken.Type, taken.Node)
		}
	}
	defer unlockVM()
	if name == "" {
		if name = specName(s.Name); name == "" {
			name = fmt.Sprintf("restored-%d", target)
		}
		if s.Name != "" && name != s.Name {
			notes = append(notes, fmt.Sprintf("the VM name %q is not valid on Proxmox VE and became %q", s.Name, name))
		}
	}

	var total uint64
	for _, d := range disks {
		total += d.Size
	}
	var need uint64
	for _, d := range disks {
		need += dataBytes(sn, d)
	}
	if t, avail, err := storageSpace(ctx, st.ID); err != nil {
		o.Log("free space of the storage not checked", "storage", st.ID, "error", err)
	} else if reserve := max(t/20, 1<<30); avail < need+reserve {
		return nil, fmt.Errorf("storage %s has %s free: the restore writes about %s and would leave less than %s; free space or choose another storage",
			st.ID, gib(avail), gib(need), gib(reserve))
	}

	id := strconv.Itoa(target)
	args := []string{"create", id, "--name", name, "--sockets", strconv.Itoa(sockets), "--cores", strconv.Itoa(cores),
		"--memory", strconv.Itoa(s.MemoryMB), "--balloon", "0", "--ostype", specOSType(s)}
	if s.Firmware == vmspec.UEFI {
		keys := "0"
		if s.SecureBoot {
			keys = "1"
		}
		args = append(args, "--bios", "ovmf", "--machine", "q35", "--efidisk0", st.ID+":1,efitype=4m,pre-enrolled-keys="+keys)
	} else {
		args = append(args, "--bios", "seabios")
	}
	if s.TPM {
		args = append(args, "--tpmstate0", st.ID+":1,version=v2.0")
		notes = append(notes, "the VM has a new, empty TPM: the source's TPM state is not carried over (BitLocker and other keys sealed to it need their recovery key)")
	}
	if bus == "scsi" {
		args = append(args, "--scsihw", "virtio-scsi-pci")
	}
	for i := range s.NICs {
		v := model
		if macs[i] != "" {
			v += "=" + macs[i]
		}
		args = append(args, fmt.Sprintf("--net%d", i), v+",bridge="+bridge)
	}
	res := &RestoreResult{VMID: target, Type: "qemu", Name: name, Node: inv.Node, NewMACs: len(s.NICs) > 0 && !o.KeepMACs}

	o.Log("creating VM", "vmid", target, "name", name)
	// x86-64-v2-AES as for CreateSystemVM; older Proxmox VE keeps its default.
	if _, err := command(ctx, "qm", append(args, "--cpu", "x86-64-v2-AES")...); err != nil {
		if !strings.Contains(err.Error(), "cpu") {
			return nil, fmt.Errorf("create VM %d: %w", target, err)
		}
		if _, err := command(ctx, "qm", args...); err != nil {
			return nil, fmt.Errorf("create VM %d: %w", target, err)
		}
	}

	// From here a failure removes what this call created: the volumes it
	// allocated and the new VM (with the EFI and TPM volumes qm create
	// allocated for it), nothing else.
	var allocated []string
	removed := func(err error) error {
		c, cancel := bg()
		defer cancel()
		var left []string
		for _, v := range allocated {
			if _, ferr := command(c, "pvesm", "free", v); ferr != nil {
				left = append(left, v)
			}
		}
		if _, derr := command(c, "qm", "destroy", id, "--destroy-unreferenced-disks", "0"); derr != nil {
			return fmt.Errorf("%w (the new VM %d could not be removed again: %v; remove it by hand)", err, target, derr)
		}
		if len(left) > 0 {
			return fmt.Errorf("%w (the new VM %d was removed again; remove these volumes by hand: %s)", err, target, strings.Join(left, ", "))
		}
		return fmt.Errorf("%w (the new VM %d was removed again)", err, target)
	}

	var done uint64
	progress := func(n uint64) {
		done += n
		if o.Progress != nil {
			o.Progress(done, max(total, done))
		}
	}
	set := []string{"set", id}
	var order []string
	for i, d := range disks {
		volid, err := allocDisk(ctx, st, target, d.Size)
		if err != nil {
			return nil, removed(fmt.Errorf("%s: allocate %s on %s: %w", s.Disks[i].Key, formatSize(d.Size), st.ID, err))
		}
		allocated = append(allocated, volid)
		o.Log("writing disk", "key", s.Disks[i].Key, "volume", volid)
		if err := writeDiskFn(ctx, r, sn, d, st, volid, progress); err != nil {
			return nil, removed(fmt.Errorf("%s: write %s: %w", s.Disks[i].Key, volid, err))
		}
		set = append(set, "--"+d.Key, volid)
		order = append(order, d.Key)
		res.Disks = append(res.Disks, s.Disks[i].Key+" → "+d.Key+" "+volid)
		res.Bytes += d.Size
	}
	if err := ctx.Err(); err != nil {
		return nil, removed(err)
	}
	set = append(set, "--boot", "order="+strings.Join(order, ";"))
	if _, err := command(ctx, "qm", set...); err != nil {
		return nil, removed(fmt.Errorf("attach the disks to VM %d: %w", target, err))
	}

	virtio := []string{}
	if bus == "scsi" {
		virtio = append(virtio, "VirtIO SCSI disk controller")
	}
	if model == "virtio" && len(s.NICs) > 0 {
		virtio = append(virtio, "VirtIO network adapter")
	}
	switch {
	case len(virtio) == 0 || s.OS == vmspec.OSLinux:
	case s.OS == vmspec.OSWindows:
		notes = append(notes, fmt.Sprintf("Windows needs the VirtIO drivers (virtio-win) for the %s: without them installed in the guest it does not boot or has no network; restore with SATA / e1000e, or install the drivers first", strings.Join(virtio, " and ")))
	default:
		// The family is unknown (e.g. a Hyper-V VM without Secure Boot):
		// it may well be Windows.
		notes = append(notes, fmt.Sprintf("the backup does not tell the operating system: if the guest is Windows, it needs the VirtIO drivers (virtio-win) for the %s, without them it does not boot or has no network; restore with SATA / e1000e, choose the operating system, or install the drivers first", strings.Join(virtio, " and ")))
	}
	if s.Firmware == vmspec.UEFI && s.OS != vmspec.OSWindows {
		notes = append(notes, "the UEFI boot entries are not carried over: if the VM stops in the UEFI shell, add an entry for its boot loader in the OVMF boot manager")
	}
	if s.OS == vmspec.OSLinux && len(s.NICs) > 0 {
		notes = append(notes, "Linux may name the new network adapters differently: check the network configuration in the guest")
	}
	res.Notes = notes

	if o.Start {
		if _, err := command(ctx, "qm", "start", id); err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("VM restored but could not be started: %v", err))
		} else {
			res.Started = true
		}
	}
	return res, nil
}
