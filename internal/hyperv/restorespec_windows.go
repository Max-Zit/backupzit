package hyperv

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
	"golang.org/x/sys/windows"
)

// Limits of a VM created from a Spec. The Spec comes from the configuration
// stored with a backup, which may come from another console: every value is
// checked against what Hyper-V allows before it reaches PowerShell.
const (
	maxVMName       = 100      // characters of a VM name
	maxSpecCPUs     = 240      // virtual processors of a generation 2 VM
	maxSpecCPUsGen1 = 64       // and of a generation 1 VM
	minSpecMemoryMB = 512      // as the Hyper-V restore (a smaller VM rarely boots)
	maxSpecMemoryMB = 12 << 20 // 12 TB, generation 2
	maxSpecMemGen1  = 1 << 20  // 1 TB, generation 1
	maxSpecDiskSize = 64 << 40 // a VHDX holds 64 TB
	maxSpecIDE      = 4        // disks on the two IDE controllers of a generation 1 VM
	maxSpecSCSI     = 4 * 64   // four SCSI controllers with 64 disks each
	maxSpecNICs     = 8        // network adapters
	specFolderName  = "restored-vm"
)

// Secure Boot templates of a generation 2 VM.
const (
	sbWindows = "MicrosoftWindows"
	sbUEFICA  = "MicrosoftUEFICertificateAuthority"
)

// specDisk is where a disk of the Spec goes in the new VM.
type specDisk struct {
	vmspec.Disk
	ctl  string // IDE or SCSI
	num  int    // controller number
	loc  int    // location on the controller
	size uint64 // the VHDX's size: the image's, rounded up to whole sectors
	file string
}

// RestoreSpec creates a new Hyper-V VM from s (BIOS: generation 1, UEFI:
// generation 2) and writes the disk images of sn as VHDX files. It never
// touches an existing VM: the name must be free, and the VM's files go into
// a new folder this restore creates (in o.Folder, else in the host's default
// folder for virtual hard disks). When it fails it removes only what it
// created: the new VM, its disk files and its folder.
func RestoreSpec(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, s vmspec.Spec, o SpecOptions) (*RestoreResult, error) {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	host, _ := os.Hostname()
	res := &RestoreResult{Host: host, NewMACs: !o.KeepMACs}
	gen := 0
	switch s.Firmware {
	case vmspec.BIOS:
		gen = 1
	case vmspec.UEFI:
		gen = 2
	default:
		return nil, fmt.Errorf("unknown firmware %q in the VM's description", s.Firmware)
	}
	name, err := specVMName(o.Name, s.Name)
	if err != nil {
		return nil, err
	}
	disks, notes, err := placeSpecDisks(s, sn, gen)
	if err != nil {
		return nil, err
	}
	res.Notes = append(res.Notes, notes...)
	memMB, err := specMemory(s.MemoryMB, gen)
	if err != nil {
		return nil, err
	}
	network := strings.TrimSpace(o.Network)
	if network != "" && !validPSName(network, 256) {
		return nil, fmt.Errorf("%q is not a valid virtual switch name", network)
	}
	folder := strings.TrimSpace(o.Folder)
	if folder != "" && !filepath.IsAbs(folder) {
		return nil, fmt.Errorf("folder %q is not an absolute path", folder)
	}
	// Before any folder or disk: the name must be free (Hyper-V allows two
	// VMs of one name, which are easy to confuse).
	if err := nameFree(ctx, name); err != nil {
		return nil, err
	}
	hi, err := specHost(ctx, network, folder == "")
	if err != nil {
		return nil, err
	}
	if folder == "" {
		folder = hi.vhdPath
		if folder == "" || !filepath.IsAbs(folder) {
			return nil, errors.New("the host has no default folder for virtual hard disks: choose a folder")
		}
	}
	cpus := s.VCPUs()
	if limit := map[int]int{1: maxSpecCPUsGen1, 2: maxSpecCPUs}[gen]; cpus > limit {
		res.Notes = append(res.Notes, fmt.Sprintf("the VM had %d virtual processors; a generation %d VM has at most %d", cpus, gen, limit))
		cpus = limit
	}
	if hi.cpus > 0 && cpus > hi.cpus {
		res.Notes = append(res.Notes, fmt.Sprintf("the VM had %d virtual processors; this host has %d logical processors, so it gets %d", cpus, hi.cpus, hi.cpus))
		cpus = hi.cpus
	}
	if memMB != s.MemoryMB {
		res.Notes = append(res.Notes, fmt.Sprintf("memory set to %d MB (the description had %d MB)", memMB, s.MemoryMB))
	}
	sw := network
	if sw == "" {
		sw = hi.external
		if sw == "" && len(s.NICs) > 0 {
			res.Notes = append(res.Notes, "this host has no external virtual switch: the network adapters are not connected")
		}
	}
	nics := s.NICs
	if len(nics) > maxSpecNICs {
		res.Notes = append(res.Notes, fmt.Sprintf("the VM had %d network adapters: only the first %d are added", len(nics), maxSpecNICs))
		nics = nics[:maxSpecNICs]
	}
	macs := make([]string, len(nics))
	if o.KeepMACs {
		for i, n := range nics {
			if n.MAC == "" {
				res.Notes = append(res.Notes, fmt.Sprintf("network adapter %d had no recorded MAC address: it gets a new one", i+1))
			} else if m, ok := staticMAC(n.MAC); ok {
				macs[i] = m
			} else {
				res.Notes = append(res.Notes, fmt.Sprintf("network adapter %d: MAC address %q cannot be used on Hyper-V: it gets a new one", i+1, n.MAC))
			}
		}
	}

	// The VM's own folder: new, made by this restore (never an existing one
	// that might hold another VM's files), and private like the folders of
	// the Hyper-V restore (B1, 0.59) unless it is on a share.
	sub := specFolder(name)
	pinned, err := fsutil.PinFolder(folder, true)
	if err != nil {
		return nil, fmt.Errorf("folder for the VM: %w", err)
	}
	var held []*fsutil.Pinned
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			_ = held[i].Close()
		}
		held = nil
		if pinned != nil {
			_ = pinned.Close()
			pinned = nil
		}
	}
	defer release()
	vf, err := pinned.CreatePrivate(sub, !isShare(folder))
	if err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
			return nil, fmt.Errorf("folder %s exists already: choose another name or folder for the restored VM", filepath.Join(pinned.Path(), sub))
		}
		return nil, fmt.Errorf("create the folder for the VM in %s: %w", folder, err)
	}
	held = append(held, vf)
	dir := vf.Path()
	parent := pinned.Path()

	var created []string // disk files of this restore
	newID := ""          // the VM this restore made
	ok := false
	defer func() {
		if ok {
			return
		}
		if newID != "" {
			_, _ = ps(context.Background(), `Get-VM -Id `+psq(newID)+` -ErrorAction SilentlyContinue | Remove-VM -Force`)
		}
		for _, f := range created {
			_ = os.Remove(f)
		}
		release() // our handles would keep the folder
		removeEmptyDirs(dir)
	}()

	var total, done uint64
	for _, d := range disks {
		total += d.size
	}
	progress := func(n uint64) {
		done += n
		if o.Progress != nil {
			o.Progress(done, max(total, done))
		}
	}
	for i := range disks {
		d := &disks[i]
		d.file = filepath.Join(dir, specDiskFile(dir, sub, i))
		if _, err := os.Lstat(d.file); !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s exists already", d.file)
		}
		o.Log("writing disk", "key", d.Key, "file", d.file)
		created = append(created, d.file) // also a partial New-VHD
		if _, err := ps(ctx, `New-VHD -Path `+psq(d.file)+` -SizeBytes `+strconv.FormatUint(d.size, 10)+` -Dynamic | Out-Null`); err != nil {
			return nil, fmt.Errorf("create %s: %w", d.file, err)
		}
		if err := writeDisk(ctx, r, &sn.Images[d.Image], d.file, progress); err != nil {
			return nil, fmt.Errorf("disk %s: %w", d.Key, err)
		}
		res.Disks = append(res.Disks, d.Key+" -> "+d.file)
		res.Bytes += d.Disk.Size
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// The VM's configuration: in its own folder when a folder was chosen or
	// it becomes a cluster role (shared storage), else in the host's default
	// folder for VMs. New-VM -Path puts it into a folder named after the VM
	// below the path given.
	path := ""
	if strings.TrimSpace(o.Folder) != "" || o.Cluster {
		if strings.EqualFold(sub, name) {
			path = " -Path " + psq(parent)
		} else {
			path = " -Path " + psq(dir)
		}
	}
	srcName := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s.Name)
	vmNotes := fmt.Sprintf("Restored by BackupZit from the %s backup of VM %q of %s", platformLabel(s.Platform), srcName, sn.Time.Local().Format("2006-01-02 15:04"))
	script := specCreateScript(specScript{
		name: name, gen: gen, memMB: memMB, cpus: cpus, path: path, disks: disks,
		secureBoot: s.SecureBoot, windows: s.OS == vmspec.OSWindows, tpm: s.TPM && gen == 2,
		nics: len(nics), sw: sw, macs: macs, notes: vmNotes,
	})
	if s.TPM && gen == 1 {
		res.Notes = append(res.Notes, "a generation 1 (BIOS) VM cannot have a virtual TPM: the restored VM has none")
	}
	o.Log("creating the VM", "name", name, "generation", gen)
	out, err := ps(ctx, script)
	newID = createdVMID(out)
	if err != nil {
		return nil, fmt.Errorf("create the VM: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ID:"):
			res.ID = strings.TrimPrefix(line, "ID:")
		case line == "TPM:new":
			res.Notes = append(res.Notes, "the VM has a new, empty virtual TPM: keys the guest sealed to its old TPM (BitLocker, say) are not there; have the BitLocker recovery key ready")
		case strings.HasPrefix(line, "TPMFAIL:"):
			res.Notes = append(res.Notes, "the VM could not get a virtual TPM ("+strings.TrimPrefix(line, "TPMFAIL:")+"): add one in its security settings if the guest needs it")
		}
	}
	if !guidRE.MatchString(res.ID) || !strings.EqualFold(res.ID, newID) {
		return nil, errors.New("the new VM did not report its ID")
	}
	ok = true
	res.Name = name
	clustered := false
	if o.Cluster {
		// Only a VM whose files are on a Cluster Shared Volume becomes a
		// role: a role on a local disk could not fail over.
		if !onCSV(dir) {
			res.Notes = append(res.Notes, "VM restored on this node but not added to the cluster: its files are not on a Cluster Shared Volume")
		} else if _, err := ps(ctx, `Add-ClusterVirtualMachineRole -VMId `+psq(res.ID)+` | Out-Null`); err != nil {
			res.Notes = append(res.Notes, "VM restored on this node but not added to the cluster: "+err.Error())
		} else {
			clustered = true
			res.Notes = append(res.Notes, "VM added to the cluster as a role")
		}
	}
	if o.Start {
		var err error
		if clustered {
			_, err = ps(ctx, `$r = `+psClusterResource(res.ID)+`; if (-not $r) { throw 'the VM is no cluster role' }; `+
				`for ($i = 0; $i -lt 10; $i++) { Start-ClusterGroup -Name $r.OwnerGroup.Name -Wait 60 | Out-Null; if ((Get-ClusterResource -Name $r.Name).State -eq 'Online') { break }; Start-Sleep 3 }; `+
				`if ((Get-ClusterResource -Name $r.Name).State -ne 'Online') { throw 'the cluster role did not come online' }`)
		} else {
			_, err = ps(ctx, `Start-VM -VM (Get-VM -Id `+psq(res.ID)+`)`)
		}
		if err != nil {
			res.Notes = append(res.Notes, "VM restored but could not be started: "+err.Error())
		} else {
			res.Started = true
		}
	}
	return res, nil
}

// specScript is what the script that creates the VM needs.
type specScript struct {
	name       string
	gen        int
	memMB      int
	cpus       int
	path       string // " -Path '...'" or ""
	disks      []specDisk
	secureBoot bool
	windows    bool
	tpm        bool
	nics       int
	sw         string   // virtual switch, "" = not connected
	macs       []string // static MAC per adapter, "" = dynamic
	notes      string
}

// specCreateScript is the PowerShell that creates the VM. Its first line is
// the new VM's Id (NEWID:), so that a failure later in the script removes
// this VM and no other; its last the Id again (ID:). Every value from the
// Spec is a number or quoted with psq.
func specCreateScript(c specScript) string {
	var s strings.Builder
	fmt.Fprintf(&s, `$vm = New-VM -Name %s -Generation %d -MemoryStartupBytes %d -NoVHD%s; 'NEWID:' + $vm.Id.Guid; `, psq(c.name), c.gen, int64(c.memMB)<<20, c.path)
	// Windows turns automatic checkpoints on for new VMs; every start would
	// then leave an .avhdx next to the restored disk.
	s.WriteString(`if ((Get-Command Set-VM).Parameters.ContainsKey('AutomaticCheckpointsEnabled')) { Set-VM -VM $vm -AutomaticCheckpointsEnabled $false }; `)
	fmt.Fprintf(&s, `Set-VMMemory -VM $vm -DynamicMemoryEnabled $false -StartupBytes %d; `, int64(c.memMB)<<20)
	fmt.Fprintf(&s, `Set-VMProcessor -VM $vm -Count %d; `, c.cpus)
	if c.gen == 1 {
		// New-VM puts a DVD drive on IDE 1:0, where a disk may go.
		s.WriteString(`Get-VMDvdDrive -VM $vm | Remove-VMDvdDrive; `)
	}
	s.WriteString(`Get-VMNetworkAdapter -VM $vm | Remove-VMNetworkAdapter; `)
	s.WriteString(`$disks = @(); `)
	for _, d := range c.disks {
		if d.ctl == "SCSI" {
			fmt.Fprintf(&s, `while (@(Get-VMScsiController -VM $vm).Count -le %d) { Add-VMScsiController -VM $vm }; `, d.num)
		}
		fmt.Fprintf(&s, `$disks += Add-VMHardDiskDrive -VM $vm -ControllerType %s -ControllerNumber %d -ControllerLocation %d -Path %s -Passthru; `,
			d.ctl, d.num, d.loc, psq(d.file))
	}
	for i := 0; i < c.nics; i++ {
		fmt.Fprintf(&s, `Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter %d'`, i+1)
		if c.sw != "" {
			s.WriteString(` -SwitchName ` + psq(c.sw))
		}
		if i < len(c.macs) && c.macs[i] != "" {
			s.WriteString(` -StaticMacAddress ` + psq(c.macs[i]))
		}
		s.WriteString(`; `)
	}
	if c.gen == 1 {
		// The BIOS boots the first IDE disk (IDE 0:0, the boot disk).
		s.WriteString(`Set-VMBios -VM $vm -StartupOrder @('IDE', 'CD', 'LegacyNetworkAdapter', 'Floppy'); `)
	} else {
		if c.secureBoot {
			tpl := sbUEFICA
			if c.windows {
				tpl = sbWindows
			}
			fmt.Fprintf(&s, `Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate %s; `, psq(tpl))
		} else {
			s.WriteString(`Set-VMFirmware -VM $vm -EnableSecureBoot Off; `)
		}
		// The disks in the order of the description, the adapters after them.
		s.WriteString(`Set-VMFirmware -VM $vm -BootOrder (@($disks) + @(Get-VMNetworkAdapter -VM $vm)); `)
		if c.tpm {
			s.WriteString(`try { Set-VMKeyProtector -VM $vm -NewLocalKeyProtector; Enable-VMTPM -VM $vm; 'TPM:new' } catch { 'TPMFAIL:' + ("$($_.Exception.Message)" -replace '\s+', ' ') }; `)
		}
	}
	fmt.Fprintf(&s, `Set-VM -VM $vm -Notes %s; 'ID:' + $vm.Id.Guid`, psq(c.notes))
	return s.String()
}

// placeSpecDisks checks the disks of s against the images of sn and places
// them: generation 1 boots from IDE, so the boot disk is IDE 0:0 and the
// next ones IDE 0:1, 1:0, 1:1, then SCSI; generation 2 has them all on
// SCSI, in the order of the description.
func placeSpecDisks(s vmspec.Spec, sn *repo.Snapshot, gen int) ([]specDisk, []string, error) {
	if len(s.Disks) == 0 {
		return nil, nil, errNoDisks
	}
	limit := maxSpecSCSI
	if gen == 1 {
		limit += maxSpecIDE
	}
	if len(s.Disks) > limit {
		return nil, nil, fmt.Errorf("the VM has %d disks; a generation %d VM can have %d", len(s.Disks), gen, limit)
	}
	var notes []string
	seen := make(map[int]bool)
	out := make([]specDisk, 0, len(s.Disks))
	for i, d := range s.Disks {
		label := d.Key
		if label == "" || !utf8.ValidString(label) || len(label) > 256 {
			label = "disk " + strconv.Itoa(i+1)
		}
		if d.Image < 0 || d.Image >= len(sn.Images) {
			return nil, nil, fmt.Errorf("%s: disk image missing in the backup", label)
		}
		if seen[d.Image] || d.Size == 0 || d.Size != sn.Images[d.Image].Size || d.Size > maxSpecDiskSize {
			return nil, nil, fmt.Errorf("%s: invalid or duplicate disk in the backup", label)
		}
		seen[d.Image] = true
		sd := specDisk{Disk: d, size: (d.Size + 511) &^ 511}
		sd.Key = label
		if sd.size != d.Size {
			notes = append(notes, fmt.Sprintf("%s: the disk is %d bytes, not whole sectors; the virtual disk is %d bytes", label, d.Size, sd.size))
		}
		j := i
		if gen == 1 && j < maxSpecIDE {
			sd.ctl, sd.num, sd.loc = "IDE", j/2, j%2
		} else {
			if gen == 1 {
				j -= maxSpecIDE
			}
			sd.ctl, sd.num, sd.loc = "SCSI", j/64, j%64
		}
		out = append(out, sd)
	}
	if gen == 1 && len(out) > maxSpecIDE {
		notes = append(notes, fmt.Sprintf("disks after the fourth are on SCSI controllers: the guest sees them only with the Hyper-V integration services (%d disks)", len(out)-maxSpecIDE))
	}
	return out, notes, nil
}

// specMemory is the VM's fixed memory in MB: at least minSpecMemoryMB, an
// even number (Hyper-V wants multiples of 2 MB), within the generation's
// limit.
func specMemory(mb, gen int) (int, error) {
	limit := maxSpecMemoryMB
	if gen == 1 {
		limit = maxSpecMemGen1
	}
	if mb > limit {
		return 0, fmt.Errorf("the VM's memory (%d MB) is more than a generation %d VM can have", mb, gen)
	}
	mb = max(mb, minSpecMemoryMB)
	return mb + mb%2, nil
}

// specBadNameChars may not be in a VM name: New-VM -Path puts the
// configuration into a folder named after the VM, so these (and a leading
// dot, as in "..") could place it outside the folder chosen. The console
// refuses the same characters.
const specBadNameChars = `\/:*?"<>|[]`

// specVMName is the restored VM's name: the one chosen (checked), else the
// source VM's name made valid (control characters dropped, the characters
// of specBadNameChars replaced, leading dots removed, at most maxVMName
// characters).
func specVMName(chosen, src string) (string, error) {
	if n := strings.TrimSpace(chosen); n != "" {
		if !validPSName(n, maxVMName) || strings.ContainsAny(n, specBadNameChars) || strings.HasPrefix(n, ".") {
			return "", fmt.Errorf(`%q is not a valid VM name (at most %d printable characters, none of %s, not starting with a dot)`, n, maxVMName, specBadNameChars)
		}
		return n, nil
	}
	n := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		if strings.ContainsRune(specBadNameChars, r) {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(src, ""))
	n = strings.TrimLeft(strings.TrimSpace(n), ". ")
	if r := []rune(n); len(r) > maxVMName {
		n = strings.TrimSpace(string(r[:maxVMName]))
	}
	if n == "" {
		n = specFolderName
	}
	return n, nil
}

// validPSName reports whether s is a name of at most limit printable
// characters without leading or trailing space.
func validPSName(s string, limit int) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > limit || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// specFolder is the name of the VM's new folder: the VM's name with the
// characters of the Hyper-V restore's folders only.
func specFolder(name string) string {
	sub := strings.TrimRight(strings.TrimSpace(unsafeName.ReplaceAllString(name, "_")), ". ")
	if !safeWinName(sub) {
		return specFolderName
	}
	return sub
}

// specDiskFile is the file name of disk i in the VM's folder dir.
func specDiskFile(dir, sub string, i int) string {
	n := fmt.Sprintf("%s-disk%d.vhdx", sub, i)
	if !safeWinName(n) || utf8.RuneCountInString(filepath.Join(dir, n)) > maxDiskFile {
		n = fmt.Sprintf("disk%d.vhdx", i)
	}
	return n
}

// staticMAC turns a recorded MAC address (00:15:5d:01:02:03,
// 00-15-5D-01-02-03 or 00155D010203) into the form of -StaticMacAddress;
// a multicast or all-zero address is refused.
func staticMAC(s string) (string, bool) {
	h := strings.ToUpper(strings.NewReplacer(":", "", "-", "").Replace(strings.TrimSpace(s)))
	if len(h) != 12 {
		return "", false
	}
	for _, c := range h {
		if !strings.ContainsRune("0123456789ABCDEF", c) {
			return "", false
		}
	}
	first, _ := strconv.ParseUint(h[:2], 16, 8)
	if first&1 != 0 || h == "000000000000" {
		return "", false
	}
	return h, true
}

// specHostInfo is what RestoreSpec asks the host.
type specHostInfo struct {
	cpus     int    // logical processors (0: unknown)
	vhdPath  string // default folder for virtual hard disks
	external string // the first external virtual switch, "" when none
}

// specHost asks the host for its logical processors, its default folder for
// virtual hard disks and the switch to use: network when given (it must
// exist, exactly once), else the first external switch.
func specHost(ctx context.Context, network string, wantVHD bool) (specHostInfo, error) {
	var s strings.Builder
	s.WriteString(`$h = Get-VMHost; 'CPU:' + $h.LogicalProcessorCount; `)
	if wantVHD {
		s.WriteString(`'VHD:' + $h.VirtualHardDiskPath; `)
	}
	if network != "" {
		fmt.Fprintf(&s, `'SW:' + @(Get-VMSwitch | Where-Object Name -eq %s).Count`, psq(network))
	} else {
		s.WriteString(`$sw = @(Get-VMSwitch -SwitchType External)[0]; if ($sw) { 'EXT:' + $sw.Name }`)
	}
	out, err := ps(ctx, s.String())
	if err != nil {
		return specHostInfo{}, fmt.Errorf("ask the host for its settings: %w", err)
	}
	var hi specHostInfo
	switches := -1
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "CPU:"):
			hi.cpus, _ = strconv.Atoi(strings.TrimSpace(line[4:]))
		case strings.HasPrefix(line, "VHD:"):
			hi.vhdPath = strings.TrimSpace(line[4:])
		case strings.HasPrefix(line, "EXT:"):
			if n := line[4:]; validPSName(n, 256) {
				hi.external = n
			}
		case strings.HasPrefix(line, "SW:"):
			switches, _ = strconv.Atoi(strings.TrimSpace(line[3:]))
		}
	}
	if network != "" && switches != 1 {
		if switches > 1 {
			return hi, fmt.Errorf("this host has %d virtual switches named %q: rename them or choose another", switches, network)
		}
		return hi, fmt.Errorf("virtual switch %q does not exist on this host", network)
	}
	return hi, nil
}

// removeEmptyDirs removes dir and the folders below it, only those that
// are empty (after a failed restore: the folders it made; anything left in
// them stays).
func removeEmptyDirs(dir string) {
	var dirs []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i]) // fails for a folder that is not empty
	}
}

// platformLabel is the name of a platform for the VM's notes.
func platformLabel(p string) string {
	switch p {
	case vmspec.Proxmox:
		return "Proxmox VE"
	case vmspec.HyperV:
		return "Hyper-V"
	case vmspec.VMware:
		return "VMware"
	}
	return "other hypervisor's"
}
