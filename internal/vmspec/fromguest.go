package vmspec

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// ErrNotConvertible is returned for guests that cannot go to another
// platform (Proxmox containers, guests without disk images).
var ErrNotConvertible = errors.New("this guest cannot be restored to another hypervisor")

// Limits on what a stored configuration may describe. The configuration is
// untrusted (a backup can come from another console): anything beyond them
// is refused rather than passed to a target platform.
const (
	maxConfig   = 4 << 20 // bytes of Guest.Config
	maxDisks    = 64
	maxNICs     = 32
	maxSockets  = 64
	maxVCPUs    = 768
	maxMemoryMB = 24 << 20 // 24 TiB
	maxDiskSize = 64 << 40 // 64 TiB
	minMemoryMB = 4        // below that a stored value is nonsense
	maxNameLen  = 128      // characters of Spec.Name
	maxKeyLen   = 64       // characters of Disk.Key
	hvMemCap    = 1 << 40  // Hyper-V's default maximum of dynamic memory (1 TB): "unbounded"
	mib         = 1 << 20
)

// FromGuest reads the configuration stored with the backup of g into a
// Spec. The disks keep their order of boot on the source.
func FromGuest(g repo.Guest) (Spec, error) {
	if g.Type == "lxc" {
		return Spec{}, fmt.Errorf("%w: it is a Proxmox VE container (containers can only be restored to Proxmox VE)", ErrNotConvertible)
	}
	if len(g.Config) > maxConfig {
		return Spec{}, fmt.Errorf("the stored VM configuration is too large (%d bytes)", len(g.Config))
	}
	if len(g.Disks) > 4*maxDisks {
		return Spec{}, fmt.Errorf("the backup lists %d disks of the VM: too many", len(g.Disks))
	}
	var (
		s   Spec
		err error
	)
	switch g.Platform {
	case Proxmox:
		s, err = fromProxmox(g)
	case HyperV:
		s, err = fromHyperV(g)
	case VMware:
		s, err = fromVMware(g)
	default:
		return Spec{}, fmt.Errorf("%w: unknown platform %q", ErrNotConvertible, g.Platform)
	}
	if err != nil {
		return Spec{}, err
	}
	s.Platform = g.Platform
	s.Name = cleanText(g.Name, maxNameLen)
	for _, x := range g.ExcludedDisks {
		why := "excluded by the job"
		if x.Reason == "independent" {
			why = "an independent disk, which a backup cannot read"
		}
		s.Notes = append(s.Notes, fmt.Sprintf("disk %s was not in the backup (%s) and is not restored", cleanText(x.Key, maxKeyLen), why))
	}
	return s, s.check()
}

// check bounds what the target platforms get.
func (s *Spec) check() error {
	if len(s.Disks) == 0 {
		return fmt.Errorf("%w: the backup holds no disk image of the VM", ErrNotConvertible)
	}
	if len(s.Disks) > maxDisks {
		return fmt.Errorf("the VM has %d disks: at most %d can be restored to another hypervisor", len(s.Disks), maxDisks)
	}
	if len(s.NICs) > maxNICs {
		return fmt.Errorf("the VM has %d network adapters: at most %d can be restored to another hypervisor", len(s.NICs), maxNICs)
	}
	if s.Sockets < 1 {
		s.Sockets = 1
	}
	if s.Cores < 1 {
		s.Cores = 1
	}
	if s.Sockets > maxSockets || s.Cores > maxVCPUs || s.Sockets*s.Cores > maxVCPUs {
		return fmt.Errorf("the stored VM configuration has %d sockets × %d cores: not a valid CPU count", s.Sockets, s.Cores)
	}
	if s.MemoryMB < minMemoryMB || s.MemoryMB > maxMemoryMB {
		return fmt.Errorf("the stored VM configuration has %d MB of memory: not a valid size", s.MemoryMB)
	}
	seen := map[int]bool{}
	for _, d := range s.Disks {
		if d.Image < 0 || seen[d.Image] {
			return fmt.Errorf("disk %s: invalid image reference %d", d.Key, d.Image)
		}
		seen[d.Image] = true
		if d.Size == 0 || d.Size > maxDiskSize {
			return fmt.Errorf("disk %s: invalid size %d", d.Key, d.Size)
		}
	}
	return nil
}

// imageDisks returns the disks of g that have an image, by key (lower
// case), and notes for disks stored as files.
func imageDisks(g repo.Guest) (map[string]repo.GuestDisk, []string) {
	m := map[string]repo.GuestDisk{}
	var notes []string
	for _, d := range g.Disks {
		if d.Image < 0 || d.Files() {
			notes = append(notes, fmt.Sprintf("disk %s is stored as files and is not restored", cleanText(d.Key, maxKeyLen)))
			continue
		}
		m[strings.ToLower(d.Key)] = d
	}
	return m, notes
}

func specDisk(d repo.GuestDisk) Disk {
	return Disk{Image: d.Image, Size: d.Size, Key: cleanText(d.Key, maxKeyLen)}
}

// busRank orders disk buses the way firmware usually looks for a boot disk.
func busRank(bus string) int {
	switch bus {
	case "ide":
		return 0
	case "sata":
		return 1
	case "scsi":
		return 2
	case "virtio":
		return 3
	case "nvme":
		return 4
	}
	return 5
}

// splitKey splits a disk key such as scsi1, ide0:1 or sata0:3 into its bus
// and numbers.
func splitKey(key string) (bus string, n1, n2 int) {
	k := strings.ToLower(key)
	i := 0
	for i < len(k) && k[i] >= 'a' && k[i] <= 'z' {
		i++
	}
	bus = k[:i]
	a, b, _ := strings.Cut(k[i:], ":")
	n1, _ = strconv.Atoi(a)
	n2, _ = strconv.Atoi(b)
	return bus, n1, n2
}

// sortByBus sorts disks by bus, controller and position.
func sortByBus(ds []Disk) {
	sort.SliceStable(ds, func(i, j int) bool {
		bi, i1, i2 := splitKey(ds[i].Key)
		bj, j1, j2 := splitKey(ds[j].Key)
		if busRank(bi) != busRank(bj) {
			return busRank(bi) < busRank(bj)
		}
		if i1 != j1 {
			return i1 < j1
		}
		return i2 < j2
	})
}

// bootFirst moves the disks named in order (lower-case keys) to the front,
// in that order; the others keep theirs.
func bootFirst(ds []Disk, order []string) []Disk {
	out := make([]Disk, 0, len(ds))
	used := make([]bool, len(ds))
	for _, k := range order {
		for i, d := range ds {
			if !used[i] && strings.EqualFold(d.Key, k) {
				out = append(out, d)
				used[i] = true
			}
		}
	}
	for i, d := range ds {
		if !used[i] {
			out = append(out, d)
		}
	}
	return out
}

// NormalizeMAC returns a unicast MAC address as AA:BB:CC:DD:EE:FF, or ""
// when s is not one (Hyper-V writes 00155D0A0B0C, others use : or -).
func NormalizeMAC(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 17 {
		return ""
	}
	h := strings.NewReplacer(":", "", "-", "", ".", "").Replace(s)
	if len(h) != 12 {
		return ""
	}
	var b strings.Builder
	zero := true
	for i := 0; i < 12; i++ {
		c := h[i]
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'F':
		case c >= 'a' && c <= 'f':
			c -= 'a' - 'A'
		default:
			return ""
		}
		if c != '0' {
			zero = false
		}
		if i > 0 && i%2 == 0 {
			b.WriteByte(':')
		}
		b.WriteByte(c)
	}
	m := b.String()
	if zero {
		return ""
	}
	if first, _ := strconv.ParseUint(m[:2], 16, 8); first&1 == 1 {
		return "" // multicast
	}
	return m
}

// cleanText keeps a stored name printable and short.
func cleanText(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			continue
		}
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// osFamily guesses the OS family from a Proxmox ostype or VMware guest ID.
func osFamily(hint string) string {
	h := strings.ToLower(hint)
	switch {
	case h == "":
		return OSOther
	case strings.HasPrefix(h, "win"), h == "wxp", h == "w2k", h == "w2k3", h == "w2k8", h == "wvista":
		return OSWindows
	case h == "l24", h == "l26":
		return OSLinux
	}
	for _, k := range []string{"linux", "ubuntu", "debian", "rhel", "centos", "sles", "suse", "fedora", "oracle", "photon",
		"coreos", "asianux", "rocky", "alma", "amazon", "mandr", "turbolinux", "redhat", "opensuse", "miracle", "kylin", "pardus", "fusionos", "prolinux"} {
		if strings.Contains(h, k) {
			return OSLinux
		}
	}
	return OSOther
}

// ---- Proxmox VE: the qm configuration text (main section) ----

func fromProxmox(g repo.Guest) (Spec, error) {
	conf := map[string]string{}
	var keys []string
	for _, line := range strings.Split(g.Config, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "[") {
			break // snapshot or pending section
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if _, dup := conf[k]; !dup {
			keys = append(keys, k)
		}
		conf[k] = v
	}
	if len(conf) == 0 {
		return Spec{}, errors.New("the backup holds no Proxmox VE configuration of the VM")
	}
	s := Spec{Firmware: BIOS}
	var err error
	if s.Sockets, err = pveInt(conf, "sockets", 1); err != nil {
		return Spec{}, err
	}
	if s.Cores, err = pveInt(conf, "cores", 1); err != nil {
		return Spec{}, err
	}
	if v := conf["vcpus"]; v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < s.Sockets*s.Cores {
			s.Notes = append(s.Notes, fmt.Sprintf("the VM had %d of its %d vCPUs online (vcpus); it gets all of them", n, s.Sockets*s.Cores))
		}
	}
	mem := conf["memory"]
	if strings.Contains(mem, "=") {
		mem = pveOpt(mem, "current")
	}
	if mem == "" {
		s.MemoryMB = 512 // Proxmox VE's default
	} else if s.MemoryMB, err = strconv.Atoi(mem); err != nil {
		return Spec{}, fmt.Errorf("memory: invalid value %q", conf["memory"])
	}
	if b := conf["balloon"]; b != "" && b != "0" {
		if n, err := strconv.Atoi(b); err == nil && n > 0 && n < s.MemoryMB {
			s.Notes = append(s.Notes, fmt.Sprintf("ballooned memory (%d–%d MB) becomes a fixed %d MB", n, s.MemoryMB, s.MemoryMB))
		}
	}
	if conf["bios"] == "ovmf" {
		s.Firmware = UEFI
		if v, ok := conf["efidisk0"]; ok && pveOpt(v, "pre-enrolled-keys") == "1" {
			s.SecureBoot = true
		}
	}
	if _, ok := conf["tpmstate0"]; ok {
		s.TPM = true
		s.Notes = append(s.Notes, "the virtual TPM's state is not carried: BitLocker and other keys sealed to it need their recovery key")
	}
	s.OSHint = cleanText(conf["ostype"], 32)
	s.OS = osFamily(s.OSHint)

	imgs, notes := imageDisks(g)
	s.Notes = append(s.Notes, notes...)
	for _, k := range keys {
		if !pveDiskKey(k) {
			continue
		}
		v := conf[k]
		vol, _, _ := strings.Cut(v, ",")
		if vol == "none" || strings.Contains(vol, "cloudinit") || pveOpt(v, "media") == "cdrom" {
			continue
		}
		d, ok := imgs[strings.ToLower(k)]
		if !ok {
			s.Notes = append(s.Notes, fmt.Sprintf("disk %s was not in the backup and is not restored", k))
			continue
		}
		s.Disks = append(s.Disks, specDisk(d))
	}
	if pveHasCloudInit(conf, keys) {
		s.Notes = append(s.Notes, "the cloud-init drive is not carried")
	}
	sortByBus(s.Disks)
	s.Disks = bootFirst(s.Disks, pveBootOrder(conf))

	for i := 0; i < maxNICs+1; i++ {
		v, ok := conf["net"+strconv.Itoa(i)]
		if !ok {
			continue
		}
		s.NICs = append(s.NICs, NIC{MAC: pveNICMAC(v)})
	}
	for _, k := range keys {
		if strings.HasPrefix(k, "net") {
			if n, err := strconv.Atoi(k[3:]); err == nil && n > maxNICs {
				return Spec{}, fmt.Errorf("network adapter %s: too many network adapters", k)
			}
		}
	}
	var passed []string
	for _, k := range keys {
		if strings.HasPrefix(k, "hostpci") || strings.HasPrefix(k, "usb") {
			passed = append(passed, k)
		}
	}
	if len(passed) > 0 {
		s.Notes = append(s.Notes, "passed-through devices are left out: "+strings.Join(passed, ", "))
	}
	return s, nil
}

func pveDiskKey(k string) bool {
	bus, _, _ := splitKey(k)
	switch bus {
	case "ide", "sata", "scsi", "virtio":
	default:
		return false
	}
	rest := k[len(bus):]
	if rest == "" || len(rest) > 2 {
		return false
	}
	_, err := strconv.Atoi(rest)
	return err == nil
}

func pveHasCloudInit(conf map[string]string, keys []string) bool {
	for _, k := range keys {
		if pveDiskKey(k) && strings.Contains(conf[k], "cloudinit") {
			return true
		}
	}
	return false
}

func pveInt(conf map[string]string, k string, def int) (int, error) {
	v := conf[k]
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s: invalid value %q", k, v)
	}
	return n, nil
}

// pveOpt returns option name of a property string "a,name=value,b".
func pveOpt(v, name string) string {
	for _, p := range strings.Split(v, ",") {
		if k, val, ok := strings.Cut(p, "="); ok && strings.TrimSpace(k) == name {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// pveBootOrder lists the disks of "boot: order=scsi0;ide2;net0", or of the
// legacy "bootdisk: scsi0".
func pveBootOrder(conf map[string]string) []string {
	if o := pveOpt(conf["boot"], "order"); o != "" {
		var out []string
		for _, k := range strings.Split(o, ";") {
			if k = strings.TrimSpace(k); pveDiskKey(k) {
				out = append(out, k)
			}
		}
		return out
	}
	if b := conf["bootdisk"]; pveDiskKey(b) {
		return []string{b}
	}
	return nil
}

// pveNICMAC reads the address of "virtio=BC:24:11:DB:BB:E9,bridge=vmbr0"
// (or macaddr=...).
func pveNICMAC(v string) string {
	if m := pveOpt(v, "macaddr"); m != "" {
		return NormalizeMAC(m)
	}
	first, _, _ := strings.Cut(v, ",")
	if model, mac, ok := strings.Cut(first, "="); ok {
		switch strings.TrimSpace(model) {
		case "virtio", "e1000", "e1000e", "rtl8139", "vmxnet3", "ne2k_pci", "ne2k_isa", "i82551", "i82557b", "i82559er", "pcnet",
			"e1000-82540em", "e1000-82544gc", "e1000-82545em":
			return NormalizeMAC(mac)
		}
	}
	return ""
}

// ---- Hyper-V: the vmInfo JSON the agent's PowerShell inventory reports ----

type hvConfig struct {
	Generation int    `json:"generation"`
	CPU        int    `json:"cpu"`
	Memory     uint64 `json:"memory"`
	Dynamic    bool   `json:"dynamic"`
	MemMin     uint64 `json:"memmin"`
	MemMax     uint64 `json:"memmax"`
	SecureBoot string `json:"secureboot"`
	Template   string `json:"template"`
	TPM        bool   `json:"tpm"`
	NICs       []struct {
		MAC string `json:"mac"`
	} `json:"nics"`
	Disks []struct {
		Type     string `json:"type"`
		Number   int    `json:"num"`
		Location int    `json:"loc"`
	} `json:"disks"`
}

func fromHyperV(g repo.Guest) (Spec, error) {
	var c hvConfig
	if err := json.Unmarshal([]byte(g.Config), &c); err != nil {
		return Spec{}, fmt.Errorf("read the stored Hyper-V configuration: %w", err)
	}
	if len(c.NICs) > maxNICs {
		return Spec{}, fmt.Errorf("the VM has %d network adapters: at most %d can be restored to another hypervisor", len(c.NICs), maxNICs)
	}
	s := Spec{Sockets: 1, Cores: c.CPU, Firmware: BIOS, OS: OSOther}
	switch c.Generation {
	case 1:
	case 2:
		s.Firmware = UEFI
		s.SecureBoot = strings.EqualFold(c.SecureBoot, "On")
	default:
		return Spec{}, fmt.Errorf("the stored Hyper-V configuration has generation %d", c.Generation)
	}
	if c.Memory > maxMemoryMB*mib {
		return Spec{}, fmt.Errorf("the stored Hyper-V configuration has %d bytes of memory: not a valid size", c.Memory)
	}
	mem := c.Memory
	if c.Dynamic {
		if c.MemMax > c.Memory && c.MemMax < hvMemCap {
			mem = c.MemMax
			s.Notes = append(s.Notes, fmt.Sprintf("dynamic memory (startup %d MB, maximum %d MB) becomes a fixed %d MB", c.Memory/mib, c.MemMax/mib, mem/mib))
		} else {
			s.Notes = append(s.Notes, fmt.Sprintf("dynamic memory without a set maximum becomes a fixed %d MB (its startup size)", mem/mib))
		}
	}
	s.MemoryMB = int((mem + mib - 1) / mib)
	if c.TPM {
		s.TPM = true
		s.Notes = append(s.Notes, "the virtual TPM's state is not carried: BitLocker and other keys sealed to it need their recovery key")
	}
	// Hyper-V records no guest OS. With Secure Boot on, the template tells:
	// the Windows one boots only Windows, the UEFI CA one Linux (shim).
	if s.SecureBoot {
		switch c.Template {
		case "MicrosoftWindows":
			s.OS = OSWindows
		case "MicrosoftUEFICertificateAuthority", "OpenSourceShieldedVM":
			s.OS = OSLinux
		}
	}

	imgs, notes := imageDisks(g)
	s.Notes = append(s.Notes, notes...)
	// Generation 1 boots from IDE (the first IDE disk), generation 2 from
	// SCSI; the stored configuration has no boot order, so bus, controller
	// and location decide.
	for _, d := range imgs {
		s.Disks = append(s.Disks, specDisk(d))
	}
	sortByBus(s.Disks)
	for _, n := range c.NICs {
		s.NICs = append(s.NICs, NIC{MAC: NormalizeMAC(n.MAC)})
	}
	return s, nil
}

// ---- VMware: the inventory entry and VMX file stored by the backup ----

type vmwConfig struct {
	VM struct {
		GuestID   string `json:"guest_id"`
		CPUs      int    `json:"cpus"`
		MemoryMB  int    `json:"memory_mb"`
		Firmware  string `json:"firmware"`
		Snapshots bool   `json:"snapshots"`
		NICs      []struct {
			MAC string `json:"mac"`
		} `json:"nics"`
	} `json:"vm"`
	VMX string `json:"vmx"`
}

func fromVMware(g repo.Guest) (Spec, error) {
	var c vmwConfig
	if err := json.Unmarshal([]byte(g.Config), &c); err != nil {
		return Spec{}, fmt.Errorf("read the stored VMware configuration: %w", err)
	}
	vmx := parseVMX(c.VMX)
	s := Spec{Firmware: BIOS}
	vcpus := c.VM.CPUs
	if n, err := strconv.Atoi(vmx["numvcpus"]); err == nil && vcpus == 0 {
		vcpus = n
	}
	if vcpus < 1 {
		vcpus = 1
	}
	if vcpus > maxVCPUs {
		return Spec{}, fmt.Errorf("the stored VMware configuration has %d vCPUs: not a valid count", vcpus)
	}
	s.Sockets, s.Cores = vcpus, 1
	if cps, err := strconv.Atoi(vmx["cpuid.corespersocket"]); err == nil && cps > 0 && vcpus%cps == 0 {
		s.Sockets, s.Cores = vcpus/cps, cps
	}
	s.MemoryMB = c.VM.MemoryMB
	if n, err := strconv.Atoi(vmx["memsize"]); err == nil && s.MemoryMB == 0 {
		s.MemoryMB = n
	}
	if strings.EqualFold(c.VM.Firmware, "efi") || strings.EqualFold(vmx["firmware"], "efi") {
		s.Firmware = UEFI
		s.SecureBoot = vmxBool(vmx["uefi.secureboot.enabled"])
	}
	if vmxBool(vmx["vtpm.present"]) {
		s.TPM = true
		s.Notes = append(s.Notes, "the virtual TPM's state is not carried: BitLocker and other keys sealed to it need their recovery key")
	}
	s.OSHint = cleanText(vmx["guestos"], 64)
	if s.OSHint == "" {
		s.OSHint = cleanText(c.VM.GuestID, 64)
	}
	s.OS = osFamily(s.OSHint)
	if c.VM.Snapshots {
		s.Notes = append(s.Notes, "the VM's snapshots are not carried")
	}

	imgs, notes := imageDisks(g)
	s.Notes = append(s.Notes, notes...)
	for _, d := range imgs {
		s.Disks = append(s.Disks, specDisk(d))
	}
	sortByBus(s.Disks)
	// BIOS VMs boot from bios.hddOrder's first disk; UEFI keeps its order in
	// the NVRAM, where bus order is the usual one.
	if s.Firmware == BIOS {
		var order []string
		for _, k := range strings.Split(vmx["bios.hddorder"], ",") {
			if k = strings.TrimSpace(k); k != "" && len(order) < maxDisks {
				order = append(order, k)
			}
		}
		s.Disks = bootFirst(s.Disks, order)
	} else {
		// A UEFI VM on an NVMe disk was installed onto it: VMware puts
		// NVMe first, before SCSI, SATA and IDE.
		sort.SliceStable(s.Disks, func(i, j int) bool {
			bi, _, _ := splitKey(s.Disks[i].Key)
			bj, _, _ := splitKey(s.Disks[j].Key)
			return bi == "nvme" && bj != "nvme"
		})
	}

	if len(c.VM.NICs) > maxNICs {
		return Spec{}, fmt.Errorf("the VM has %d network adapters: at most %d can be restored to another hypervisor", len(c.VM.NICs), maxNICs)
	}
	if len(c.VM.NICs) > 0 {
		for _, n := range c.VM.NICs {
			s.NICs = append(s.NICs, NIC{MAC: NormalizeMAC(n.MAC)})
		}
	} else {
		for i := 0; i <= maxNICs; i++ {
			p := "ethernet" + strconv.Itoa(i)
			if !vmxBool(vmx[p+".present"]) {
				continue
			}
			mac := vmx[p+".address"]
			if mac == "" {
				mac = vmx[p+".generatedaddress"]
			}
			s.NICs = append(s.NICs, NIC{MAC: NormalizeMAC(mac)})
		}
	}
	return s, nil
}

// parseVMX reads `key = "value"` lines into a map by lower-case key.
func parseVMX(text string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		v = strings.TrimSuffix(strings.TrimPrefix(v, `"`), `"`)
		m[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return m
}

func vmxBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "yes", "1":
		return true
	}
	return false
}
