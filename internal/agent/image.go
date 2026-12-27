package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/recovery"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// inventoryInterval is how often the disk inventory is reported.
const inventoryInterval = 15 * time.Minute

// diskInventory returns the disk list as JSON, or nil if unavailable
// (non-Windows platforms, missing privileges).
func (a *Agent) diskInventory() json.RawMessage {
	disks, err := imaging.ListDisks()
	if err != nil {
		return nil
	}
	b, err := json.Marshal(disks)
	if err != nil {
		return nil
	}
	return b
}

func (a *Agent) imageBackup(ctx context.Context, run api.Run) api.RunResult {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, true)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	var lastLog time.Time
	var exclude []imaging.DiskKey
	for _, k := range run.ImageExclude {
		exclude = append(exclude, imaging.DiskKey(k))
	}
	var notes []string
	sn, err := imaging.Backup(ctx, r, imaging.BackupOptions{
		Disk:       run.ImageDisk,
		Key:        jobDiskFromAPI(run.ImageDiskKey),
		Partitions: run.ImagePartitions,
		Exclude:    exclude,
		Foreign:    foreignFilter(run),
		Notes:      func(s string) { notes = append(notes, s) },
		VSS:        a.VSS,
		Version:    a.version,
		Tags:       []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)},
		Progress: func(done, total uint64) {
			a.progress(ctx, done, total, 0)
			if time.Since(lastLog) > time.Minute {
				lastLog = time.Now()
				a.log.Info("imaging", "run", run.ID, "done", done, "total", total)
			}
		},
	})
	if err != nil {
		return failed(err)
	}
	stats, _ := json.Marshal(sn.Stats)
	details := runinfo.Image(sn)
	res := api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats, Details: details, Errors: sn.Stats.Errors}
	if len(sn.VSSVolumes) > 0 {
		notes = append([]string{"Read from VSS snapshot of " + strings.Join(sn.VSSVolumes, ", ")}, notes...)
	}
	// The disks All disks left out, and those not connected now: notes,
	// not errors (#83).
	res.Message = strings.Join(notes, ". ")
	if len(sn.Stats.Errors) > 0 {
		res.Status = api.StatusWarning
	}
	_ = lock.Unlock() // retention needs an exclusive lock
	return a.withRetention(ctx, r, run, res)
}

func (a *Agent) imageRestore(ctx context.Context, run api.Run) api.RunResult {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	sn, err := r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		return failed(err)
	}
	// The disk the backup lies on, or the recovery medium, is no target: the
	// restore would erase what it reads from. The command line and the recovery
	// program refuse it too.
	disks, err := imaging.ListDisks()
	if err != nil {
		return failed(err)
	}
	if p, bad := recovery.ProtectedDisks(disks, append([]string{run.Repository.URL}, recovery.BootMediumPaths()...))[run.TargetDisk]; bad {
		return failed(fmt.Errorf("disk %d holds %s, which this restore reads from: choose another disk", run.TargetDisk, p))
	}
	st, err := imaging.Restore(ctx, r, sn, imaging.RestoreOptions{Image: run.ImageIndex, TargetDisk: run.TargetDisk, Identity: identityFromAPI(run.TargetIdentity), KeepOffline: run.KeepOffline})
	if err != nil {
		return failed(err)
	}
	stats, _ := json.Marshal(st)
	msg := fmt.Sprintf("Wrote %d partitions to disk %d", st.Partitions, run.TargetDisk)
	if len(sn.Images) > 1 && run.ImageIndex < len(sn.Images) {
		msg = fmt.Sprintf("Wrote %d partitions of backed up disk %d to disk %d", st.Partitions, sn.Images[run.ImageIndex].Number, run.TargetDisk)
	}
	if run.KeepOffline {
		msg += " (left offline)"
	}
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats, Message: msg}
	warnBitLockerOff(&res, sn, run.ImageIndex)
	warnUnreadable(&res, sn, run.ImageIndex)
	if run.NewHardware && !run.KeepOffline {
		dirs := imaging.RecoveryDriverDirs()
		for _, d := range strings.Split(run.DriverPath, ";") {
			if d = strings.TrimSpace(d); d != "" {
				dirs = append(dirs, d)
			}
		}
		hw, err := imaging.PrepareForNewHardware(ctx, imaging.DiskRef{Number: run.TargetDisk, ID: st.Table}, dirs, func(s string) { a.log.Info("new hardware", "run", run.ID, "step", s) })
		if err != nil {
			res.Status = api.StatusWarning
			res.Errors = append(res.Errors, "preparing for new hardware failed: "+err.Error())
			return res
		}
		res.Details, _ = json.Marshal(map[string]any{"new_hardware": hw})
		res.Message += fmt.Sprintf(". Prepared for new hardware: %d disk controller drivers enabled, %d drivers added", len(hw.DriversEnabled), hw.DriversAdded)
		if hw.BootRebuilt {
			res.Message += ", boot files rebuilt"
		}
		if len(hw.Warnings) > 0 {
			res.Status = api.StatusWarning
			res.Errors = append(res.Errors, hw.Warnings...)
		}
	}
	return res
}

// warnBitLockerOff adds a warning for each partition of image idx that was
// a BitLocker volume backed up through a shadow copy: a restore started
// from the console writes every backed up partition, and those are not
// encrypted afterwards (#94). A snapshot that does not record it (older
// agents) gets none, as before.
func warnBitLockerOff(res *api.RunResult, sn *repo.Snapshot, idx int) {
	if idx < 0 || idx >= len(sn.Images) {
		return
	}
	on, _ := recovery.BitLockerOrigin(&sn.Images[idx], nil)
	for _, n := range on {
		res.Status = api.StatusWarning
		res.Errors = append(res.Errors, fmt.Sprintf(recovery.WarnBitLockerOff, n))
	}
}

// warnUnreadable adds a warning for each partition of image idx that the
// disk could not read completely when it was backed up: the restored
// partition holds zeros there (#141).
func warnUnreadable(res *api.RunResult, sn *repo.Snapshot, idx int) {
	if idx < 0 || idx >= len(sn.Images) {
		return
	}
	for _, w := range recovery.UnreadableWarnings(&sn.Images[idx], nil) {
		res.Status = api.StatusWarning
		res.Errors = append(res.Errors, w)
	}
}

func (a *Agent) imageFileRestore(ctx context.Context, run api.Run) api.RunResult {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	sn, err := r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		return failed(err)
	}
	p, v, err := imaging.OpenSnapshotVolume(ctx, r, sn, run.ImagePartition)
	if err != nil {
		return failed(err)
	}
	dest, err := imaging.DestFunc(p, run.RestoreTarget)
	if err != nil {
		return failed(err)
	}
	// Stops at once when a target file system is too small (#163).
	note, err := v.CheckSpace(ctx, run.Includes, dest)
	if note != "" {
		a.log.Info(note, "run", run.ID)
	}
	if err != nil {
		return failed(err)
	}
	st, err := v.ExtractBelow(ctx, run.Includes, run.RestoreTarget, dest, nil)
	if err != nil {
		return failed(err)
	}
	stats, _ := json.Marshal(st)
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats, Errors: st.Errors,
		Message: fmt.Sprintf("Restored %s and %s from the image", count(int(st.Files), "file", "files"), count(int(st.Dirs), "folder", "folders"))} // #nosec G115 -- counts and sizes for display, not negative
	if p.UnreadableBytes > 0 {
		// Files in the places the disk could not read hold zeros (#141).
		res.Errors = append(res.Errors, fmt.Sprintf(recovery.WarnUnreadable, p.Number, recovery.UnreadableKiB(p)))
	}
	if len(res.Errors) > 0 {
		res.Status = api.StatusWarning
	}
	return res
}

// jobDiskFromAPI converts the disk of a one-disk image job (#113).
func jobDiskFromAPI(k *api.JobDisk) *imaging.JobDisk {
	if k == nil {
		return nil
	}
	out := &imaging.JobDisk{Model: k.Model, Serial: k.Serial, Size: k.Size, GPTDiskID: k.GPTDiskID, MBRSignature: k.MBRSignature}
	for _, p := range k.Partitions {
		out.Partitions = append(out.Partitions, imaging.JobPartition(p))
	}
	return out
}

// identityFromAPI converts the identity of a restore's target disk.
func identityFromAPI(id *api.DiskIdentity) *imaging.DiskIdentity {
	if id == nil {
		return nil
	}
	v := imaging.DiskIdentity(*id)
	return &v
}
