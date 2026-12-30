package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// copySelection leaves out the source backups that the copy job's own
// retention would remove right after copying them: when the source keeps
// more (e.g. 30 daily backups, the copy 7), they were copied again on
// every run and removed again by the retention (uploads, lock extension
// and pruning for nothing). The policy picks the same backups in the
// source as in the copy: those only in the copy are older than all of the
// source's. It returns the backups to copy and the number left out.
func copySelection(sns []*repo.Snapshot, p *repo.RetentionPolicy, o *repo.Origins) ([]*repo.Snapshot, int) {
	if p == nil || p.Empty() {
		return sns, 0
	}
	drop := map[*repo.Snapshot]bool{}
	for _, sn := range repo.JobRetentionRemoveBy(sns, *p, o) {
		drop[sn] = true
	}
	var keep []*repo.Snapshot
	for _, sn := range sns {
		if !drop[sn] {
			keep = append(keep, sn)
		}
	}
	return keep, len(sns) - len(keep)
}

// copyRun copies the snapshots of the source job from run.Source into
// run.Repository (backup copy job, e.g. NAS → off-site S3).
func (a *Agent) copyRun(ctx context.Context, run api.Run) api.RunResult {
	if run.Source == nil || run.SourceTag == "" {
		return failed(errors.New("copy run without source"))
	}
	src, closeSrc, err := a.openRepo(ctx, *run.Source, false)
	if err != nil {
		return failed(fmt.Errorf("open source repository: %w", err))
	}
	defer closeSrc()
	dst, closeDst, err := a.openRepo(ctx, run.Repository, true)
	if err != nil {
		return failed(fmt.Errorf("open destination repository: %w", err))
	}
	defer closeDst()
	srcLock, err := src.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer srcLock.Unlock()
	dstLock, err := dst.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer dstLock.Unlock()

	all, err := src.ListSnapshots(ctx)
	if err != nil {
		return failed(err)
	}
	var sns []*repo.Snapshot
	foreign := foreignFilter(run) // imported backups with the same tag (G3)
	for _, sn := range all {
		if hasTag(sn, run.SourceTag) && inPart(sn, run) && !foreign(sn) {
			sns = append(sns, sn)
		}
	}
	sort.Slice(sns, func(i, j int) bool { return sns[i].Time.Before(sns[j].Time) })
	source := len(sns)
	policy := run.Retention
	if policy == nil {
		policy = run.CopyRetention
	}
	var origins *repo.Origins
	if len(run.Origins) > 0 {
		origins = repo.NewOrigins(run.Origins)
	}
	sns, older := copySelection(sns, policy, origins)
	// Each copy keeps the part tag of its source (split VMware backups), so
	// the copy job's retention also keeps every part on its own.
	base := []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)}
	byPart := map[string][]*repo.Snapshot{}
	var parts []string
	for _, sn := range sns {
		k := partOf(sn)
		if _, seen := byPart[k]; !seen {
			parts = append(parts, k)
		}
		byPart[k] = append(byPart[k], sn)
	}
	st := &repo.CopyStats{}
	var copied []*repo.Snapshot
	// Progress for the console and lines in the agent log (every few
	// minutes and after each backup copied, #75). The parts of a split
	// VMware job are copied one after another; their bytes add up.
	var doneBase, totalBase uint64
	lastLog, lastSnap := time.Now(), 0
	progress := func(p repo.CopyProgress) {
		stage := "copy-plan"
		if p.Phase == repo.CopyTransfer {
			stage = "copy"
		}
		a.progressCopy(ctx, stage, uint64(p.Snapshot), uint64(p.Snapshots), p.Time, p.First) // #nosec G115 -- counts, not negative
		a.progress(ctx, doneBase+p.Done, totalBase+p.Total, 0)
		if p.Phase != repo.CopyTransfer {
			return
		}
		if p.Snapshot != lastSnap && lastSnap > 0 || time.Since(lastLog) >= 5*time.Minute {
			a.log.Info("copy progress", "run", run.ID, "backup", p.Snapshot, "of", p.Snapshots,
				"copied", humanSize(doneBase+p.Done), "total", humanSize(totalBase+p.Total))
			lastLog = time.Now()
		}
		lastSnap = p.Snapshot
	}
	for _, k := range parts {
		tags := base
		if k != "" {
			tags = append(append([]string{}, base...), k)
		}
		s, c, err := repo.Copy(ctx, src, dst, byPart[k], tags, &repo.CopyOptions{JobTag: jobTag(run.JobID), Foreign: foreign, Progress: progress})
		if s != nil {
			st.Add(s)
			doneBase, totalBase = doneBase+s.Packed, totalBase+s.Packed
		}
		copied = append(copied, c...)
		if err != nil {
			return failed(fmt.Errorf("copy: %w", err))
		}
	}
	a.progressStage(ctx, "", 0, 0)
	a.log.Info("copy finished", "run", run.ID, "backups", st.Snapshots, "copied", humanSize(st.BytesRead),
		"uploaded", humanSize(st.BytesStored), "read_mb_s", mbPerSecond(st.Packed, st.ReadSeconds),
		"write_mb_s", mbPerSecond(st.BytesStored, st.WriteSeconds))
	sort.Slice(copied, func(i, j int) bool { return copied[i].Time.Before(copied[j].Time) })
	stats, _ := json.Marshal(st)
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats}
	if len(copied) > 0 {
		res.SnapshotID = copied[len(copied)-1].ID.String()
		if last := copied[len(copied)-1]; len(last.Guests) > 0 {
			// Copies of VM backups can be restored like the originals.
			res.Details = runinfo.Guests(last)
		} else if last.System != nil {
			// So are copies of Linux system backups (#167).
			res.Details = runinfo.System(last)
		}
	}
	res.Message = fmt.Sprintf("Copied %s (%d already copied); %s new data uploaded", count(st.Snapshots, "backup", "backups"), st.Skipped, humanSize(st.BytesStored))
	if st.OtherCopies > 0 {
		res.Message += fmt.Sprintf("; %s of them were there as copies of another job already: this job now has its own, which share the data, and those of the other job stay until its retention or somebody removes them", count(st.OtherCopies, "backup", "backups"))
	}
	if older > 0 {
		res.Message += fmt.Sprintf("; %s of the source not copied (older than what this job's retention keeps)", count(older, "backup", "backups"))
	}
	if len(st.Unreadable) > 0 {
		noteUnreadable(&res, st.Unreadable)
		a.log.Warn("copy: source backups not readable, left out", "run", run.ID, "backups", len(st.Unreadable))
	}
	if note := oddCopies(sns, copied, origins, len(run.Origins) >= api.MaxOrigins || st.First, time.Now()); note != "" {
		res.Status = api.StatusWarning
		res.Message += ". " + note
		a.log.Warn("copy: "+note, "run", run.ID)
	}
	if source == 0 {
		res.Message = "The source job has no backups yet"
	}
	_ = srcLock.Unlock()
	_ = dstLock.Unlock()
	// withRetention extends the locks of every copy the job keeps, the ones
	// just copied included (they carry the job's tag).
	return a.withRetention(ctx, dst, run, res)
}

// oddCopies tells which of the backups copied now the console's records do not
// confirm: their date does not fit the run that made them, or no run made them
// (only when they are older than a day: a backup that has just ended may not be
// reported yet; and not when old backups may be missing from the records,
// incomplete). Each backup is copied, and so named, once.
func oddCopies(sns, copied []*repo.Snapshot, o *repo.Origins, incomplete bool, now time.Time) string {
	if o == nil {
		return ""
	}
	fresh := map[string]bool{}
	for _, c := range copied {
		for _, t := range c.Tags {
			if id, ok := strings.CutPrefix(t, repo.CopyOfTag); ok {
				fresh[id] = true
			}
		}
	}
	var date, unknown []string
	for _, sn := range sns {
		if !fresh[sn.ID.String()] {
			continue
		}
		name := sn.ID.Short() + " (" + sn.Time.Local().Format("2006-01-02 15:04") + ")"
		switch o.Class(sn) {
		case repo.OriginOddDate:
			date = append(date, name)
		case repo.OriginUnknown:
			// The records of log backups go back less far (api.MaxLogOrigins).
			if !incomplete && sn.Time.Before(now.Add(-24*time.Hour)) && (sn.SQL == nil || sn.SQL.Kind != "log") {
				unknown = append(unknown, name)
			}
		}
	}
	var out []string
	list := func(names []string) string {
		if n := len(names) - 5; n > 0 {
			names = append(slices.Clone(names[:5]), fmt.Sprintf("%d more", n))
		}
		return strings.Join(names, ", ")
	}
	if len(date) > 0 {
		out = append(out, "The date of "+list(date)+" does not fit the time of the run that made it: check the clock of that computer, or whether someone changed its backups. No other backup is removed because of it")
	}
	if len(unknown) > 0 {
		out = append(out, "The console has no record of "+list(unknown)+": check who made it. No other backup is removed because of it")
	}
	return strings.Join(out, ". ")
}

// noteUnreadable turns a copy that left out unreadable source backups (the
// others copied, MED 11a) into a warning that names them, instead of the
// failure that blocked every newer copy until the source's retention
// removed the damaged one.
func noteUnreadable(res *api.RunResult, unreadable []string) {
	n := len(unreadable)
	res.Status = api.StatusWarning
	verb := "were"
	if n == 1 {
		verb = "was"
	}
	res.Message += fmt.Sprintf("; %s of the source could not be read and %s not copied: check the source job's storage (data check, repair)", count(n, "backup", "backups"), verb)
	res.Errors = append(res.Errors, unreadable...)
}

// mbPerSecond is a rate for the log, 0 when the time is not known.
func mbPerSecond(bytes uint64, seconds float64) float64 {
	if seconds <= 0 {
		return 0
	}
	return math.Round(float64(bytes)/seconds/1e5) / 10
}
