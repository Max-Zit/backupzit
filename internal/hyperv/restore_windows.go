package hyperv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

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
	existing, err := lookupVM(ctx, g.ID)
	if err != nil {
		return nil, err
	}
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
		if existing, err = findByName(ctx, cfg.Name); err != nil {
			return nil, err
		}
	}
	if opts.Cluster && !opts.AsNew && existing == nil {
		// The VM may run on another node: restoring it here would create a
		// second VM with its name next to the cluster's.
		// A failed query is not "no such role" (0.73, review R1-2).
		out, err := ps(ctx, `$r = `+psClusterResource(g.ID)+`; if ($r) { "$($r.OwnerNode)" }`)
		if err != nil {
			return nil, fmt.Errorf("ask the cluster whether VM %q runs on another node: %w", cfg.Name, err)
		}
		if owner := strings.TrimSpace(string(out)); owner != "" {
			return nil, fmt.Errorf("VM %q runs on node %s of the cluster now; restore it in place there, or restore it as a new VM", cfg.Name, owner)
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
	// #97: a VM recreated after it was deleted, with no folder chosen, goes
	// back to its own folder (recorded by the backup when it was not the
	// host's default): its disks, configuration, checkpoints and smart
	// paging file where they were. Only on the host the backup was made on,
	// or when the VM was on a Cluster Shared Volume (the same path on every
	// node): on another host the folders of the original host mean nothing,
	// and the VM goes to this host's default folders as before.
	here, _ := os.Hostname()
	sameHost := (sn.Hostname != "" && strings.EqualFold(sn.Hostname, here)) || onCSV(cfg.Path)
	recreate := folder == "" && !opts.AsNew && !inPlace && sameHost
	if !inPlace && !recreate {
		// Before any folder or disk: a restore as a new VM must not wait for
		// its disks only to find the name taken (the check after the import
		// below covers a recreated VM that is created anew).
		if err := nameFree(ctx, name); err != nil {
			return nil, err
		}
	}
	vmDir := ""
	if recreate && strings.EqualFold(name, cfg.Name) && safeWinName(filepath.Base(cfg.Path)) {
		if _, names, abs := splitWinPath(cfg.Path); abs && len(names) > 0 {
			vmDir = filepath.Clean(cfg.Path)
		}
	}
	if vmDir != "" && onCSV(vmDir) {
		// On a Cluster Shared Volume the folder is the same on every node,
		// and a VM that is no cluster role is visible only on its node.
		notes, err := csvRecreateCheck(ctx, cfg, vmDir)
		if err != nil {
			return nil, err
		}
		res.Notes = append(res.Notes, notes...)
	}
	var pinned *fsutil.Pinned
	if vmDir != "" {
		if pinned, err = fsutil.PinFolder(filepath.Dir(vmDir), true); err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("the VM's original folder %s cannot be used (%s): it is restored to the host's default folders", vmDir, lastLine(err.Error())))
			vmDir = ""
		} else {
			folder = pinned.Path()
		}
	}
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
	if pinned == nil {
		if pinned, err = fsutil.PinFolder(folder, true); err != nil {
			return nil, fmt.Errorf("folder for the disks: %w", err)
		}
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
	private := !isShare(folder)
	removeDir := false // our own folder, removed again if the restore fails early
	var vf *fsutil.Pinned
	if inPlace {
		vf, err = stagingFolder(pinned, private)
		removeDir = true
	} else {
		created := false
		sub := strings.TrimSpace(unsafeName.ReplaceAllString(name, "_"))
		if vmDir != "" {
			sub = filepath.Base(vmDir)
		}
		vf, created, err = pinned.Sub(sub, true, private)
		if err == nil && !created && private && vf.OthersMayChange() {
			// An existing folder (of a VM removed earlier, say) that others
			// may change: the disks go into a folder of ours inside it.
			vmFolders = append(vmFolders, vf)
			if vf, err = stagingFolder(vf, true); err == nil {
				removeDir = true
				res.Notes = append(res.Notes, fmt.Sprintf("other users may change %s: the disks are in %s", vmFolders[0].Path(), vf.Path()))
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("create the folder for the disks in %s: %w", folder, err)
	}
	vmFolders = append(vmFolders, vf)
	dir := vf.Path()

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
	// Each disk keeps its file name and its folder below the VM's folder
	// (#97). A restore in place keeps naming them after their controller
	// location: they go into its staging folder, next to the VM's disks.
	hold := func(p *fsutil.Pinned) { vmFolders = append(vmFolders, p) }
	placer := newDiskPlacer(vf, private, hold)
	// vmHome: the recreated VM is in its original folder itself (not in a
	// folder of ours inside it), so its other files can go back there too.
	vmHome := vmDir != "" && !removeDir
	// A disk the VM had outside its folder (on another volume, say) goes
	// back to its own folder when the VM is in its original folder, with
	// the same rules: the folder is pinned, and one that others may change
	// gets a folder of ours for the disk.
	outside := map[string]*diskPlacer{}
	var others []*diskPlacer // in the order made, for their notes
	outsidePlacer := func(orig string) *diskPlacer {
		od := dirOf(orig)
		if !vmHome || od == "" || !filepath.IsAbs(od) || within(od, vmDir) {
			return placer
		}
		k := strings.ToLower(filepath.Clean(od))
		if p, ok := outside[k]; ok {
			return p
		}
		p := placer
		if pin, err := fsutil.PinFolder(od, true); err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("the disk's original folder %s cannot be used (%s): the disk is in %s", od, lastLine(err.Error()), vf.Path()))
		} else {
			hold(pin)
			own := !isShare(od)
			if own && pin.OthersMayChange() {
				if sf, err := stagingFolder(pin, true); err != nil {
					res.Notes = append(res.Notes, fmt.Sprintf("the disk's original folder %s cannot be used (%s): the disk is in %s", od, lastLine(err.Error()), vf.Path()))
					pin = nil
				} else {
					hold(sf)
					placer.made = append(placer.made, sf.Path())
					res.Notes = append(res.Notes, fmt.Sprintf("other users may change %s: the disks are in %s", od, sf.Path()))
					pin = sf
				}
			}
			if pin != nil {
				p = newDiskPlacer(pin, own, hold)
				others = append(others, p)
			}
		}
		outside[k] = p
		return p
	}
	origPaths := make(map[string]string)
	for _, d := range cfg.Disks {
		origPaths[d.key()] = d.Path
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
			if removeDir || len(placer.made) > 0 {
				releaseFolders() // our handles would keep them
				for i := len(placer.made) - 1; i >= 0; i-- {
					_ = os.Remove(placer.made[i]) // only folders of this restore, and only when empty
				}
				if removeDir {
					_ = os.Remove(dir) // only our own folder, and only when empty
				}
			}
		}
	}()
	type placed struct {
		disk vmDisk
		path string
	}
	var disks []placed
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
		var rel []string
		dp := placer
		if !inPlace {
			p := origPaths[d.Key] // the disk file the VM had at the backup
			if p == "" {
				p = d.Volume
			}
			rel = restoredDiskPath(cfg.Path, cfg.Name, p)
			if len(rel) == 1 {
				dp = outsidePlacer(p)
			}
		}
		file, err := dp.file(d.Key, rel)
		if err != nil {
			return nil, err
		}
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
	res.Notes = append(res.Notes, placer.notes...)
	// ownFolder makes the recreated VM's folder p for its checkpoints or
	// smart paging file usable and holds it like the disks' folders; it
	// returns "" when p is not recorded or cannot be used. Hyper-V writes
	// there itself, so a folder others may change is not used: the VM keeps
	// the default.
	ownFolder := func(p, what string) string {
		if p == "" || !filepath.IsAbs(p) {
			return ""
		}
		pin, err := fsutil.PinFolder(p, true)
		if err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("the original folder for the VM's %s, %s, cannot be used (%s): the default is used", what, p, lastLine(err.Error())))
			return ""
		}
		hold(pin)
		if !isShare(p) && pin.OthersMayChange() {
			res.Notes = append(res.Notes, fmt.Sprintf("other users may change %s: the VM's %s uses the default folder", p, what))
			return ""
		}
		return pin.Path()
	}
	for _, p := range others {
		res.Notes = append(res.Notes, p.notes...)
	}
	// No repository reads or VHD reconstruction remain when we stop the VM.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inPlace {
		// The cutover turns the VM off and deletes all its checkpoints: not
		// while a backup of the VM on this host reads its checkpoint (M-13).
		// The VM's state is read again after the wait. Until then nothing
		// was changed, so a cancelled wait only removes the new disks.
		unlock, err := lockVM(ctx, existing.ID, true)
		if err != nil {
			return nil, err
		}
		defer unlock()
		now, err := lookupVM(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		if now == nil {
			return nil, fmt.Errorf("VM %q is no longer on this host (deleted or moved during the restore); nothing was changed", existing.Name)
		}
		existing, name, clustered = now, now.Name, now.Clustered
		opts.Log("restoring in place", "name", existing.Name)
		cutover = true
		// From here to the end nothing interrupts the restore (a cancel, the
		// time limit, the agent stopping): between the old disks and the new
		// ones the VM has none.
		cctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Hour)
		defer stop()
		ctx = cctx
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
		if _, err := ps(ctx, newGenerationID(existing.ID)); err != nil {
			opts.Log("the VM keeps its generation ID", "vm", existing.Name, "error", err.Error())
			res.Notes = append(res.Notes, "the VM could not get a new generation ID ("+lastLine(err.Error())+"): if it is an Active Directory domain controller, it does not notice that it was restored; restore it as a new VM instead. Look also for a checkpoint \"BackupZit restore …\" of the VM and delete it")
		}
	}

	restoredNotes := strings.TrimSpace(cfg.Notes + "\nRestored by BackupZit from the backup of " + sn.Time.Local().Format("2006-01-02 15:04"))
	// A deleted VM with a vTPM comes back with it only by importing the
	// configuration saved with the backup (#100): whatever is copied into a
	// VM defined anew, Hyper-V gives it a new vTPM (lab test with tpm2-tools
	// in the guest). The import needs the configuration in the backup; the
	// configuration goes into the folder of this restore (the VM's own when
	// it goes back there, otherwise the folder of ours that holds the
	// disks), which both are held so that nobody can change them. A restore
	// as new (a copy), in place, or with a folder chosen keeps the restore
	// that creates the VM anew, with its note about the new vTPM.
	var out []byte
	imported := false
	// The import brings the VM back under the name in its configuration:
	// only for a restore under that name, and only while no VM has it (two
	// VMs of that name read as none above) (0.72 review R1-8).
	if recreate && strings.EqualFold(name, cfg.Name) && max(cfg.Generation, 1) == 2 && cfg.TPM && guidRe.MatchString(cfg.ID) &&
		cfg.VMConfig != "" && cfg.GuestState != "" && cfg.KeyProtector != "" {
		if err := nameFree(ctx, cfg.Name); err != nil {
			return nil, err
		}
		cx, gs, rs, err := loadImportBlobs(ctx, r, cfg)
		if err != nil {
			res.Notes = append(res.Notes, "the configuration and vTPM state of the backup could not be read ("+lastLine(err.Error())+"): the VM is created anew, with a new vTPM")
		} else {
			paths := make(map[string]string, len(disks))
			for _, d := range disks {
				paths[d.disk.key()] = d.path
			}
			out, err = importRestore(ctx, cfg, dir, paths, cx, gs, rs, restoredNotes)
			if err != nil {
				opts.Log("restore by import failed", "vm", cfg.Name, "error", err.Error())
				res.Notes = append(res.Notes, "the VM could not come back by importing the configuration saved with the backup ("+lastLine(err.Error())+"): it is created anew, with a new vTPM")
				out = nil
			} else {
				imported = true
			}
		}
	}
	if !imported && !inPlace {
		// A new VM never takes the name of one that exists: Hyper-V allows
		// duplicates, and a second VM of that name is easy to confuse (A2).
		if err := nameFree(ctx, name); err != nil {
			return nil, err
		}
	}
	if !imported {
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
			if vmHome && strings.EqualFold(filepath.Base(vmDir), name) {
				// New-VM -Path puts the configuration into a folder named after
				// the VM below it: the VM's original folder (#97).
				path = " -Path " + psq(folder)
			}
			// The new VM's Id comes first, so that a failure later in the
			// script removes this VM and no other (A2: removing by name could
			// hit a production VM of the same name).
			fmt.Fprintf(&s, `$vm = New-VM -Name %s -Generation %d -MemoryStartupBytes %d -NoVHD%s; 'NEWID:' + $vm.Id.Guid; `, psq(name), gen, max(cfg.Memory, 512<<20), path)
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
			addNICs(&s, cfg, clone)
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
		if recreate {
			// #97: checkpoints and the smart paging file where they were, when
			// the backup recorded a folder other than the host's default.
			if p := ownFolder(cfg.SnapshotPath, "checkpoints"); p != "" {
				fmt.Fprintf(&s, `Set-VM -VM $vm -SnapshotFileLocation %s; `, psq(p))
			}
			if p := ownFolder(cfg.PagingPath, "smart paging file"); p != "" {
				fmt.Fprintf(&s, `Set-VM -VM $vm -SmartPagingFilePath %s; `, psq(p))
			}
		}
		s.WriteString(tpmFinish)
		fmt.Fprintf(&s, `Set-VM -VM $vm -Notes %s; 'ID:' + $vm.Id.Guid`, psq(restoredNotes))
		out, err = ps(ctx, s.String())
		if err != nil {
			if !inPlace {
				if id := createdVMID(out); id != "" {
					_, _ = ps(context.Background(), `Get-VM -Id `+psq(id)+` -ErrorAction SilentlyContinue | Remove-VM -Force`)
				}
			} else {
				return nil, fmt.Errorf("update the VM (restored disks retained in %s; original disk files kept at their paths; inspect VM attachments before retrying): %w", dir, err)
			}
			return nil, fmt.Errorf("create the VM: %w", err)
		}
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

// addNICs writes the PowerShell that gives $vm the backed up network
// adapters: one per adapter of the backup, connected to the switch of the
// same name when it exists (NOSWITCH: otherwise), with the adapter's MAC
// address unless the VM is a copy (new addresses), and its VLAN. An adapter
// that was not connected stays so (Get-VMSwitch rejects an empty name).
func addNICs(s *strings.Builder, cfg vmInfo, clone bool) {
	for i, n := range cfg.NICs {
		if n.Switch == "" {
			s.WriteString(`$sw = $null; `)
		} else {
			fmt.Fprintf(s, `$sw = Get-VMSwitch -Name %s -ErrorAction SilentlyContinue; `, psq(n.Switch))
		}
		mac := ""
		// A restore in place keeps the MAC address (also a dynamically assigned
		// one), so the guest keeps its network identity; copies get new ones.
		if !clone && n.MAC != "" {
			mac = ` -StaticMacAddress ` + psq(n.MAC)
		}
		fmt.Fprintf(s, `if ($sw) { $nic = Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter %d' -SwitchName %s%s -Passthru } else { $nic = Add-VMNetworkAdapter -VM $vm -Name 'Network Adapter %d'%s -Passthru; if (%s) { 'NOSWITCH:' + %s } }; `,
			i+1, psq(n.Switch), mac, i+1, mac, psq(n.Switch), psq(n.Switch))
		if n.VLAN > 0 {
			fmt.Fprintf(s, `Set-VMNetworkAdapterVlan -VMNetworkAdapter $nic -Access -VlanId %d; `, n.VLAN)
		}
	}
}

// loadImportBlobs loads what brings a deleted VM back by import (#100):
// the configuration (VMCX), the guest state (VMGS) and the runtime state
// (VMRS) saved with the backup. The runtime state may be empty (no
// checkpoint in the backup): the restore writes no runtime state file then,
// and the import falls back to creating the VM anew when Hyper-V refuses
// the configuration for it. (A variable for tests.)
var loadImportBlobs = func(ctx context.Context, r *repo.Repository, cfg vmInfo) (cx, gs, rs []byte, err error) {
	if cx, err = loadBlob(ctx, r, cfg.VMConfig); err != nil {
		return nil, nil, nil, err
	}
	if gs, err = loadBlob(ctx, r, cfg.GuestState); err != nil {
		return nil, nil, nil, err
	}
	if cfg.RuntimeState != "" {
		if rs, err = loadBlob(ctx, r, cfg.RuntimeState); err != nil {
			return nil, nil, nil, err
		}
	}
	return cx, gs, rs, nil
}

func loadBlob(ctx context.Context, r *repo.Repository, s string) ([]byte, error) {
	id, err := repo.ParseID(s)
	if err != nil {
		return nil, err
	}
	return r.LoadBlob(ctx, repo.DataBlob, id)
}

// importRestore brings a deleted VM back by importing the configuration
// saved with the backup (#100): the VM keeps its ID, name and vTPM, where a
// VM defined anew gets a new vTPM whatever is copied into it. The
// configuration and guest state go into Virtual Machines below dir (the
// VM's own folder), the drives of the configuration are pointed at the
// restored disks, and the adapters are detached and added like a restore
// that creates the VM anew does (a switch that is gone must not block the
// import). Disks the job excluded are detached: they are not restored. The
// script prints the lines the caller parses like the other restore (ID:,
// TPM:kept).
//
// A failed import leaves no VM, but Hyper-V may keep the attempt as a
// planned VM, which holds the VM's ID: it is removed, like the files, so a
// retry can import again.
func importRestore(ctx context.Context, cfg vmInfo, dir string, diskPaths map[string]string, cx, gs, rs []byte, notes string) ([]byte, error) {
	cfgDir := filepath.Join(dir, "Virtual Machines")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return nil, err
	}
	cxFile := filepath.Join(cfgDir, cfg.ID+".vmcx")
	gsFile := filepath.Join(cfgDir, cfg.ID+".vmgs")
	rsFile := filepath.Join(cfgDir, cfg.ID+".VMRS")
	// Only new files: one that exists belongs to a VM this host cannot see
	// (on another node of a Cluster Shared Volume, say) and must not be
	// overwritten; on failure only the files written here are removed
	// (0.72 review R1-2).
	var created []string
	removeCreated := func() {
		for _, f := range created {
			_ = os.Remove(f)
		}
	}
	writeNew := func(file string, b []byte) error {
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a file named by the VM ID in this restore's folder
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("%s exists already: the VM's configuration may still be in use", file)
			}
			return err
		}
		created = append(created, file)
		_, werr := f.Write(b)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return werr
	}
	// The configuration names a runtime state file; Hyper-V refuses a
	// missing one. Without a saved state (no checkpoint in the backup) no
	// file is written: the import fails and the VM is created anew.
	if _, err := os.Lstat(rsFile); err == nil {
		return nil, fmt.Errorf("%s exists already: the VM's configuration may still be in use", rsFile)
	}
	if err := writeNew(cxFile, cx); err != nil {
		removeCreated()
		return nil, err
	}
	if err := writeNew(gsFile, gs); err != nil {
		removeCreated()
		return nil, err
	}
	if len(rs) > 0 {
		if err := writeNew(rsFile, rs); err != nil {
			removeCreated()
			return nil, err
		}
	}
	var s strings.Builder
	// The VM comes back with its own ID: in a recreate it is free (the VM
	// with this ID and name is gone, both were checked). When it is taken
	// anyway, Compare-VM refuses with that error and the VM is created anew
	// instead - Compare-VM -GenerateNewId hung indefinitely in the lab, with
	// a big and a small runtime state file alike.
	fmt.Fprintf(&s, `$report = Compare-VM -Path %s -ErrorAction Stop; `, psq(cxFile))
	s.WriteString(`$vm = $report.VM; `)
	s.WriteString(`$map = @{ `)
	keys := make([]string, 0, len(diskPaths))
	for k := range diskPaths {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&s, `'%s' = %s; `, k, psq(diskPaths[k]))
	}
	s.WriteString(`}; `)
	// Every drive of the configuration is a disk of the backup (pointed at
	// the file just restored) or one the job excluded (detached). The loop
	// variable is $d: a foreach statement sets no $_.
	s.WriteString(`foreach ($d in @(Get-VMHardDiskDrive -VM $vm)) { $k = ("$($d.ControllerType)".ToLower() + $d.ControllerNumber + ':' + $d.ControllerLocation); if ($map.ContainsKey($k)) { Set-VMHardDiskDrive -VMHardDiskDrive $d -Path $map[$k] -ErrorAction Stop } else { Remove-VMHardDiskDrive -VMHardDiskDrive $d -ErrorAction Stop } }; `)
	s.WriteString(`Get-VMNetworkAdapter -VM $vm | Remove-VMNetworkAdapter -ErrorAction Stop; `)
	addNICs(&s, cfg, false)
	s.WriteString(`Import-VM -CompatibilityReport $report -ErrorAction Stop; `)
	s.WriteString(`$vm = Get-VM -Id $vm.Id -ErrorAction Stop; `)
	// The restored disks are new files: the boot entries of the
	// configuration pointed at the drives and do not match them any more
	// (the firmware boots nothing and would try the network). Like the
	// restore that creates the VM anew, the first disk boots first.
	s.WriteString(`if ($vm.Generation -eq 2) { Set-VMFirmware -VM $vm -FirstBootDevice (Get-VMHardDiskDrive -VM $vm | Select-Object -First 1) }; `)
	s.WriteString(`'ID:' + $vm.Id.Guid; `)
	s.WriteString(`'TPM:kept'; `)
	fmt.Fprintf(&s, `try { Set-VM -VM $vm -Notes %s } catch { }; `, psq(notes))
	out, err := ps(ctx, s.String())
	if err != nil {
		// Only what this import left behind: a VM with the ID whose
		// configuration is in this restore's folder (when the ID was taken
		// by another VM meanwhile, Compare-VM refused, and that VM is not
		// touched), and the planned VM of the attempt, whose WMI Name is the
		// VM's ID (ElementName holds the display name).
		_, _ = ps(context.Background(), `Get-VM -Id `+psq(cfg.ID)+` -ErrorAction SilentlyContinue | Where-Object { "$($_.ConfigurationLocation)".TrimEnd('\') -eq `+psq(strings.TrimRight(dir, `\`))+` } | Remove-VM -Force; `+
			`$svc = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualSystemManagementService; `+
			`Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_PlannedComputerSystem | Where-Object { $_.Name -eq `+psq(cfg.ID)+` } | ForEach-Object { Invoke-CimMethod -InputObject $svc -MethodName DestroySystem -Arguments @{AffectedSystem = $_} | Out-Null }`)
		removeCreated()
		return nil, err
	}
	return out, nil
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
// A failed lookup is an error, not "no such VM" (0.72 review R1-2: a
// PowerShell or WMI hiccup made the restore recreate a VM that exists).
func findByName(ctx context.Context, name string) (*vmInfo, error) {
	out, err := ps(ctx, `@(Get-VM | Where-Object Name -eq `+psq(name)+` | ForEach-Object { $_.Id.Guid })`)
	if err != nil {
		return nil, fmt.Errorf("look for the VM %q: %w", name, err)
	}
	ids := strings.Fields(strings.TrimSpace(string(out)))
	if len(ids) != 1 || !guidRe.MatchString(ids[0]) {
		return nil, nil
	}
	return getVM(ctx, ids[0])
}

// lookupVM returns the VM with this ID, nil when this host has none; a
// failed lookup is an error (getVM fails for both).
func lookupVM(ctx context.Context, id string) (*vmInfo, error) {
	if !guidRe.MatchString(id) {
		return nil, nil // not a Hyper-V VM ID (an old backup): none
	}
	out, err := ps(ctx, `$vm = @(Get-VM | Where-Object { $_.Id.Guid -eq `+psq(id)+` })[0]; if ($vm) { @(`+psVMInfo+`) | ConvertTo-Json -Depth 5 -Compress }`)
	if err != nil {
		return nil, fmt.Errorf("look for the VM %s: %w", id, err)
	}
	vms, err := decodeVMs(out)
	if err != nil || len(vms) > 1 {
		return nil, fmt.Errorf("look for the VM %s: unexpected answer", id)
	}
	if len(vms) == 0 {
		return nil, nil
	}
	return &vms[0], nil
}

// csvRecreateCheck refuses to recreate a VM in its original folder on a
// Cluster Shared Volume while any node of the cluster may still have it
// (0.73, review R1-2). This host's Get-VM does not see a VM that is no
// cluster role and runs on another node, and the folder is the same on
// every node. So the VM's configuration file must be gone from its folder
// (the volume is shared: this holds for a node that is down too): that is
// the hard gate. Then every other node is asked whether it has a VM with
// this ID: one that has it stops the restore. A node that cannot be asked
// (down, or no access: the agent runs as SYSTEM and asks as the node's
// computer account, which other nodes often refuse) does not stop it, but
// the restore notes it with the reason (0.73 review M4). Choosing a folder
// or restoring as a new VM never touches the original folder's
// configuration and gives the VM a new identity.
func csvRecreateCheck(ctx context.Context, cfg vmInfo, vmDir string) (notes []string, err error) {
	refuse := func(why string) error {
		return fmt.Errorf("VM %q is not recreated in its folder %s on the Cluster Shared Volume: %s; restore it in place on the node that has it, choose a folder, or restore it as a new VM", cfg.Name, vmDir, why)
	}
	if !guidRe.MatchString(cfg.ID) {
		return nil, refuse("the backup does not record the VM's Hyper-V ID, so the other nodes cannot be asked")
	}
	for _, ext := range []string{".vmcx", ".xml"} {
		f := filepath.Join(vmDir, "Virtual Machines", cfg.ID+ext)
		if _, err := os.Lstat(f); err == nil {
			return nil, refuse("its configuration " + f + " is still there, so the VM may still exist on a node")
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, refuse("its configuration file cannot be checked (" + lastLine(err.Error()) + ")")
		}
	}
	// One line per other node: HAS, NONE, DOWN (neither up nor paused) or
	// FAIL (no answer). A paused node (drained for maintenance) still runs
	// VMs that did not move, so it is asked too.
	// Not Get-VM -Id: its "not found" error is worded in the host's language.
	out, err := ps(ctx, `foreach ($n in @(Get-ClusterNode -ErrorAction Stop)) { if ($n.Name -eq $env:COMPUTERNAME) { continue }; `+
		`if (@('Up', 'Paused') -notcontains "$($n.State)") { 'DOWN ' + $n.Name; continue }; `+
		`try { if (@(Get-VM -ComputerName $n.Name -ErrorAction Stop | Where-Object { $_.Id.Guid -eq `+psq(cfg.ID)+` }).Count -gt 0) { 'HAS ' + $n.Name } else { 'NONE ' + $n.Name } } `+
		`catch { 'FAIL ' + $n.Name + ' ' + ("$($_.Exception.Message)" -replace '\s+', ' ') } }; 'END'`)
	if err != nil {
		return nil, refuse("the nodes of the cluster cannot be listed (" + lastLine(err.Error()) + ")")
	}
	return csvNodesVerdict(string(out), cfg.Name, refuse)
}

// csvNodesVerdict reads the answer of the nodes (csvRecreateCheck): the
// restore notes for nodes that could not be asked, or the refusal.
func csvNodesVerdict(out, vm string, refuse func(string) error) (notes []string, err error) {
	unasked := func(node, why string) string {
		return fmt.Sprintf("node %s %s whether it has VM %q; the VM's configuration file was gone from its folder on the Cluster Shared Volume, so it was recreated there: if that node still has the VM, remove one of them", node, why, vm)
	}
	ended := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == "END" {
			ended = true
			continue
		}
		kind, rest, _ := strings.Cut(line, " ")
		node, msg, _ := strings.Cut(rest, " ")
		switch kind {
		case "NONE":
		case "HAS":
			return nil, refuse("node " + node + " has it")
		case "DOWN":
			notes = append(notes, unasked(node, "is not up and could not be asked"))
		case "FAIL":
			notes = append(notes, unasked(node, "could not be asked ("+msg+")"))
		default:
			return nil, refuse("unexpected answer from the cluster: " + line)
		}
	}
	if !ended {
		return nil, refuse("the nodes of the cluster did not all answer")
	}
	return notes, nil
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

// within reports whether folder dir is root or below it (case-insensitive).
func within(dir, root string) bool {
	d, r := strings.ToLower(filepath.Clean(dir)), strings.ToLower(filepath.Clean(root))
	return d == r || strings.HasPrefix(d, strings.TrimSuffix(r, `\`)+`\`)
}

// isShare reports whether folder is on an SMB share (\\server\share\... or
// \\?\UNC\server\share\...); \\?\C:\... and \\.\... are local.
func isShare(folder string) bool {
	f := strings.ToUpper(strings.ReplaceAll(folder, "/", `\`))
	if strings.HasPrefix(f, `\\?\UNC\`) {
		return true
	}
	return strings.HasPrefix(f, `\\`) && !strings.HasPrefix(f, `\\?\`) && !strings.HasPrefix(f, `\\.\`)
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

// maxDiskFile bounds the path of a restored disk that keeps its original
// name (#97), leaving room for the suffix of a name taken: longer ones are
// named as before, which the folder's own length allowed so far.
const maxDiskFile = 240

// diskPlacer chooses the files of the disks a restore creates in the
// restored VM's folder vf.
type diskPlacer struct {
	vf      *fsutil.Pinned
	private bool                      // new folders as private as the VM's folder (not on a share)
	hold    func(*fsutil.Pinned)      // keeps a folder pinned until the restore ends
	subs    map[string]*fsutil.Pinned // folders below vf by lower-case path; nil: not usable
	made    []string                  // folders this restore created
	taken   map[string]bool           // files chosen so far, lower case
	notes   []string
}

func newDiskPlacer(vf *fsutil.Pinned, private bool, hold func(*fsutil.Pinned)) *diskPlacer {
	return &diskPlacer{vf: vf, private: private, hold: hold, subs: make(map[string]*fsutil.Pinned), taken: make(map[string]bool)}
}

// file returns the file for the disk with controller location key: rel
// (restoredDiskPath) below the VM's folder, or <key>.vhdx in it as before
// 0.64. A file that exists, or that another disk of the restore takes, gets
// the suffix it always got. When a folder of rel cannot be used (others may
// change it, or it is no folder) the disk goes into the VM's folder.
func (p *diskPlacer) file(key string, rel []string) (string, error) {
	dir := p.vf
	name := strings.ReplaceAll(key, ":", "-") + ".vhdx"
	if len(rel) > 0 && len(utf16.Encode([]rune(filepath.Join(append([]string{p.vf.Path()}, rel...)...)))) <= maxDiskFile {
		name = rel[len(rel)-1]
		if sub := p.folder(rel[:len(rel)-1]); sub != nil {
			dir = sub
		}
	}
	file := filepath.Join(dir.Path(), name)
	taken := func(f string) bool {
		if p.taken[strings.ToLower(f)] {
			return true
		}
		_, err := os.Lstat(f)
		return !errors.Is(err, fs.ErrNotExist)
	}
	if taken(file) {
		base := strings.TrimSuffix(file, ".vhdx") + "-" + strconv.FormatInt(time.Now().Unix(), 10)
		file = base + ".vhdx"
		for i := 2; taken(file); i++ {
			if i > 100 {
				return "", fmt.Errorf("%s: no free file name in %s", key, dir.Path())
			}
			file = base + "-" + strconv.Itoa(i) + ".vhdx"
		}
	}
	p.taken[strings.ToLower(file)] = true
	return file, nil
}

// folder pins (and creates) the folders names below the VM's folder, or
// returns nil when one of them cannot be used.
func (p *diskPlacer) folder(names []string) *fsutil.Pinned {
	cur := p.vf
	for i, n := range names {
		k := strings.ToLower(strings.Join(names[:i+1], `\`))
		sub, seen := p.subs[k]
		if !seen {
			sub = p.open(cur, n)
			p.subs[k] = sub
		}
		if sub == nil {
			return nil
		}
		cur = sub
	}
	return cur
}

func (p *diskPlacer) open(parent *fsutil.Pinned, name string) *fsutil.Pinned {
	sub, created, err := parent.Sub(name, true, p.private)
	if err != nil {
		p.notes = append(p.notes, fmt.Sprintf("folder %s cannot be used (%v): its disks are in %s", filepath.Join(parent.Path(), name), err, p.vf.Path()))
		return nil
	}
	if !created && p.private && sub.OthersMayChange() {
		// As for the VM's folder: a disk is never put where others may
		// rename or replace it.
		_ = sub.Close()
		p.notes = append(p.notes, fmt.Sprintf("other users may change %s: its disks are in %s", sub.Path(), p.vf.Path()))
		return nil
	}
	p.hold(sub)
	if created {
		p.made = append(p.made, sub.Path())
	}
	return sub
}

// guidRE is a VM Id as Hyper-V prints it.
var guidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// createdVMID is the Id of the VM the create script made ("NEWID:" line),
// "" when it made none.
func createdVMID(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "NEWID:"); ok && guidRE.MatchString(id) {
			return id
		}
	}
	return ""
}

// nameFree refuses a name that a VM on the host already has.
func nameFree(ctx context.Context, name string) error {
	n, err := vmsNamed(ctx, name)
	if err != nil {
		return fmt.Errorf("check the VM name: %w", err)
	}
	if n > 0 {
		return fmt.Errorf("a VM named %q already exists on this host: choose another name for the restored VM", name)
	}
	return nil
}

// vmsNamed counts the VMs on the host whose name is exactly name.
func vmsNamed(ctx context.Context, name string) (int, error) {
	out, err := ps(ctx, `@(Get-VM | Where-Object Name -eq `+psq(name)+`).Count`)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}
