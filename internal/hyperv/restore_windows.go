package hyperv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// RestoreOptions control a VM restore.
type RestoreOptions struct {
	// VMID selects the VM in the snapshot (VMIDFor its GUID).
	VMID int
	// AsNew creates a second VM next to the original (new name and MAC
	// addresses); otherwise the VM is recreated under its own name.
	AsNew bool
	Name  string
	// Folder for the new virtual disks ("" = the host's default).
	Folder string
	// Overwrite replaces the disks of the original VM if it still exists.
	// Disks are reconstructed before stopping it; old disk files are retained.
	Overwrite bool
	Start     bool
	// Cluster: this host is a node of a failover cluster. A clustered VM is
	// stopped and started through the cluster, and a VM restored as new or
	// recreated becomes a cluster role (its folder must be on a Cluster
	// Shared Volume).
	Cluster  bool
	Progress func(done, total uint64)
	Log      func(msg string, args ...any)
}

// RestoreResult describes the restored VM.
type RestoreResult struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Host    string   `json:"host"`
	Disks   []string `json:"disks"`
	Bytes   uint64   `json:"bytes"`
	Started bool     `json:"started,omitempty"`
	NewMACs bool     `json:"new_macs,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9 ._()-]+`)

var diskKeyRe = regexp.MustCompile(`^(ide|scsi)(\d+):(\d+)$`)

// Restore recreates a VM of a Hyper-V backup on this host.
func Restore(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, opts RestoreOptions) (*RestoreResult, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	var g *repo.Guest
	for i := range sn.Guests {
		if sn.Guests[i].VMID == opts.VMID && sn.Guests[i].Platform == "hyperv" {
			g = &sn.Guests[i]
		}
	}
	if g == nil {
		return nil, fmt.Errorf("snapshot %s has no Hyper-V VM %d", sn.ID.Short(), opts.VMID)
	}
	var cfg vmInfo
	if err := json.Unmarshal([]byte(g.Config), &cfg); err != nil {
		return nil, fmt.Errorf("VM settings in the backup: %w", err)
	}
	host, _ := os.Hostname()
	res := &RestoreResult{Host: host}
	existing, _ := getVM(ctx, g.ID)
	name := strings.TrimSpace(opts.Name)
	switch {
	case name != "":
	case opts.AsNew:
		name = cfg.Name + " (restored " + time.Now().Format("2006-01-02 15-04") + ")"
	default:
		name = cfg.Name
	}
	clone := opts.AsNew && existing != nil
	// In place: the existing VM (same ID, or the same name after it was
	// recreated) keeps its identity, network adapters and MAC addresses;
	// only its disks and CPU/memory settings are replaced.
	inPlace := false
	if !opts.AsNew && existing == nil {
		existing = findByName(ctx, cfg.Name)
	}
	if opts.Cluster && !opts.AsNew && existing == nil {
		// The VM may run on another node: restoring it here would create a
		// second VM with its name next to the cluster's.
		if out, err := ps(ctx, `$r = `+psClusterResource(g.ID)+`; if ($r) { "$($r.OwnerNode)" }`); err == nil && strings.TrimSpace(string(out)) != "" {
			return nil, fmt.Errorf("VM %q runs on node %s of the cluster now; restore it in place there, or restore it as a new VM", cfg.Name, strings.TrimSpace(string(out)))
		}
	}
	clustered := existing != nil && existing.Clustered
	if !opts.AsNew && existing != nil {
		if !opts.Overwrite {
			return nil, fmt.Errorf("VM %q still exists; restore it as a new VM or choose to replace it", existing.Name)
		}
		if strings.TrimSpace(opts.Folder) == "" && len(existing.Disks) > 0 {
			opts.Folder = dirOf(existing.Disks[0].Path)
		}
		inPlace, name, clone = true, existing.Name, false
	}
	// Validate every reference before allocating files or touching the VM.
	if len(g.Disks) == 0 {
		return nil, errNoDisks
	}
	seen := make(map[string]bool)
	for _, d := range g.Disks {
		if d.Image < 0 || d.Image >= len(sn.Images) {
			return nil, fmt.Errorf("%s: disk image missing in the backup", d.Key)
		}
		if !diskKeyRe.MatchString(d.Key) || seen[d.Key] || d.Size == 0 || d.Size != sn.Images[d.Image].Size {
			return nil, fmt.Errorf("%s: invalid or duplicate disk in the backup", d.Key)
		}
		seen[d.Key] = true
	}
	for _, d := range g.ExcludedDisks {
		if inPlace {
			res.Notes = append(res.Notes, fmt.Sprintf("disk %s (%s) was excluded from the backup: it stays attached unchanged", d.Key, d.Path))
		} else {
			res.Notes = append(res.Notes, fmt.Sprintf("disk %s (%s) was excluded from the backup and is not restored: attach it again or restore it from its own backup", d.Key, d.Path))
		}
	}
	folder := strings.TrimSpace(opts.Folder)
	// #97: a VM recreated without a chosen folder gets each disk back in the
	// folder it was backed up from, under its own file name, so that the
	// VM's layout on the host is what it was.
	original := folder == "" && !opts.AsNew && !inPlace
	if folder == "" {
		out, err := ps(ctx, `(Get-VMHost).VirtualHardDiskPath`)
		if err != nil {
			return nil, err
		}
		folder = strings.TrimSpace(string(out))
	}
	// B1 (0.59): New-VHD, the virtual disk API and Hyper-V take paths, and
	// the default folders are often writable by users (a data volume's
	// root gives Authenticated Users "Modify", client Hyper-V uses Public
	// Documents). So every folder on the way is held open where nobody can
	// rename or replace it, links are followed only if trusted, and the
	// disks go into a folder of ours that only the system, administrators
	// and Hyper-V administrators may change (on an SMB share it keeps the
	// share's permissions: the host's computer account needs them).
	pinned, err := fsutil.PinFolder(folder, true)
	if err != nil {
		return nil, fmt.Errorf("folder for the disks: %w", err)
	}
	var vmFolders []*fsutil.Pinned
	releaseFolders := func() {
		for i := len(vmFolders) - 1; i >= 0; i-- {
			_ = vmFolders[i].Close()
		}
		vmFolders = nil
		_ = pinned.Close()
	}
	defer releaseFolders()
	// ownDirs are folders this restore created, removed again (when empty)
	// if it fails early; parents come before their subfolders.
	var ownDirs []string
	// defaultDir is the folder for disks without an original folder: a
	// staging folder next to the disks of a VM restored in place, else a
	// folder named after the VM in the chosen or default folder.
	defaultPath := ""
	defaultDir := func() (string, error) {
		if defaultPath != "" {
			return defaultPath, nil
		}
		private := !isShare(folder)
		var vf *fsutil.Pinned
		var err error
		if inPlace {
			if vf, err = stagingFolder(pinned, private); err == nil {
				ownDirs = append(ownDirs, vf.Path())
			}
		} else {
			created := false
			vf, created, err = pinned.Sub(strings.TrimSpace(unsafeName.ReplaceAllString(name, "_")), true, private)
			if err == nil && created {
				ownDirs = append(ownDirs, vf.Path())
			}
			if err == nil && !created && private && vf.OthersMayChange() {
				// An existing folder (of a VM removed earlier, say) that others
				// may change: the disks go into a folder of ours inside it.
				vmFolders = append(vmFolders, vf)
				outer := vf.Path()
				if vf, err = stagingFolder(vf, true); err == nil {
					ownDirs = append(ownDirs, vf.Path())
					res.Notes = append(res.Notes, fmt.Sprintf("other users may change %s: the disks are in %s", outer, vf.Path()))
				}
			}
		}
		if err != nil {
			return "", fmt.Errorf("create the folder for the disks in %s: %w", folder, err)
		}
		vmFolders = append(vmFolders, vf)
		defaultPath = vf.Path()
		return defaultPath, nil
	}
	if inPlace {
		// The staging folder is made before anything is written.
		if _, err := defaultDir(); err != nil {
			return nil, err
		}
	}
	// vmFolder makes a folder of the recreated VM (its configuration,
	// checkpoints or smart paging file) usable at its original place p and
	// holds it like the disks' folders. Hyper-V writes there itself, so a
	// folder others may change is not used: the VM keeps the host's default.
	vmFolder := func(p, what string) (string, bool) {
		if !filepath.IsAbs(p) {
			return "", false
		}
		missing := missingFolders(p)
		pin, err := fsutil.PinFolder(p, true)
		if err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("the original folder for the VM's %s, %s, cannot be used (%s): the host's default is used", what, p, lastLine(err.Error())))
			return "", false
		}
		vmFolders = append(vmFolders, pin)
		if !isShare(p) && pin.OthersMayChange() {
			_ = pin.Close()
			for i := len(missing) - 1; i >= 0; i-- {
				_ = os.Remove(missing[i])
			}
			res.Notes = append(res.Notes, fmt.Sprintf("other users may change %s: the VM's %s is in the host's default folder", p, what))
			return "", false
		}
		ownDirs = append(ownDirs, missing...)
		return pin.Path(), true
	}
	originalDirs := map[string]string{}
	// diskDir is the folder a disk backed up from orig is written to.
	diskDir := func(orig string) (string, error) {
		od := dirOf(orig)
		if !original || od == "" || !filepath.IsAbs(od) {
			return defaultDir()
		}
		if d, ok := originalDirs[strings.ToLower(od)]; ok {
			return d, nil
		}
		missing := missingFolders(od)
		p, err := fsutil.PinFolder(od, true)
		if err != nil {
			d, derr := defaultDir()
			if derr != nil {
				return "", derr
			}
			res.Notes = append(res.Notes, fmt.Sprintf("the disk's original folder %s cannot be used (%s): the disk is in %s", od, lastLine(err.Error()), d))
			originalDirs[strings.ToLower(od)] = d
			return d, nil
		}
		ownDirs = append(ownDirs, missing...)
		vmFolders = append(vmFolders, p)
		d := p.Path()
		if !isShare(od) && p.OthersMayChange() {
			// Like the VM's folder above: the disks go into a folder of ours.
			sf, err := stagingFolder(p, true)
			if err != nil {
				return "", fmt.Errorf("create the folder for the disks in %s: %w", od, err)
			}
			vmFolders = append(vmFolders, sf)
			ownDirs = append(ownDirs, sf.Path())
			res.Notes = append(res.Notes, fmt.Sprintf("other users may change %s: the disks are in %s", od, sf.Path()))
			d = sf.Path()
		}
		originalDirs[strings.ToLower(od)] = d
		return d, nil
	}

	var total, done uint64
	for _, d := range g.Disks {
		total += d.Size
	}
	progress := func(n uint64) {
		done += n
		if opts.Progress != nil {
			opts.Progress(done, max(total, done))
		}
	}
	var created []string
	ok := false
	cutover := false
	defer func() {
		// After cutover starts a PowerShell failure can leave a new disk
		// attached. Keep the reconstructed files for operator recovery.
		if !ok && !cutover {
			for _, f := range created {
				_ = os.Remove(f)
			}
			releaseFolders() // our handles would keep them
			for i := len(ownDirs) - 1; i >= 0; i-- {
				_ = os.Remove(ownDirs[i]) // only our own folders, and only when empty
			}
		}
	}()
	type placed struct {
		disk vmDisk
		path string
	}
	var disks []placed
	dir := "" // the VM's folder
	used := map[string]bool{}
	for _, d := range g.Disks {
		if d.Image < 0 || d.Image >= len(sn.Images) {
			return nil, fmt.Errorf("%s: disk image missing in the backup", d.Key)
		}
		vd := vmDisk{Type: "SCSI", Location: len(disks)}
		if m := diskKeyRe.FindStringSubmatch(d.Key); m != nil {
			vd.Type = strings.ToUpper(m[1])
			vd.Number, _ = strconv.Atoi(m[2])
			vd.Location, _ = strconv.Atoi(m[3])
		}
		orig := originalDiskPath(d.Key, d.Volume, cfg.Disks)
		ddir, err := diskDir(orig)
		if err != nil {
			return nil, err
		}
		if dir == "" {
			dir = ddir // the VM's folder: the first disk's
		}
		base := diskFileName(d.Key, orig)
		file := filepath.Join(ddir, base)
		if _, err := os.Stat(file); err == nil || used[strings.ToLower(file)] {
			stem := strings.TrimSuffix(base, ".vhdx")
			file = filepath.Join(ddir, stem+"-"+strconv.FormatInt(time.Now().Unix(), 10)+".vhdx")
			for i := 2; used[strings.ToLower(file)]; i++ {
				file = filepath.Join(ddir, stem+"-"+strconv.FormatInt(time.Now().Unix(), 10)+"-"+strconv.Itoa(i)+".vhdx")
			}
			if original && err == nil {
				res.Notes = append(res.Notes, fmt.Sprintf("%s exists already and is kept: disk %s is restored as %s", filepath.Join(ddir, base), d.Key, file))
			}
		}
		used[strings.ToLower(file)] = true
		opts.Log("writing disk", "key", d.Key, "file", file)
		if inPlace {
			created = append(created, file) // our unique directory, including partial New-VHD failures
		}
		if _, err := ps(ctx, `New-VHD -Path `+psq(file)+` -SizeBytes `+strconv.FormatUint(d.Size, 10)+` -Dynamic | Out-Null`); err != nil {
			return nil, fmt.Errorf("create %s: %w", file, err)
		}
		if !inPlace {
			created = append(created, file)
		}
		if err := writeDisk(ctx, r, &sn.Images[d.Image], file, progress); err != nil {
			return nil, fmt.Errorf("%s: %w", d.Key, err)
		}
		disks = append(disks, placed{vd, file})
		res.Disks = append(res.Disks, d.Key+" -> "+file)
		res.Bytes += d.Size
	}
	// No repository reads or VHD reconstruction remain when we stop the VM.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inPlace {
		opts.Log("restoring in place", "name", existing.Name)
		cutover = true
		if clustered {
			// Stop only the VM resource, leaving its configuration registered.
			if _, err := ps(ctx, `$r = `+psClusterResource(existing.ID)+`; if (-not $r) { throw 'the cluster role of the VM was not found' }; Stop-ClusterResource -Name $r.Name | Out-Null`); err != nil {
				return nil, fmt.Errorf("stop the VM's cluster role (restored disks retained in %s): %w", dir, err)
			}
		}
		out, err := ps(ctx, `$vm = Get-VM -Id `+psq(existing.ID)+`; if ($vm.State -ne 'Off') { Stop-VM -VM $vm -TurnOff -Force }; `+
			`Get-VMSnapshot -VM $vm | Remove-VMSnapshot -IncludeAllChildSnapshots; $t = 0; `+
			`while ("$((Get-VM -Id `+psq(existing.ID)+`).Status)" -match 'Merg' -and $t -lt 3600) { Start-Sleep 2; $t += 2 }; `+
			`if ($t -ge 3600) { throw 'checkpoint merge timed out' }; `+
			// Disks the job excluded from the backup stay attached as they are.
			`$keep = @(`+keepList(g.ExcludedDisks)+`); $d = @(Get-VMHardDiskDrive -VM $vm | Where-Object { $keep -notcontains ("$($_.ControllerType)".ToLower() + $_.ControllerNumber + ':' + $_.ControllerLocation) }); `+
			`$p = @($d | ForEach-Object { $_.Path }); $d | Remove-VMHardDiskDrive; $p -join "`+"`n"+`"`)
		if err != nil {
			return nil, fmt.Errorf("prepare the existing VM (restored disks retained in %s; inspect VM attachments before retrying): %w", dir, err)
		}
		for _, p := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if p = strings.TrimSpace(p); p != "" {
				res.Notes = append(res.Notes, fmt.Sprintf("old disk kept at %s - delete it when the restored VM works", p))
			}
		}
	}

	// Create the VM (or update the existing one) with the backed up settings.
	var s strings.Builder
	gen := max(cfg.Generation, 1)
	if inPlace {
		fmt.Fprintf(&s, `$vm = Get-VM -Id %s; `, psq(existing.ID))
		gen = existing.Generation
	} else {
		path := ""
		if opts.Cluster {
			// A cluster role needs the VM's configuration on shared storage
			// too: it goes next to the disks.
			path = " -Path " + psq(folder)
		}
		// #97: a recreated VM keeps its configuration where it was. New-VM
		// -Path puts it into a folder named after the VM below that path, so
		// only a configuration in such a folder can be placed again; one in
		// the host's default folder goes there anyway.
		if original && cfg.ConfigPath != "" && strings.EqualFold(filepath.Base(cfg.ConfigPath), name) {
			if p, ok := vmFolder(filepath.Dir(cfg.ConfigPath), "configuration"); ok {
				path = " -Path " + psq(p)
			}
		}
		fmt.Fprintf(&s, `$vm = New-VM -Name %s -Generation %d -MemoryStartupBytes %d -NoVHD%s; `, psq(name), gen, max(cfg.Memory, 512<<20), path)
		// Windows turns automatic checkpoints on for new VMs; every start
		// would then leave an .avhdx next to the restored disk.
		s.WriteString(`if ((Get-Command Set-VM).Parameters.ContainsKey('AutomaticCheckpointsEnabled')) { Set-VM -VM $vm -AutomaticCheckpointsEnabled $false }; `)
	}
	if cfg.CPU > 0 {
		fmt.Fprintf(&s, `Set-VMProcessor -VM $vm -Count %d; `, cfg.CPU)
	}
	if cfg.Dynamic && cfg.MemMin > 0 && cfg.MemMax >= cfg.Memory {
		fmt.Fprintf(&s, `Set-VMMemory -VM $vm -DynamicMemoryEnabled $true -MinimumBytes %d -MaximumBytes %d -StartupBytes %d; `, cfg.MemMin, cfg.MemMax, cfg.Memory)
	} else if inPlace && cfg.Memory > 0 {
		fmt.Fprintf(&s, `Set-VMMemory -VM $vm -DynamicMemoryEnabled $false -StartupBytes %d; `, cfg.Memory)
	}
	if !inPlace {
		s.WriteString(`Get-VMNetworkAdapter -VM $vm | Remove-VMNetworkAdapter; `)
	}
	for i, n := range cfg.NICs {
		if inPlace {
			break // the existing adapters stay
		}
		// An adapter that was not connected stays so (Get-VMSwitch rejects an
		// empty name).
		if n.Switch == "" {
			s.WriteString(`$sw = $null; `)
		} else {
			fmt.Fprintf(&s, `$sw = Get-VMSwitch -Name %s -ErrorAction SilentlyContinue; `, psq(n.Switch))
		}
		mac := ""
		// A restore in place keeps the MAC address (also a dynamically assigned
		// one), so the guest keeps its network identity; copies get new ones.
		if !clone && n.MAC != "" {
			mac = ` -StaticMacAddress ` + psq(n.MAC)
		}
		fmt.Fprintf(&s, `if ($sw) { $nic = Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter %d' -SwitchName %s%s -Passthru } else { $nic = Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter %d'%s -Passthru; if (%s) { 'NOSWITCH:' + %s } }; `,
			i+1, psq(n.Switch), mac, i+1, mac, psq(n.Switch), psq(n.Switch))
		if n.VLAN > 0 {
			fmt.Fprintf(&s, `Set-VMNetworkAdapterVlan -VMNetworkAdapter $nic -Access -VlanId %d; `, n.VLAN)
		}
	}
	for _, d := range disks {
		if d.disk.Type == "SCSI" {
			fmt.Fprintf(&s, `while (@(Get-VMScsiController -VM $vm).Count -le %d) { Add-VMScsiController -VM $vm }; `, d.disk.Number)
		}
		fmt.Fprintf(&s, `Add-VMHardDiskDrive -VM $vm -ControllerType %s -ControllerNumber %d -ControllerLocation %d -Path %s; `,
			d.disk.Type, d.disk.Number, d.disk.Location, psq(d.path))
	}
	tpmFinish := ""
	if gen == 2 && !inPlace {
		sb := "Off"
		if strings.EqualFold(cfg.SecureBoot, "On") {
			sb = "On"
		}
		fmt.Fprintf(&s, `Set-VMFirmware -VM $vm -EnableSecureBoot %s; `, sb)
		if sb == "On" && cfg.Template != "" {
			fmt.Fprintf(&s, `Set-VMFirmware -VM $vm -SecureBootTemplate %s; `, psq(cfg.Template))
		}
		if cfg.TPM {
			setup, finish, cleanup, err := tpmRestoreScript(ctx, r, cfg, dir)
			defer cleanup()
			if err != nil {
				return nil, err
			}
			s.WriteString(setup)
			tpmFinish = finish
		}
	}
	if gen == 2 {
		s.WriteString(`Set-VMFirmware -VM $vm -FirstBootDevice (Get-VMHardDiskDrive -VM $vm | Select-Object -First 1); `)
	}
	if cfg.Checkpoint != "" {
		fmt.Fprintf(&s, `Set-VM -VM $vm -CheckpointType %s; `, psq(cfg.Checkpoint))
	}
	if original {
		if cfg.SnapshotPath != "" {
			if p, ok := vmFolder(cfg.SnapshotPath, "checkpoints"); ok {
				fmt.Fprintf(&s, `Set-VM -VM $vm -SnapshotFileLocation %s; `, psq(p))
			}
		}
		if cfg.PagingPath != "" {
			if p, ok := vmFolder(cfg.PagingPath, "smart paging file"); ok {
				fmt.Fprintf(&s, `Set-VM -VM $vm -SmartPagingFilePath %s; `, psq(p))
			}
		}
	}
	s.WriteString(tpmFinish)
	fmt.Fprintf(&s, `Set-VM -VM $vm -Notes %s; 'ID:' + $vm.Id.Guid`, psq(strings.TrimSpace(cfg.Notes+"\nRestored by BackupZit from the backup of "+sn.Time.Local().Format("2006-01-02 15:04"))))
	out, err := ps(ctx, s.String())
	if err != nil {
		if !inPlace {
			_, _ = ps(context.Background(), `Get-VM -Name `+psq(name)+` -ErrorAction SilentlyContinue | Remove-VM -Force`)
		} else {
			return nil, fmt.Errorf("update the VM (restored disks retained in %s; original disk files kept at their paths; inspect VM attachments before retrying): %w", dir, err)
		}
		return nil, fmt.Errorf("create the VM: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ID:"):
			res.ID = strings.TrimPrefix(line, "ID:")
		case strings.HasPrefix(line, "TPM:"):
			res.Notes = append(res.Notes, tpmNote(line))
		case strings.HasPrefix(line, "NOSWITCH:"):
			res.Notes = append(res.Notes, fmt.Sprintf("virtual switch %q does not exist on this host; the network adapter is not connected", strings.TrimPrefix(line, "NOSWITCH:")))
		}
	}
	if res.ID == "" {
		return nil, errors.New("the new VM did not report its ID")
	}
	ok = true
	res.Name, res.NewMACs = name, clone
	// Only a VM that was clustered, or whose files are on a Cluster Shared
	// Volume, becomes a role: a role on a local disk could not fail over.
	if opts.Cluster && !clustered && (cfg.Clustered || onCSV(dir)) {
		if _, err := ps(ctx, `Add-ClusterVirtualMachineRole -VMId `+psq(res.ID)+` | Out-Null`); err != nil {
			res.Notes = append(res.Notes, "VM restored on this node but not added to the cluster (are its files on a Cluster Shared Volume?): "+err.Error())
		} else {
			clustered = true
			res.Notes = append(res.Notes, "VM added to the cluster as a role")
		}
	}
	if opts.Start && clustered {
		if _, err := ps(ctx, `$r = `+psClusterResource(res.ID)+`; if (-not $r) { throw 'the VM is no cluster role' }; `+
			// Right after Add-ClusterVirtualMachineRole the role may still be
			// settling and go offline again: start it until the VM is online.
			`for ($i = 0; $i -lt 10; $i++) { Start-ClusterGroup -Name $r.OwnerGroup.Name -Wait 60 | Out-Null; if ((Get-ClusterResource -Name $r.Name).State -eq 'Online') { break }; Start-Sleep 3 }; `+
			`if ((Get-ClusterResource -Name $r.Name).State -ne 'Online') { throw 'the cluster role did not come online' }`); err != nil {
			res.Notes = append(res.Notes, "VM restored but its cluster role could not be started: "+err.Error())
		} else {
			res.Started = true
		}
	} else if opts.Start {
		if _, err := ps(ctx, `Start-VM -VM (Get-VM -Id `+psq(res.ID)+`)`); err != nil {
			res.Notes = append(res.Notes, "VM restored but could not be started: "+err.Error())
		} else {
			res.Started = true
		}
	}
	return res, nil
}

// writeDisk writes a restored disk (a variable for tests).
var writeDisk = writeVHD

// writeVHD writes a disk image into a new virtual disk file.
func writeVHD(ctx context.Context, r *repo.Repository, img *repo.DiskImage, file string, progress func(uint64)) error {
	ad, err := attachVHD(file, false)
	if err != nil {
		return err
	}
	defer ad.close()
	f, err := ad.openForWrite()
	if err != nil {
		return err
	}
	defer f.Close()
	if err := diskimg.Write(ctx, r, img, f, false, progress); err != nil {
		return err
	}
	return f.Sync()
}

// findByName returns the only VM with this name, if there is exactly one.
func findByName(ctx context.Context, name string) *vmInfo {
	out, err := ps(ctx, `@(Get-VM | Where-Object Name -eq `+psq(name)+` | ForEach-Object { $_.Id.Guid })`)
	if err != nil {
		return nil
	}
	ids := strings.Fields(strings.TrimSpace(string(out)))
	if len(ids) != 1 {
		return nil
	}
	vm, err := getVM(ctx, ids[0])
	if err != nil {
		return nil
	}
	return vm
}

// originalDiskPath is the path of the disk file at backup time: from the
// VM's settings in the backup, else from the disk's record.
func originalDiskPath(key, volume string, cfgDisks []vmDisk) string {
	for _, d := range cfgDisks {
		if strings.EqualFold(d.key(), key) && d.Path != "" {
			return d.Path
		}
	}
	return volume
}

// missingFolders lists the folders of path that do not exist yet, the
// outermost first.
func missingFolders(path string) []string {
	var m []string
	for p := filepath.Clean(path); ; {
		if _, err := os.Lstat(p); err == nil || !errors.Is(err, os.ErrNotExist) {
			break
		}
		m = append([]string{p}, m...)
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return m
}

// psClusterResource is the PowerShell expression for the cluster resource
// of the VM with GUID id ($null when the VM is no cluster role). Not
// Select-Object -First: stopping the pipeline of the cluster cmdlets ends
// the whole script silently, as if it had succeeded.
func psClusterResource(id string) string {
	return `@(Get-ClusterResource -ErrorAction SilentlyContinue | Where-Object { $_.ResourceType.Name -eq 'Virtual Machine' -and (Get-ClusterParameter -InputObject $_ -Name VmID -ErrorAction SilentlyContinue).Value -eq ` + psq(id) + ` })[0]`
}

// keepList is a PowerShell array body of the controller locations of the
// disks a backup excluded ('scsi0:1','ide0:1'); only valid keys are listed.
func keepList(ds []repo.ExcludedDisk) string {
	var s []string
	for _, d := range ds {
		if k := strings.ToLower(d.Key); diskKeyRe.MatchString(k) {
			s = append(s, "'"+k+"'")
		}
	}
	return strings.Join(s, ",")
}

// isShare reports whether folder is on an SMB share (\server\share\...).
func isShare(folder string) bool {
	f := strings.ToUpper(folder)
	if strings.HasPrefix(f, `\?\UNC\`) {
		return true
	}
	return strings.HasPrefix(f, `\`) && !strings.HasPrefix(f, `\?\`) && !strings.HasPrefix(f, `\.\`)
}

// stagingFolder creates a new folder of ours with a random name in p
// (private: only the system, administrators and Hyper-V administrators
// may change it).
func stagingFolder(p *fsutil.Pinned, private bool) (*fsutil.Pinned, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	return p.CreatePrivate("backupzit-restore-"+hex.EncodeToString(b[:]), private)
}
