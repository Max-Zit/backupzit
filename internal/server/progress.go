package server

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
)

// liveProgress holds how far running runs are, as the agents report it
// with their polls (kept in memory only).
type liveProgress struct {
	mu sync.Mutex
	m  map[int64]progressEntry
	// signIns are the restores into Microsoft 365 whose sign-in is in the
	// audit log already.
	signIns map[int64]bool
}

// firstSignIn reports, once per run, that the sign-in of a restore into
// Microsoft 365 is not in the audit log yet.
func (p *liveProgress) firstSignIn(runID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.signIns[runID] {
		return false
	}
	if p.signIns == nil || len(p.signIns) > 10000 {
		p.signIns = map[int64]bool{}
	}
	p.signIns[runID] = true
	return true
}

type progressEntry struct {
	api.RunProgress
	agentID int64 // the agent that reported it
	at      time.Time
	// movedAt is when the reported numbers last changed; samples are the
	// bytes done over the last minutes, for the speed (#75).
	movedAt time.Time
	samples []progressSample
	// stallNoted: the run was handed to noteCopyStalls once.
	stallNoted bool
	// kind is the run's kind, looked up once by noteCopyStalls ("" until then).
	kind string
}

type progressSample struct {
	at   time.Time
	done uint64
}

// moved reports whether a run got further between two reports.
func moved(a, b api.RunProgress) bool {
	return a.Done != b.Done || a.Files != b.Files || a.Scanned != b.Scanned || a.Stage != b.Stage ||
		a.StageDone != b.StageDone || a.VM != b.VM || a.VMsDone != b.VMsDone
}

// speedWindow is how far back the speed looks.
const speedWindow = 5 * time.Minute

// set records the progress an agent reported; entries of runs that stopped
// reporting are dropped after a while.
func (p *liveProgress) set(agentID int64, list []api.RunProgress, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[int64]progressEntry{}
	}
	for _, x := range list {
		x.Path = clipName(x.Path, api.MaxProgressPath)
		n := progressEntry{RunProgress: x, agentID: agentID, at: now, movedAt: now}
		if e, ok := p.m[x.RunID]; ok && e.agentID == agentID {
			if !moved(e.RunProgress, x) {
				n.movedAt = e.movedAt
			}
			n.stallNoted = e.stallNoted
			n.kind = e.kind
			if x.Done >= e.Done && x.Total == e.Total {
				n.samples = e.samples
			}
		}
		n.samples = append(n.samples, progressSample{now, x.Done})
		cut := 0
		for cut < len(n.samples)-2 && now.Sub(n.samples[cut].at) > speedWindow {
			cut++
		}
		n.samples = append([]progressSample(nil), n.samples[cut:]...)
		p.m[x.RunID] = n
	}
	for id, e := range p.m {
		if now.Sub(e.at) > 10*time.Minute {
			delete(p.m, id)
		}
	}
}

// maxProgress is how many runs one poll reports the progress of (an agent
// runs a few at once).
const maxProgress = 64

// ownProgress keeps the progress of the agent's own running runs, each
// once and at most maxProgress: a poll can neither fill the console's
// memory nor report on the runs of other agents (0.71 X5).
func (s *Store) ownProgress(ctx context.Context, agentID int64, list []api.RunProgress) ([]api.RunProgress, error) {
	seen := map[int64]bool{}
	var ids []int64
	for _, p := range list {
		if len(ids) == maxProgress {
			break
		}
		if !seen[p.RunID] {
			seen[p.RunID] = true
			ids = append(ids, p.RunID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT id FROM runs WHERE agent_id=$1 AND status='running' AND id = ANY($2)`, agentID, ids)
	if err != nil {
		return nil, err
	}
	running, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	var out []api.RunProgress
	for _, p := range list {
		if i := slices.Index(running, p.RunID); i >= 0 {
			running = slices.Delete(running, i, i+1) // each run once
			out = append(out, p)
		}
	}
	return out, nil
}

// get is the progress of the run; only its own agent can report it.
func (p *liveProgress) get(agentID, runID int64) (progressEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.m[runID]
	return e, ok && e.agentID == agentID
}

// rate is the bytes per second over the last minutes, 0 when not known
// yet (less than 20 seconds of samples).
func (e progressEntry) rate() float64 {
	if len(e.samples) < 2 {
		return 0
	}
	first, last := e.samples[0], e.samples[len(e.samples)-1]
	secs := last.at.Sub(first.at).Seconds()
	if secs < 20 || last.done < first.done {
		return 0
	}
	return float64(last.done-first.done) / secs
}

// runProgress is the progress of a running run for the pages.
type runProgress struct {
	// Percent is 0–100, or -1 when the size is not known yet.
	Percent int
	// Estimated marks a percentage estimated from the files and the size of
	// the job's previous backup (file backups do not know their size in
	// advance); none once both are exceeded.
	Estimated bool
	Done      string // bytes processed
	Total     string // "" if unknown
	Files     int
	FilesAll  uint64 // files of the previous backup, 0 if unknown
	// Packs marks a data check or repair: the agent counts the data packs it
	// has read, not bytes, so the page shows PacksDone of PacksTotal (#64).
	Packs                 bool
	PacksDone, PacksTotal uint64
	// PacksPerMin is the packs read per minute over the last minutes, 0
	// when not known yet (0.72).
	PacksPerMin int
	// Stage is a step after the data ("locks": extending object locks)
	// with its own count.
	Stage                 string
	StageDone, StageTotal uint64
	// VM is the VM a VM backup works on, number VMsDone+1 of VMsTotal;
	// VMsFinished are the VMs done so far (0.57).
	VM                 string
	VMNumber, VMsTotal int
	VMsFinished        []api.VMFinished
	// Speed is the bytes per second over the last minutes and LeftH and
	// LeftM the time left: at that speed for runs that know their size
	// (#75), from the time so far and the estimate for file backups (0.72).
	Speed        string
	Left         bool
	LeftH, LeftM int
	// Backup is the time of the backup a copy run works on, First its
	// first copy to that storage (everything is transferred), StalledMin
	// the minutes without data moving while the agent answers (#75).
	Backup     *time.Time
	First      bool
	StalledMin int
	// Path is the file or folder a backup works on; IdleMin the whole
	// minutes since anything moved, before that counts as stalled (#222).
	Path    string
	IdleMin int
	// NoPercent: progressFigures.NoPercent.
	NoPercent string
}

// idleShown is from when the page says how long nothing has moved: an agent
// reports every 15 to 30 seconds, and a few reports alike mean nothing.
const idleShown = 2 * time.Minute

// copyStallAfter is how long a copy may move no data before the run page
// and a notice point it out; it is not failed for that (slow storage may
// pause and recover).
const copyStallAfter = 30 * time.Minute

// backupStallAfter is the same for backups (#190: a Microsoft 365 backup
// looked healthy for 62 hours while it made no progress). Longer than for
// copies: one large file or database may take a while before the numbers
// move.
const backupStallAfter = 2 * time.Hour

// checkStallAfter is the same for data checks. Besides the data packs they read
// the folders of every backup, which moves no number.
const checkStallAfter = 6 * time.Hour

// stallAfter is how long a run of kind in stage may make no progress before
// it is pointed out; false for runs that are not watched.
func stallAfter(kind, stage string) (time.Duration, bool) {
	switch kind {
	case api.KindCopy:
		return copyStallAfter, stage == "copy"
	case api.KindBackup, api.KindImageBackup, api.KindVMBackup, api.KindSystemBackup, api.KindSQLBackup:
		// Only while the data is read (no step reported): a step after the
		// data (extending object locks, a long prune) moves no bytes.
		return backupStallAfter, stage == ""
	case api.KindRepoCheck:
		return checkStallAfter, true
	}
	return 0, false
}

// Progress units and stages, as the REST API names them (0.72).
const (
	progressUnitBytes = "bytes" // done and total are bytes
	progressUnitPacks = "packs" // done and total are data packs (data check, repair)

	progressCountFiles = "files" // the count is files (backups, restores)
	progressCountItems = "items" // the count is mails, files and other items (Microsoft 365)

	stageScanning  = "scanning"  // going through files; nothing new to read yet
	stageReading   = "reading"   // reading the source and storing new data
	stageFinishing = "finishing" // the data is read: last uploads, index, object locks
	stageRestoring = "restoring" // writing restored data
	stageComparing = "comparing" // a copy compares with the destination
	stageCopying   = "copying"   // a copy transfers data
	stageChecking  = "checking"  // a data check or repair reads the stored packs
	stageRunning   = "running"   // any other run
)

// progressFigures is how far a running run is, worked out once from what
// its agent reports: the run pages and the REST API both show these (0.72).
type progressFigures struct {
	Stage string // one of the stage* names
	// Unit is what Done and Total count; Total is 0 when not known.
	Unit        string
	Done, Total uint64
	// Percent is 0–100, or -1 when not known; Estimated marks a file
	// backup's estimate from its previous backup.
	Percent   int
	Estimated bool
	// Count is the files (or items) done so far; CountAll those of the
	// previous backup, 0 if not known.
	Count     uint64
	CountUnit string
	CountAll  uint64
	// Rate is Unit per second over the last minutes, 0 when not known;
	// Left is the time left when HasLeft.
	Rate    float64
	Left    time.Duration
	HasLeft bool
	// Step is the agent's own name of a step ("locks", "copy", …) with its
	// count.
	Step                string
	StepDone, StepTotal uint64
	VM                  string
	VMsDone, VMsTotal   int
	VMsFinished         []api.VMFinished
	Backup              *time.Time
	First               bool
	// Stalled is how long a copy has moved no data while its agent reports.
	Stalled time.Duration
	// Path is the file or folder a backup works on ("" = not known); Idle is
	// how long nothing has moved, 0 for runs that are not watched.
	Path string
	Idle time.Duration
	// NoPercent tells why a file backup shows no percentage (an English
	// catalog key), "" when it shows one (#223).
	NoPercent string
	// Reported is when the agent last reported.
	Reported time.Time
}

// progressFigures works out the progress of a running run; false when the
// run is not running or its agent has reported nothing yet. Only the run's
// own agent's reports count (0.71 X5).
func (s *Server) progressFigures(ctx context.Context, run Run) (progressFigures, bool) {
	if run.Status != "running" {
		return progressFigures{}, false
	}
	x, ok := s.live.get(run.AgentID, run.ID)
	if !ok || (x.Done == 0 && x.Total == 0 && x.Files == 0 && x.Stage == "" && x.VMsTotal == 0) {
		return progressFigures{}, false
	}
	now := s.now()
	f := progressFigures{Unit: progressUnitBytes, Done: x.Done, Total: x.Total, Percent: -1,
		Count: x.Files, CountUnit: progressCountFiles,
		Step: x.Stage, StepDone: x.StageDone, StepTotal: x.StageTotal,
		VM: x.VM, VMsDone: x.VMsDone, VMsTotal: x.VMsTotal, VMsFinished: x.VMsFinished,
		Backup: x.Backup, First: x.First, Reported: x.at, Path: x.Path}
	if countsPacks(run.Kind) {
		f.Unit = progressUnitPacks
	}
	fileBackup := run.Kind == api.KindBackup || run.Kind == api.KindSystemBackup
	if run.Kind == api.KindBackup && run.JobID != nil && s.store.jobKind(ctx, *run.JobID) == JobM365 {
		f.CountUnit = progressCountItems
	}
	if run.Kind == api.KindM365Restore {
		f.CountUnit = progressCountItems
	}
	if after, ok := stallAfter(run.Kind, x.Stage); ok {
		if d := now.Sub(x.movedAt); d >= after {
			f.Stalled = d
		} else {
			f.Idle = d
		}
	}
	switch {
	case x.Total > 0:
		f.Percent = int(min(x.Done*100/x.Total, 100))
	case (x.Files > 0 || x.Scanned > 0) && run.JobID != nil && fileBackup:
		// Agents 0.64 and newer count a file when it is done and report
		// the bytes read of a large file while it is read (#88): the
		// first file may still be in progress.
		files, bytes := s.store.lastBackupSize(ctx, *run.JobID, run.ID)
		before := files > 0 || bytes > 0
		if x.FilesAll > 0 || x.SizeAll > 0 { // counted now by the agent
			files, bytes = x.FilesAll, x.SizeAll
		}
		f.CountAll = files
		if pc, ok := estimatePercent(x.Files, files, x.Scanned, bytes); ok {
			f.Percent, f.Estimated = pc, true
		} else {
			f.NoPercent = s.noPercent(ctx, run, before, files > 0 || bytes > 0)
		}
	}
	f.Stage = progressStage(run.Kind, x.RunProgress)
	// No speed in a step after the data (it would be the data's speed).
	if f.Stage != stageFinishing {
		f.Rate = x.rate()
	}
	switch {
	case f.Rate > 0 && x.Total > 0 && x.Done < x.Total:
		f.Left, f.HasLeft = time.Duration(float64(x.Total-x.Done)/f.Rate*float64(time.Second)), true
	case f.Estimated && f.Percent >= 5 && run.StartedAt != nil:
		// A file backup does not know its size: the time so far scaled by
		// the estimated share still to do, once a minute has passed.
		if el := now.Sub(*run.StartedAt); el >= time.Minute {
			f.Left, f.HasLeft = time.Duration(float64(el)*float64(100-f.Percent)/float64(f.Percent)), true
		}
	}
	return f, true
}

// progressStage names the stage of a running run from what its agent
// reports.
func progressStage(kind string, x api.RunProgress) string {
	switch {
	case countsPacks(kind):
		return stageChecking
	case x.Stage == "copy-plan":
		return stageComparing
	case x.Stage == "copy":
		return stageCopying
	case x.Stage == "locks" || x.Stage == "locks-read":
		return stageFinishing
	case x.Stage == "m365-sign-in":
		return stageRunning
	}
	switch kind {
	case api.KindBackup, api.KindSystemBackup, api.KindImageBackup, api.KindVMBackup, api.KindSQLBackup, api.KindSQLLog, api.KindVMReplica:
		switch {
		case x.Total > 0 && x.Done >= x.Total:
			return stageFinishing
		case x.Done == 0 && x.Total == 0 && (x.Files > 0 || x.Scanned > 0):
			return stageScanning
		}
		return stageReading
	case api.KindRestore, api.KindImageRestore, api.KindImageFileRestore, api.KindVMRestore, api.KindSystemRestore, api.KindVMFileRestore, api.KindSQLRestore, api.KindM365Restore:
		if x.Total > 0 && x.Done >= x.Total {
			return stageFinishing
		}
		return stageRestoring
	}
	return stageRunning
}

// now is the console's clock (tests may leave it unset).
func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// withProgress adds the reported progress to the running runs, for the
// pages.
func (s *Server) withProgress(ctx context.Context, runs []Run) []Run {
	for i := range runs {
		f, ok := s.progressFigures(ctx, runs[i])
		if !ok {
			continue
		}
		p := &runProgress{Percent: f.Percent, Estimated: f.Estimated, Done: humanBytes(f.Done), Files: int(f.Count), FilesAll: f.CountAll, // #nosec G115 -- sizes and counts for display and statistics, not negative
			Stage: f.Step, StageDone: f.StepDone, StageTotal: f.StepTotal,
			VM: f.VM, VMsTotal: f.VMsTotal, VMsFinished: f.VMsFinished, First: f.First}
		if f.VM != "" {
			p.VMNumber = min(f.VMsDone+1, f.VMsTotal)
		}
		p.Backup, p.Path, p.NoPercent = f.Backup, f.Path, f.NoPercent
		if f.Idle >= idleShown {
			p.IdleMin = int(f.Idle.Minutes())
		}
		if f.Stalled > 0 {
			p.StalledMin = int(f.Stalled.Minutes())
		}
		if f.Unit == progressUnitPacks {
			p.Packs, p.PacksDone, p.PacksTotal = true, f.Done, f.Total
			if f.Rate > 0 {
				p.PacksPerMin = max(int(f.Rate*60), 1)
			}
		} else if f.Rate > 0 {
			p.Speed = humanBytes(uint64(f.Rate)) + "/s"
		}
		if f.Total > 0 {
			p.Total = humanBytes(f.Total)
		}
		if f.HasLeft {
			p.Left, p.LeftH, p.LeftM = true, int(f.Left.Hours()), int(f.Left.Minutes())%60
		}
		runs[i].Progress = p
	}
	return runs
}

// countsPacks reports whether the agent counts the progress of a run of this
// kind in data packs rather than bytes: the data check and the repair read
// the repository pack by pack (every agent version since the check exists).
func countsPacks(kind string) bool {
	return kind == api.KindRepoCheck || kind == api.KindRepoRepair
}

// estimatePercent estimates a file backup from the previous one: the share
// of its files and of its size processed so far, averaged (many small
// files and a few big ones both count). A measure already past the
// previous backup counts as done; when both are past it, there is no
// estimate (the data grew a lot).
func estimatePercent(files, prevFiles, scanned, prevBytes uint64) (int, bool) {
	var parts []float64
	past := 0
	add := func(done, prev uint64) {
		if prev == 0 || done == 0 {
			return
		}
		f := float64(done) / float64(prev)
		if f >= 1 {
			f, past = 1, past+1
		}
		parts = append(parts, f)
	}
	add(files, prevFiles)
	add(scanned, prevBytes)
	if len(parts) == 0 || past == len(parts) {
		return 0, false
	}
	sum := 0.0
	for _, f := range parts {
		sum += f
	}
	return min(int(sum*100/float64(len(parts))), 99), true
}

// minCountSourceVersion is the first agent that counts the files beside a
// first backup.
const minCountSourceVersion = "0.87.0"

// countSource tells whether the agent should count the files of a file
// backup: no earlier one gives an estimate of the percentage.
func (s *Server) countSource(ctx context.Context, run Run) bool {
	if run.JobID == nil || s.store.jobKind(ctx, *run.JobID) == JobM365 {
		return false
	}
	files, bytes := s.store.lastBackupSize(ctx, *run.JobID, run.ID)
	return files == 0 && bytes == 0
}

// noPercent says why a file backup has no percentage: before tells whether
// the job has an earlier backup, known whether there is a size to compare
// with (that backup's or one the agent counted).
func (s *Server) noPercent(ctx context.Context, run Run, before, known bool) string {
	if known {
		if !before {
			return "" // counted, and nearly done
		}
		return "no percentage: there is already more than in the last backup"
	}
	if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && !agentOlder(a, minCountSourceVersion) && s.countSource(ctx, run) {
		return "the files are being counted, the percentage follows"
	}
	return "no percentage: there is no earlier backup to compare with"
}

// lastBackupSize is the number of files and their size of the job's newest
// successful backup before run (0 if none).
func (s *Store) lastBackupSize(ctx context.Context, jobID, runID int64) (files, bytes uint64) {
	var stats json.RawMessage
	// Of the same part of a split VMware backup (the parts hold other VMs).
	if s.db.QueryRow(ctx, `SELECT stats FROM runs WHERE job_id=$1 AND id<>$2 AND status IN ('success','warning') AND stats IS NOT NULL
		AND trigger<>'recovered' AND part=(SELECT part FROM runs WHERE id=$2) ORDER BY finished_at DESC LIMIT 1`, jobID, runID).Scan(&stats) != nil {
		return 0, 0
	}
	var st struct {
		Files uint64 `json:"files"`
		Bytes uint64 `json:"bytes"`
	}
	_ = json.Unmarshal(stats, &st)
	return st.Files, st.Bytes
}

// jobKind is the kind of the job ("" if it is gone).
func (s *Store) jobKind(ctx context.Context, jobID int64) string {
	var kind string
	_ = s.db.QueryRow(ctx, `SELECT kind FROM jobs WHERE id=$1`, jobID).Scan(&kind)
	return kind
}
