package hyperv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
)

func checkpointItem(vm vmInfo, name string) leftover.Item {
	return leftover.Item{Platform: leftover.HyperV, Kind: leftover.KindCheckpoint, VM: vm.ID, VMName: vm.Name, Name: name, Detail: doneMarker(vm, name)}
}

// errMoved: the VM is no longer on this host (live migration).
var errMoved = errors.New("the VM moved to another node")

// checkpointExists tells whether the VM has a checkpoint of that name. "moved"
// and "none" end the record of a checkpoint, so both need a clear answer of
// Hyper-V: while its service does not run (the agent can start before it) or a
// query fails, the script ends with an error.
func checkpointExists(ctx context.Context, id, name string) (bool, error) {
	out, err := ps(ctx, `$vm = Get-VM -Id `+psq(id)+` -ErrorAction SilentlyContinue; if (-not $vm) { $null = Get-VMHost -ErrorAction Stop; if (@(Get-VM -ErrorAction Stop | Where-Object { $_.Id.Guid -eq `+psq(id)+` })) { throw 'Hyper-V did not show the VM' }; 'moved' } else { @(Get-VMSnapshot -VM $vm -ErrorAction Stop | Where-Object { $_.Name -eq `+psq(name)+` }).Count }`)
	if err != nil {
		return false, err
	}
	switch s := strings.TrimSpace(string(out)); s {
	case "moved":
		return false, errMoved
	case "0":
		return false, nil
	default:
		n, err := strconv.Atoi(s)
		if err != nil {
			return false, fmt.Errorf("unexpected answer %q", s)
		}
		return n > 0, nil
	}
}

// removeCheckpointVerified removes the checkpoint called name and checks
// that it is gone, up to len(waits)+1 times; the ledger item goes with it
// or records the failure (S-1). errMoved is returned unchanged.
func removeCheckpointVerified(ctx context.Context, vm vmInfo, name string, waits []time.Duration) error {
	it := checkpointItem(vm, name)
	err := leftover.Retry(ctx, waits, func(ctx context.Context) error {
		ok, err := checkpointExists(ctx, vm.ID, name)
		if err != nil || !ok {
			return err
		}
		_, err = ps(ctx, `Get-VMSnapshot -VM (Get-VM -Id `+psq(vm.ID)+`) -Name `+psq(name)+` -ErrorAction Stop | Remove-VMSnapshot -ErrorAction Stop`)
		if err != nil {
			return errors.New(lastLine(err.Error()))
		}
		return nil
	}, func(ctx context.Context) (bool, error) {
		ok, err := checkpointExists(ctx, vm.ID, name)
		if errors.Is(err, errMoved) {
			return false, err
		}
		return !ok && err == nil, err
	})
	if errors.Is(err, errMoved) {
		return errMoved
	}
	if err != nil {
		leftover.Failed(it, err)
		return err
	}
	leftover.Done(it)
	return nil
}

// pendingAge: a checkpoint whose creation was cancelled is looked for under
// its default name for this long; then the record goes.
const pendingAge = time.Hour

// pendingWindow is the time in which a checkpoint made for a pending item was
// created: from the start of the attempt until some time after its end (the
// cancel, or the end of the job), however long the creation took.
func pendingWindow(it leftover.Item) (from, until time.Time) {
	end := pendingEnd(it)
	if strings.Contains(it.Name, lateMark) {
		// The backup went on with another checkpoint: one that appears much
		// later belongs to another backup program.
		return it.Created.Truncate(time.Second), end.Add(5 * time.Minute)
	}
	return it.Created.Truncate(time.Second), end.Add(checkpointGrace + 15*time.Minute)
}

// pendingEnd is when the attempt ended (items of agents before 0.87 only know
// its start).
func pendingEnd(it leftover.Item) time.Time {
	if it.Ended.After(it.Created) {
		return it.Ended
	}
	return it.Created
}

// removeDefaultNamed removes the checkpoint Hyper-V made under its default
// name ("VM - (date time)") for a creation that was cancelled before the
// checkpoint got its BackupZit name: a recovery checkpoint (only backup
// software makes those) created in the time of that creation, and only
// when there is exactly one. It reports whether one was removed.
func removeDefaultNamed(ctx context.Context, it leftover.Item) (bool, error) {
	from, until := pendingWindow(it)
	var known []string
	for _, id := range it.Known {
		if guidRe.MatchString(id) {
			known = append(known, psq(strings.ToLower(id)))
		}
	}
	sel := `$vm = Get-VM -Id ` + psq(it.VM) + ` -ErrorAction Stop; $from = [DateTimeOffset]::FromUnixTimeSeconds(` + strconv.FormatInt(from.Unix(), 10) + `).LocalDateTime; $to = [DateTimeOffset]::FromUnixTimeSeconds(` + strconv.FormatInt(until.Unix(), 10) + `).LocalDateTime
$known = @(` + strings.Join(known, ",") + `)
$c = @(Get-VMSnapshot -VM $vm | Where-Object { "$($_.SnapshotType)" -eq 'Recovery' -and $_.Name -notlike '` + snapPrefix + `*' -and $_.CreationTime -ge $from -and $_.CreationTime -le $to -and $known -notcontains "$($_.Id)".ToLower() })
`
	out, err := ps(ctx, sel+`if ($c.Count -eq 1) { $c[0] | Remove-VMSnapshot -ErrorAction Stop; 'removed' } else { "$($c.Count)" }`)
	if err != nil {
		return false, errors.New(lastLine(err.Error()))
	}
	return strings.TrimSpace(string(out)) == "removed", nil
}

// CleanLeftovers removes the checkpoints in the agent's ledger that earlier
// backups on this host could not remove (agent crash, power loss, a
// removal that failed, a creation cancelled before the checkpoint was
// named), S-2. VMs a backup on this host uses are skipped. A VM that moved
// to another node gets its completion marker, so the agent there removes
// the checkpoint (CleanupCheckpoints). It returns what was removed; the
// errors of the others are recorded in the ledger.
func CleanLeftovers(ctx context.Context, log func(string, ...any)) (removed []string, err error) {
	if log == nil {
		log = func(string, ...any) {}
	}
	var errs []error
	for _, it := range leftover.List() {
		if it.Platform != leftover.HyperV {
			continue
		}
		if !guidRe.MatchString(it.VM) {
			leftover.Done(it)
			continue
		}
		unlock, err := lockVM(ctx, it.VM, false)
		if errors.Is(err, errVMBusy) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		vm := vmInfo{ID: it.VM, Name: it.VMName}
		done, rerr := cleanCheckpoint(ctx, vm, it)
		unlock()
		switch {
		case rerr != nil:
			errs = append(errs, fmt.Errorf("%s of VM %s: %w", it.Name, it.VMName, rerr))
		case done != "":
			removed = append(removed, it.VMName+"/"+done)
			log("removed a leftover checkpoint of an earlier backup", "vm", it.VMName, "checkpoint", done)
		}
	}
	return removed, errors.Join(errs...)
}

// cleanCheckpoint handles one ledger item; done names the checkpoint
// removed ("" when none).
func cleanCheckpoint(ctx context.Context, vm vmInfo, it leftover.Item) (done string, err error) {
	ok, err := checkpointExists(ctx, vm.ID, it.Name)
	switch {
	case errors.Is(err, errMoved):
		// No backup on this host reads it any more: the marker lets the
		// node that runs the VM now remove it.
		if it.Detail != "" {
			if werr := os.WriteFile(it.Detail, nil, 0o600); werr != nil {
				leftover.Failed(it, fmt.Errorf("the VM moved to another node and the marker for its agent could not be written: %w", werr))
				return "", werr
			}
		}
		leftover.Done(it)
		return "", nil
	case err != nil:
		leftover.Failed(it, err)
		return "", err
	case ok:
		if err := removeCheckpointVerified(ctx, vm, it.Name, nil); err != nil {
			return "", err
		}
		return it.Name, nil
	case it.Pending:
		n, err := removeDefaultNamed(ctx, it)
		if err != nil {
			leftover.Failed(it, err)
			return "", err
		}
		if n {
			leftover.Done(it)
			return "the checkpoint with the default name made for " + it.Name, nil
		}
		if time.Since(pendingEnd(it)) < pendingAge {
			return "", nil // Hyper-V may still be making it
		}
	}
	leftover.Done(it)
	return "", nil
}
