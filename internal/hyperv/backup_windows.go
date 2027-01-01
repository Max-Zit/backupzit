package hyperv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/repo"
)

// BackupOptions select the VMs to back up.
type BackupOptions struct {
	// VMIDs lists VMs by their BackupZit number (VMIDFor); nil means all.
	VMIDs   []int
	Exclude []int
	// Cluster: this host is a node of a failover cluster and the job is the
	// cluster's. "All" means its clustered VMs, and selected VMs owned by
	// another node are left to that node (ErrNoneHere when none is here).
	Cluster  bool
	Hostname string
	Version  string
	Tags     []string
	// RequireAppConsistent: no crash-consistent fallback (see ErrNotAppConsistent).
	RequireAppConsistent bool
	// ExcludeDisks are disk files left out (see DiskExcluded).
	ExcludeDisks []string
	// CrashConsistentOK lists VMs (names or patterns, see
	// CrashConsistentExpected) whose crash-consistent checkpoint is expected:
	// no warning for them, the guest still reports it as crash-consistent.
	CrashConsistentOK []string
	Progress          func(done, total uint64)
	Log               func(msg string, args ...any)
	// VMStarted and VMFinished (optional) tell which VM the backup works
	// on and the result of each, for the run's progress (0.57).
	VMStarted  func(name string, total int)
	VMFinished func(name string, failed bool)
}

// Backup checkpoints the selected VMs and stores their disks and settings
// in one snapshot. VMs that fail are listed in the snapshot's errors.
func Backup(ctx context.Context, r *repo.Repository, opts BackupOptions) (*repo.Snapshot, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	vms, err := listVMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list VMs: %w", err)
	}
	if opts.Hostname == "" {
		opts.Hostname, _ = os.Hostname()
	}
	var stats repo.SnapshotStats
	addErr := func(item string, err error) { stats.Errors = append(stats.Errors, fmt.Sprintf("%s: %v", item, err)) }
	byID := map[int]vmInfo{}
	for _, vm := range vms {
		byID[VMIDFor(vm.ID)] = vm
	}
	here := make([]hostVM, 0, len(vms))
	for _, vm := range vms {
		here = append(here, hostVM{ID: VMIDFor(vm.ID), Clustered: vm.Clustered})
	}
	ids, missing := pick(here, opts.VMIDs, opts.Exclude, opts.Cluster)
	for _, id := range missing {
		stats.Missing = append(stats.Missing, repo.MissingGuest(id))
		addErr(fmt.Sprintf("VM %d", id), errors.New("does not exist on this host (any more)"))
	}
	var sel []vmInfo
	for _, id := range ids {
		sel = append(sel, byID[id])
	}
	if len(sel) == 0 && len(stats.Errors) == 0 {
		if opts.Cluster {
			return nil, ErrNoneHere
		}
		return nil, errors.New("no virtual machines on this Hyper-V host")
	}
	prev, skipped, err := diskimg.PreviousDisks(ctx, r, "hyperv")
	if err != nil {
		return nil, fmt.Errorf("read earlier backups: %w", err)
	}
	for _, s := range skipped {
		opts.Log("unreadable snapshot file skipped", "file", s)
	}
	var total, done uint64
	for _, vm := range sel {
		total += vm.DiskSize
	}
	progress := func(n uint64) {
		done += n
		if opts.Progress != nil {
			opts.Progress(done, max(total, done))
		}
	}
	start := time.Now()
	before := r.Stats()
	sn := &repo.Snapshot{Time: start.UTC(), Hostname: opts.Hostname, Tags: append([]string{"hyperv"}, opts.Tags...), ProgramVersion: opts.Version}
	notApp := 0
	for i, vm := range sel {
		if r.UploadErr() != nil {
			// A pack upload failed (a full storage): nothing more can be
			// saved, and the next VM would only fail with that error after
			// its checkpoint and reads (#86). The error stays with the VM
			// that met it.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			for _, rest := range sel[i:] {
				addErr(rest.Name, repo.ErrNotStarted)
				stats.Failed = append(stats.Failed, rest.Name)
			}
			break
		}
		opts.Log("backing up VM", "name", vm.Name, "id", vm.ID)
		if opts.VMStarted != nil {
			opts.VMStarted(vm.Name, len(sel))
		}
		stored := r.Stats().StoredBytes
		g, warns, err := backupVM(ctx, r, vm, sn, prev, progress, opts.RequireAppConsistent, CrashConsistentExpected(vm.Name, opts.CrashConsistentOK), opts.ExcludeDisks, opts.Log)
		for _, w := range warns {
			addErr(vm.Name, errors.New(w))
		}
		if err != nil {
			if ctx.Err() != nil {
				for _, w := range warns { // the run ends without them: keep them in the agent log
					opts.Log("warning of the cancelled backup", "vm", vm.Name, "warning", w)
				}
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrNotAppConsistent) {
				notApp++
			}
			addErr(vm.Name, err)
			stats.Failed = append(stats.Failed, vm.Name)
			if opts.VMFinished != nil {
				opts.VMFinished(vm.Name, true)
			}
			continue
		}
		g.New = new(r.Stats().StoredBytes - stored)
		sn.Guests = append(sn.Guests, *g)
		sn.Paths = append(sn.Paths, "hyperv/"+vm.ID)
		stats.Files++
		if opts.VMFinished != nil {
			opts.VMFinished(vm.Name, false)
		}
	}
	if len(sn.Guests) == 0 {
		err := fmt.Errorf("no VM could be backed up: %s", strings.Join(stats.Errors, "; "))
		if notApp > 0 {
			err = notAppErr{err.Error()}
		}
		return nil, err
	}
	for _, img := range sn.Images {
		stats.Bytes += img.Partitions[0].StoredBytes
	}
	stats.BytesRead = done
	treeID, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		return nil, err
	}
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	after := r.Stats()
	stats.BytesAdded = after.RawBytes - before.RawBytes
	stats.BytesStored = after.StoredBytes - before.StoredBytes
	stats.Duration = time.Since(start)
	sn.Tree, sn.Stats = treeID, stats
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		return nil, fmt.Errorf("save snapshot: %w", err)
	}
	if notApp > 0 {
		return sn, fmt.Errorf("%w for %d of %d VMs; they were not backed up", ErrNotAppConsistent, notApp, len(sel))
	}
	return sn, nil
}

type checkpointInfo struct {
	Type string `json:"type"`
	// State is "Off" for production checkpoints (no saved memory) of a
	// running VM; Hyper-V labels both kinds "Standard".
	State string   `json:"state"`
	Disks []vmDisk `json:"disks"`
}

// ambiguousCheckpoint starts the error of recoveryScript when more than one
// new recovery checkpoint appeared (MED 13a).
const ambiguousCheckpoint = "recovery checkpoint ambiguous"

// lateMark is in the ledger name of a checkpoint that may still appear.
const lateMark = "-late"

// checkpointNotFound is the error of recoveryScript when Hyper-V finished the
// job but the checkpoint did not appear.
const checkpointNotFound = "recovery checkpoint not found"

// recoveryScript creates a recovery checkpoint (the checkpoint type backup
// applications use; it switches on Resilient Change Tracking of the disks)
// with the given consistency level (1 application, 2 crash), names it and
// prints its disks as JSON.
const recoveryScript = `$ns = 'root\virtualization\v2'
$vm = Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter ("Name='" + $id + "'")
$svc = Get-CimInstance -Namespace $ns -ClassName Msvm_VirtualSystemSnapshotService
$cls = Get-CimClass -Namespace $ns -ClassName Msvm_VirtualSystemSnapshotSettingData
$sd = New-CimInstance -CimClass $cls -ClientOnly -Property @{ConsistencyLevel = [byte]$level; IgnoreNonSnapshottableDisks = $true}
$ser = [Microsoft.Management.Infrastructure.Serialization.CimSerializer]::Create()
$text = [System.Text.Encoding]::Unicode.GetString($ser.Serialize($sd, [Microsoft.Management.Infrastructure.Serialization.InstanceSerializationOptions]::None))
$v = Get-VM -Id $id
$before = @(Get-VMSnapshot -VM $v | Select-Object -ExpandProperty Id)
$r = Invoke-CimMethod -InputObject $svc -MethodName CreateSnapshot -Arguments @{AffectedSystem = $vm; SnapshotSettings = $text; SnapshotType = [uint16]32768}
if ($r.ReturnValue -eq 4096) {
    $job = Get-CimInstance -InputObject $r.Job
    while ($job.JobState -lt 7) { Start-Sleep -Milliseconds 500; $job = Get-CimInstance -InputObject $r.Job }
    if ($job.JobState -ne 7) { throw ("recovery checkpoint: " + $job.ErrorDescription) }
} elseif ($r.ReturnValue -ne 0) { throw ("recovery checkpoint: error " + $r.ReturnValue) }
# The new checkpoint appears in the list shortly after the job (of a VM
# that is off it took several seconds in the lab). Only a recovery
# checkpoint that was not there before counts, and only if there is
# exactly one: another backup program, a scheduled or a user's checkpoint
# made at the same time must be neither renamed nor backed up (MED 13a).
$new = @()
for ($i = 0; $i -lt 120 -and $new.Count -eq 0; $i++) {
    $new = @(Get-VMSnapshot -VM $v | Where-Object { $before -notcontains $_.Id -and "$($_.SnapshotType)" -eq 'Recovery' })
    if ($new.Count -eq 0) { Start-Sleep -Milliseconds 500 }
}
if ($new.Count -eq 0) { throw "` + checkpointNotFound + `" }
if ($new.Count -gt 1) { throw ("` + ambiguousCheckpoint + `: " + $new.Count) }
$s = $new[0]
try { Rename-VMSnapshot -VMSnapshot $s -NewName $name } catch { Remove-VMSnapshot -VMSnapshot $s; throw }
[pscustomobject]@{ type = "Recovery"; state = "$($s.State)"; disks = @(Get-VMHardDiskDrive -VMSnapshot $s | ForEach-Object { [pscustomobject]@{ type = "$($_.ControllerType)"; num = $_.ControllerNumber; loc = $_.ControllerLocation; path = $_.Path } }) } | ConvertTo-Json -Depth 4 -Compress`

// checkpointGrace bounds how long a cancelled backup still waits for a
// checkpoint being created (and named), see takeCheckpoint. It is shorter
// than the console's wait for a cancelled run to stop. Without a cancel
// creating has no time limit, as before: a slow application-consistent
// checkpoint must not be cut off and left behind.
var checkpointGrace = 5 * time.Minute

// takeCheckpoint creates the backup's checkpoint: a recovery checkpoint
// (application-consistent, else crash-consistent) where Hyper-V supports
// them, otherwise a production checkpoint. rct reports whether the disks
// track changes. With requireApp only application-consistent checkpoints
// count: anything else is removed and ErrNotAppConsistent returned.
//
// Cancelling the backup does not interrupt a checkpoint being created:
// Hyper-V finishes the job anyway, and a checkpoint not yet renamed to its
// backupzit_ name would be removed by nothing (CleanupCheckpoints only knows
// that prefix), leaving the VM on growing differencing disks for good. So
// creating runs to the end, and a checkpoint finished after the cancel is
// removed right away.
func takeCheckpoint(ctx context.Context, vm vmInfo, name string, requireApp, crashOK bool) (ci checkpointInfo, consistency string, rct bool, warns []string, err error) {
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(checkpointGrace, cancel) })
	defer stop()
	// The checkpoints that are there now belong to others: the clean-up of one
	// that Hyper-V finishes late never touches them.
	known := checkpointIDs(run, vm)
	ci, consistency, rct, warns, err = createCheckpoint(ctx, run, vm, name, known, requireApp, crashOK)
	if err != nil && ctx.Err() != nil && run.Err() != nil {
		// The grace ran out while PowerShell created it: Hyper-V may still
		// add the checkpoint under its default name. The ledger item says
		// so; the agent's janitor removes it (S-2).
		it := checkpointItem(vm, name)
		it.Pending, it.Ended, it.Known = true, time.Now().UTC(), known
		leftover.Add(ctx, it)
		warns = append(warns, fmt.Sprintf("the backup was cancelled while Hyper-V created a checkpoint, which did not finish within %s; the agent removes it when it appears (the dashboard lists it until then)", checkpointGrace))
		return ci, consistency, rct, warns, err
	}
	if err != nil || ctx.Err() != nil {
		// Created after all (a cancel during the creation) or half made:
		// removed with its own time, the grace may be spent.
		rm, rmCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer rmCancel()
		if rerr := removeCheckpointVerified(rm, vm, name, nil); rerr != nil && !errors.Is(rerr, errMoved) {
			warns = append(warns, "remove checkpoint "+name+": "+rerr.Error()+"; the agent tries again and the dashboard lists it until it is gone")
		} else if errors.Is(rerr, errMoved) {
			leftover.Done(checkpointItem(vm, name))
		}
		if err == nil {
			err = ctx.Err()
		}
		return checkpointInfo{}, "", false, warns, err
	}
	return ci, consistency, rct, warns, nil
}

// checkpointIDs are the IDs of a VM's checkpoints (nil when they cannot be
// listed; the clean-up then goes by the time alone).
var checkpointIDs = func(ctx context.Context, vm vmInfo) []string {
	out, err := ps(ctx, `Get-VMSnapshot -VM (Get-VM -Id `+psq(vm.ID)+` -ErrorAction Stop) | ForEach-Object { "$($_.Id)" }`)
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

// createCheckpoint does the work of takeCheckpoint. PowerShell runs under
// run; ctx only stops it from starting another attempt.
func createCheckpoint(ctx, run context.Context, vm vmInfo, name string, known []string, requireApp, crashOK bool) (ci checkpointInfo, consistency string, rct bool, warns []string, err error) {
	vars := `$id = ` + psq(vm.ID) + `; $name = ` + psq(name) + `; `
	levels := []string{"1", "2"}
	if requireApp {
		levels = levels[:1]
	}
	// A VM that is off has nothing to quiesce: a crash-consistent recovery
	// checkpoint only, no production checkpoint, no warnings (the caller
	// reads the disks directly when this fails).
	off := vm.State == "Off"
	if off {
		levels = []string{"2"}
	}
	var appErr error
	for _, level := range levels {
		if err := ctx.Err(); err != nil {
			return ci, "", false, warns, err
		}
		began := time.Now().UTC()
		out, err := ps(run, vars+`$level = `+level+"\n"+recoveryScript)
		if err != nil && strings.Contains(err.Error(), checkpointNotFound) {
			// Hyper-V finished the job without listing the checkpoint yet: it
			// may still appear under its default name, also when the next
			// attempt makes another one. An item of its own in the ledger says
			// so; the agent's janitor removes it (S-2).
			it := checkpointItem(vm, name+lateMark+level)
			it.Detail, it.Pending, it.Created, it.Ended, it.Known = "", true, began, time.Now().UTC(), known
			leftover.Add(ctx, it)
		}
		if err == nil && json.Unmarshal(out, &ci) == nil && len(ci.Disks) > 0 {
			if off {
				return ci, "VM was off, disks read from a recovery checkpoint", true, warns, nil
			}
			if level == "1" {
				return ci, "recovery checkpoint, application-consistent (VSS or file system freeze inside the guest)", true, warns, nil
			}
			if crashOK {
				return ci, "recovery checkpoint, crash-consistent (no backup integration in the guest; expected for this VM)", true, warns, nil
			}
			return ci, "recovery checkpoint, crash-consistent (no backup integration in the guest)", true, warns, nil
		}
		if err == nil {
			err = errors.New("no disks in the recovery checkpoint")
		}
		if strings.Contains(err.Error(), ambiguousCheckpoint) {
			// Not BackupZit's to choose: no other attempt, no production
			// checkpoint, and none of them is renamed or removed (MED 13a).
			return ci, "", false, warns, fmt.Errorf("another recovery checkpoint appeared on VM %s while BackupZit created its own (another backup program or a scheduled checkpoint at the same time?); BackupZit cannot tell which one is its own, so it backs up and removes none of them. Its own has Hyper-V's default name: check Get-VMSnapshot -VMName '%s' -SnapshotType Recovery and remove it when the other program is done, then run the backup again", vm.Name, vm.Name)
		}
		if off {
			return ci, "", false, warns, fmt.Errorf("recovery checkpoint of the VM that is off: %w", err)
		}
		switch {
		case level == "1" && requireApp:
			appErr = err
		case level == "1" && crashOK:
			// Listed in the job as a VM that cannot do better: no warning.
		case level == "1":
			warns = append(warns, "application-consistent checkpoint failed ("+lastLine(err.Error())+"), took a crash-consistent one")
		default:
			warns = append(warns[:0], "recovery checkpoints are not available ("+lastLine(err.Error())+"); every backup reads the whole disks")
		}
	}
	// Older hosts: a production checkpoint without change tracking.
	if err := ctx.Err(); err != nil {
		return ci, "", false, warns, err
	}
	sel := `$vm = Get-VM -Id ` + psq(vm.ID) + `; `
	out, err := ps(run, sel+`Checkpoint-VM -VM $vm -SnapshotName `+psq(name)+`; $s = Get-VMSnapshot -VM $vm -Name `+psq(name)+
		`; [pscustomobject]@{ type="$($s.SnapshotType)"; state="$($s.State)"; disks=@(Get-VMHardDiskDrive -VMSnapshot $s | ForEach-Object { [pscustomobject]@{ type="$($_.ControllerType)"; num=$_.ControllerNumber; loc=$_.ControllerLocation; path=$_.Path } }) } | ConvertTo-Json -Depth 4 -Compress`)
	if err != nil {
		if requireApp {
			return ci, "", false, warns, fmt.Errorf("%w (%s)", ErrNotAppConsistent, lastLine(err.Error()))
		}
		return ci, "", false, warns, fmt.Errorf("create checkpoint: %w", err)
	}
	if err := json.Unmarshal(out, &ci); err != nil || len(ci.Disks) == 0 {
		return ci, "", false, warns, fmt.Errorf("read checkpoint disks: %v", err)
	}
	consistency = "standard checkpoint, crash-consistent (no backup integration in the guest)"
	if strings.EqualFold(ci.Type, "Production") || strings.EqualFold(ci.State, "Off") {
		consistency = "production checkpoint (VSS or file system freeze inside the guest)"
	} else if requireApp {
		// Hyper-V fell back to a standard checkpoint: not what the job wants.
		_, _ = ps(run, sel+`Get-VMSnapshot -VM $vm -Name `+psq(name)+` | Remove-VMSnapshot`)
		why := "only a crash-consistent checkpoint was possible"
		if appErr != nil {
			why = lastLine(appErr.Error())
		}
		return ci, "", false, warns, fmt.Errorf("%w (%s); check the Backup (volume shadow copy) integration service and VSS inside the guest", ErrNotAppConsistent, why)
	}
	return ci, consistency, false, warns, nil
}

// checkpointName returns a new name for a backup's checkpoint. A prefixed
// checkpoint may still belong to another process or to a backup reading
// after live migration: only the backup's own name is ever removed.
func checkpointName() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("name checkpoint: %w", err)
	}
	return snapPrefix + hex.EncodeToString(nonce[:]), nil
}

// removeBackupCheckpoint removes the backup's checkpoint after the disks
// were read; what goes wrong is added to warns.
func removeBackupCheckpoint(vm vmInfo, name string, warns *[]string) {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	err := removeCheckpointVerified(c, vm, name, leftover.RunWaits)
	switch {
	case errors.Is(err, errMoved):
		leftover.Done(checkpointItem(vm, name)) // the node that runs it now removes it
		// Live-migrated to another node during the backup: that node's
		// agent removes the checkpoint once this marker says the backup
		// has finished reading (CleanupCheckpoints).
		if m := doneMarker(vm, name); m == "" || os.WriteFile(m, nil, 0o600) != nil {
			*warns = append(*warns, "the VM moved to another node during the backup; remove its checkpoint "+name+" there (Hyper-V Manager → Checkpoints)")
		} else {
			*warns = append(*warns, "the VM moved to another node during the backup; the agent there removes its checkpoint "+name)
		}
	case err != nil:
		*warns = append(*warns, "remove checkpoint "+name+": "+err.Error()+"; the agent tries again and the dashboard lists it until it is gone")
	}
}

// allDisksIn reports whether checkpoint ci holds every disk of the VM that
// the job does not exclude.
func allDisksIn(ci checkpointInfo, disks []vmDisk, excluded map[string]string) bool {
	in := map[string]bool{}
	for _, d := range ci.Disks {
		in[d.key()] = true
	}
	for _, d := range disks {
		if _, ok := excluded[d.key()]; !ok && !in[d.key()] {
			return false
		}
	}
	return true
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(l[len(l)-1])
}

func backupVM(ctx context.Context, r *repo.Repository, vm vmInfo, sn *repo.Snapshot, prev map[string]diskimg.Previous, progress func(uint64), requireApp, crashOK bool, excludeDisks []string, log func(string, ...any)) (_ *repo.Guest, warns []string, _ error) {
	if len(vm.Disks) == 0 {
		return nil, nil, errNoDisks
	}
	// Disks the job leaves out, by controller location (a checkpoint reports
	// the same locations with other file names).
	excluded := map[string]string{}
	for _, d := range vm.Disks {
		if DiskExcluded(excludeDisks, d.Path) {
			excluded[d.key()] = d.Path
		}
	}
	if len(excluded) == len(vm.Disks) {
		return nil, nil, errors.New("every disk of the VM is excluded by the job (Exclude disks); the VM was not backed up")
	}
	unlock, err := lockVM(ctx, vm.ID, true)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	// The VM's configuration file, read before BackupZit creates its
	// checkpoint (see readVMConfig): it is what brings a deleted VM back by
	// Import-VM, which keeps its vTPM (#100).
	var vmcx []byte
	if vm.Generation == 2 && vm.TPM {
		if data, err := readVMConfig(ctx, vm); err != nil {
			warns = append(warns, "the VM's configuration file was not saved ("+lastLine(err.Error())+"); a VM restored after it was deleted gets a new vTPM")
		} else {
			vmcx = data
		}
	}
	cfg, _ := json.Marshal(vm)
	g := &repo.Guest{Platform: "hyperv", Type: "vm", VMID: VMIDFor(vm.ID), ID: vm.ID, Name: vm.Name, Running: vm.State != "Off", Config: string(cfg)}
	disks := vm.Disks
	rct := false
	off := vm.State == "Off"
	if off {
		g.Consistency = "VM was off, disks read directly"
		// Resilient change tracking lives in the VHDX (its .rct file) and is
		// queried on the attached disk, with or without a checkpoint: a VM
		// that is off for a long time is read incrementally too, instead of
		// in full on every run (#56). planDiskRead falls back to the whole
		// disk when tracking is off or the earlier change ID is not known.
		rct = true
	}
	// A VM that is off gets a recovery checkpoint too (0.58): without one the
	// disks' change tracking ID never advances while it stays off, so every
	// backup read again everything changed since the VM last ran. The
	// checkpoint also keeps the read consistent if the VM is started
	// meanwhile. A Replica VM is never checkpointed (it would disturb the
	// replication applying changes to it); where Hyper-V cannot take one or
	// it leaves a disk out, the disks are read directly as before.
	var ci checkpointInfo
	var consistency string
	var withRCT bool
	cpUsed := "" // the backup's checkpoint the disks are read from (its vTPM state too, R1-7)
	cleanup := func() {}
	switch {
	case off && replica(vm):
		// Read directly, as before 0.58.
	case off:
		name, err := checkpointName()
		if err != nil {
			return nil, nil, err
		}
		leftover.Add(ctx, checkpointItem(vm, name))
		c, _, rctOK, w, err := takeCheckpoint(ctx, vm, name, false, true)
		warns = append(warns, w...)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, warns, err
		case err != nil:
			if log != nil {
				log("hyperv: no recovery checkpoint of the VM that is off; its disks are read directly", "vm", vm.Name, "error", lastLine(err.Error()))
			}
		case !allDisksIn(c, vm.Disks, excluded):
			removeBackupCheckpoint(vm, name, &warns)
			if log != nil {
				log("hyperv: the recovery checkpoint of the VM that is off leaves a disk out; its disks are read directly", "vm", vm.Name)
			}
		default:
			defer removeBackupCheckpoint(vm, name, &warns)
			disks, g.Consistency, rct = c.Disks, "VM was off, disks read from a recovery checkpoint", rctOK
			cpUsed = name
		}
	default:
		// A prefixed checkpoint may still belong to another process or to a
		// backup reading after live migration. Only remove our own checkpoint.
		name, err := checkpointName()
		if err != nil {
			return nil, nil, err
		}
		// Recorded before it exists: a crash during the creation leaves a
		// record the janitor finds it by (S-1).
		leftover.Add(ctx, checkpointItem(vm, name))
		var w []string
		ci, consistency, withRCT, w, err = takeCheckpoint(ctx, vm, name, requireApp, crashOK)
		warns = append(warns, w...)
		if err != nil {
			if vmGone(ctx, vm.ID, err) {
				return nil, nil, errors.New("the VM moved to another node before its checkpoint (live migration); it was not backed up in this run - the node that runs it now backs it up in its next run")
			}
			return nil, warns, err
		}
		cleanup = func() { removeBackupCheckpoint(vm, name, &warns) }
		cpUsed = name
	}
	defer func() { cleanup() }()
	if !off {
		disks, g.Consistency, rct = ci.Disks, consistency, withRCT
		// The checkpoint leaves out disks Hyper-V cannot checkpoint (pass-
		// through disks, shared VHD Sets): say so, and record them like
		// excluded disks, so that an in-place restore keeps them attached
		// instead of detaching them (M-17).
		inCheckpoint := map[string]bool{}
		for _, d := range ci.Disks {
			inCheckpoint[d.key()] = true
		}
		for _, d := range vm.Disks {
			if _, ok := excluded[d.key()]; ok || inCheckpoint[d.key()] {
				continue
			}
			excluded[d.key()] = d.Path
			warns = append(warns, fmt.Sprintf("disk %s (%s) cannot be part of a checkpoint (a pass-through disk or a shared VHD Set) and is not in the backup; an in-place restore keeps it attached", d.key(), d.Path))
		}
	}
	for _, d := range vm.Disks {
		if p, ok := excluded[d.key()]; ok {
			g.ExcludedDisks = append(g.ExcludedDisks, repo.ExcludedDisk{Key: d.key(), Path: p})
			log("disk excluded by the job", "vm", vm.Name, "disk", d.key(), "path", p)
		}
	}
	for _, d := range disks {
		if _, ok := excluded[d.key()]; ok {
			continue
		}
		gd, err := backupDisk(ctx, r, vm, d, rct, prev, sn, progress, log)
		if err != nil {
			return nil, warns, fmt.Errorf("%s: %w", d.key(), err)
		}
		g.Disks = append(g.Disks, gd)
	}
	if vm.Generation == 2 && vm.TPM {
		if err := saveTPM(ctx, r, &vm, vmcx, cpUsed); err != nil {
			warns = append(warns, "vTPM state not saved ("+lastLine(err.Error())+"); a restored VM gets a new, empty vTPM")
		} else if len(vmcx) == 0 {
			warns = append(warns, "the VM's configuration file was not saved; a VM restored after it was deleted gets a new vTPM")
		} else {
			cfg, _ := json.Marshal(vm)
			g.Config = string(cfg)
		}
	}
	return g, warns, nil
}

// backupDisk stores one disk; with change tracking only what changed since
// the previous backup is read.
func backupDisk(ctx context.Context, r *repo.Repository, vm vmInfo, d vmDisk, rct bool, prev map[string]diskimg.Previous, sn *repo.Snapshot, progress func(uint64), log func(string, ...any)) (repo.GuestDisk, error) {
	ad, err := attachVHD(d.Path, true)
	if err != nil {
		return repo.GuestDisk{}, err
	}
	defer ad.close()
	var previous *diskimg.Previous
	if pd, ok := prev[diskimg.PreviousKey(vm.ID, d.key())]; ok {
		previous = &pd
	}
	plan := planDiskRead(ad.size, rct, previous, ad)
	plan.log(log, vm.ID, d.key(), ad.size)
	f, err := os.Open(ad.path)
	if err != nil {
		return repo.GuestDisk{}, err
	}
	defer f.Close()
	src := "checkpoint"
	if vm.State == "Off" {
		src = "offline"
	}
	var bytesRead uint64
	img, err := diskimg.StoreAreas(ctx, r, f, ad.size, plan.areas, plan.base, len(sn.Images), fmt.Sprintf("hyperv %s %s %s (%s)", vm.Name, d.key(), d.Path, plan.method), src, func(n uint64) {
		bytesRead += n
		if progress != nil {
			progress(n)
		}
	})
	if err != nil {
		return repo.GuestDisk{}, err
	}
	if log != nil {
		log("hyperv disk read complete", "vm_id", vm.ID, "disk", d.key(), "mode", plan.mode(), "reason", plan.reason, "disk_bytes", ad.size, "bytes_read", bytesRead)
	}
	sn.Images = append(sn.Images, img)
	return repo.GuestDisk{Key: d.key(), Volume: d.Path, Storage: dirOf(d.Path), Format: formatOf(d.Path),
		Size: img.Size, Image: len(sn.Images) - 1, ChangeID: plan.changeID}, nil
}

func dirOf(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i > 0 {
		return p[:i]
	}
	return ""
}

func formatOf(p string) string {
	p = strings.ToLower(p)
	switch {
	case strings.HasSuffix(p, ".vhd"):
		return "vhd"
	case strings.HasSuffix(p, ".avhdx"):
		return "avhdx"
	}
	return "vhdx"
}

// replica reports whether vm is the copy that Hyper-V Replica keeps of a
// VM on another host.
func replica(vm vmInfo) bool {
	return strings.EqualFold(vm.Replication, "Replica") || strings.EqualFold(vm.Replication, "ExtendedReplica")
}
