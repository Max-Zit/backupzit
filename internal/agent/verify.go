package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// verifyRun is a restore test: it restores a random sample of a backup
// into a temporary folder (or reads random image blocks) and verifies it.
func (a *Agent) verifyRun(ctx context.Context, run api.Run) api.RunResult {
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
		return failed(fmt.Errorf("load backup: %w", err))
	}
	// The newest copy of a database job is mostly one of a log backup: the
	// full backup it needs is what has to be tested.
	note := ""
	if full := newestFullOf(ctx, r, sn); full != nil {
		sn = full
		note = "; tested was the newest full backup of the databases (" + sn.Time.Local().Format("2006-01-02 15:04") + ")"
	}
	st, err := restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{
		Files: run.VerifyFiles, MaxBytes: run.VerifyMaxBytes, Blocks: run.VerifyBlocks, TempDir: restoreTestDir(),
	})
	if err != nil {
		return failed(fmt.Errorf("restore test: %w", err))
	}
	stats, _ := json.Marshal(st)
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats, Errors: st.Errors}
	switch {
	case len(sn.Images) > 0:
		res.Message = fmt.Sprintf("Read and verified %d random blocks (%s) of %d", st.Blocks, humanSize(st.Bytes), st.Candidates)
		if st.Candidates == 0 { // empty disks: all their blocks are zeros
			res.Message = "The backed up disks hold no data"
			if st.FileCandidates == 0 {
				res.Message += ": nothing to verify"
			}
		}
		if st.FileCandidates > 0 {
			res.Message += fmt.Sprintf("; restored and verified %d random files (%s) of %d", st.Files, humanSize(st.FileBytes), st.FileCandidates)
		}
	case st.Candidates == 0:
		res.Message = "The backup contains no files"
	default:
		res.Message = fmt.Sprintf("Restored and verified %d random files (%s) of %d", st.Files, humanSize(st.Bytes), st.Candidates)
	}
	res.Message += note
	if run.VerifyBootSeconds > 0 && len(st.Errors) == 0 {
		// The shared lock stays held: no prune while VMs read the backup.
		a.bootTests(ctx, run, sn, &res)
		if res.Status == api.StatusFailed {
			return res
		}
	}
	if len(st.Errors) > 0 {
		res.Status = api.StatusFailed
		res.Message = fmt.Sprintf("RESTORE TEST FAILED: %d problems, e.g. %s", len(st.Errors), strings.SplitN(st.Errors[0], "\n", 2)[0])
	}
	return res
}

// newestFullOf is the newest full database backup of the job that made the log
// backup sn; nil when sn is none or there is none.
func newestFullOf(ctx context.Context, r *repo.Repository, sn *repo.Snapshot) *repo.Snapshot {
	if sn.SQL == nil || sn.SQL.Kind != "log" {
		return nil
	}
	all, _, err := r.ListReadableSnapshots(ctx)
	if err != nil {
		return nil
	}
	var newest *repo.Snapshot
	for _, x := range all {
		if x.SQL != nil && x.SQL.Kind == "full" && (newest == nil || x.Time.After(newest.Time)) &&
			slices.ContainsFunc(sn.Tags, func(t string) bool { return strings.HasPrefix(t, "job:") && hasTag(x, t) }) {
			newest = x
		}
	}
	return newest
}

// bootTests starts each Proxmox VM of a VM backup isolated from the network
// and checks that it boots (restore test with boot test), runs the job's
// checks inside it, and does the same for the oldest backup the job keeps
// when the console asks for that (0.61).
func (a *Agent) bootTests(ctx context.Context, run api.Run, sn *repo.Snapshot, res *api.RunResult) {
	if !pve.Available() {
		return
	}
	var checks []pve.Check
	for _, c := range run.VerifyBootChecks {
		checks = append(checks, pve.Check{VMID: c.VMID, Kind: c.Kind, Value: c.Value})
	}
	type point struct {
		sn    *repo.Snapshot
		label string
	}
	points := []point{{sn, ""}}
	if run.VerifyBootAlso != "" && run.VerifyBootAlso != sn.ID.String() {
		if old, note := a.oldestForBoot(ctx, run); old != nil {
			points = append(points, point{old, "oldest kept backup (" + old.Time.Local().Format("2006-01-02 15:04") + ")"})
		} else {
			res.Message += note
		}
	}
	var results []pve.BootResult
	var failures, left []string
	for _, p := range points {
		var vms []int
		for _, g := range p.sn.Guests {
			if g.Type == "qemu" && (g.Platform == "" || g.Platform == "proxmox") {
				if len(g.Disks) == 0 {
					res.Message += fmt.Sprintf("; VM %d (%s) was not started: the backup holds no disk of it", g.VMID, g.Name)
					continue
				}
				vms = append(vms, g.VMID)
			}
		}
		if len(vms) == 0 {
			continue
		}
		booted, running := 0, 0
		for _, vmid := range vms {
			a.log.Info("boot test", "run", run.ID, "vmid", vmid, "backup", p.sn.ID.String())
			psn := p.sn
			br := pve.BootTest(ctx, psn, vmid, time.Duration(run.VerifyBootSeconds)*time.Second, pve.For(checks, vmid), pve.InstantOptions{
				ServeCommand: func(ctx context.Context, target int, socket string) error {
					return StartInstantServer(ctx, run.Repository, psn.ID.String(), vmid, target, socket)
				},
				Log: func(msg string, kv ...any) { a.log.Info(msg, append([]any{"run", run.ID}, kv...)...) },
			})
			results = append(results, br)
			if br.CleanupError != "" {
				left = append(left, br.CleanupError)
			}
			where := ""
			if p.label != "" {
				where = ", " + p.label
			}
			switch {
			case br.Booted && br.Passed:
				booted++
			case br.Running && br.Error == "":
				running++
			default:
				failures = append(failures, fmt.Sprintf("VM %d (%s%s): %s", br.VMID, br.Name, where, br.Error))
			}
		}
		if p.label == "" {
			res.Message += fmt.Sprintf("; boot test: %d of %d VMs booted", booted, len(vms))
		} else {
			res.Message += fmt.Sprintf("; %s: %d of %d VMs booted", p.label, booted, len(vms))
		}
		if len(checks) > 0 {
			res.Message += " with their checks"
		}
		if running > 0 {
			res.Message += fmt.Sprintf(" (%d without QEMU guest agent kept running)", running)
		}
	}
	if len(results) == 0 {
		return
	}
	details, _ := json.Marshal(map[string]any{"boot": results})
	res.Details = details
	if len(left) > 0 { // the test itself may be good
		res.Status = api.StatusWarning
		res.Errors = append(res.Errors, left...)
		res.Message += "; " + strings.Join(left, "; ")
	}
	if len(failures) > 0 {
		res.Status = api.StatusFailed
		res.Errors = append(res.Errors, failures...)
		res.Message = "BOOT TEST FAILED: " + strings.Join(failures, "; ") + ". " + res.Message
	}
}

// oldestForBoot loads the oldest backup the job keeps for its boot test; note
// says why it could not be loaded, so that the test does not pass in silence
// without it.
func (a *Agent) oldestForBoot(ctx context.Context, run api.Run) (sn *repo.Snapshot, note string) {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err == nil {
		defer closeRepo()
		if sn, err = r.LoadSnapshot(ctx, run.VerifyBootAlso); err == nil {
			return sn, ""
		}
	}
	return nil, "; the oldest kept backup could not be loaded for its boot test: " + err.Error()
}

// restoreTestDir is where a restore test writes its files: on Linux
// /var/tmp, which is on disk, not /tmp, which is often in memory (tmpfs,
// the default on Debian 13) and too small for large files (#128).
func restoreTestDir() string {
	if runtime.GOOS == "linux" {
		if st, err := os.Stat("/var/tmp"); err == nil && st.IsDir() {
			return "/var/tmp"
		}
	}
	return os.TempDir()
}
