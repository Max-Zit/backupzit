package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// Ransomware and mass-deletion detection: every finished backup is compared
// with the job's recent history. Encrypting or deleting many files leaves
// clear traces — far more changed files than usual, new data that no longer
// compresses (encrypted data is random), a sudden drop of the file count or
// a jump of the new data volume. A suspicious backup is flagged, alerts are
// sent and the job's retention is paused so that older, clean backups are
// not removed in favor of the damaged ones.

// detectAnomaly returns human-readable reasons why cur looks suspicious
// compared with hist (older backups of the same job, newest first); the
// agent runs the same check before retention (anomaly.Detect).
func detectAnomaly(kind string, cur repo.SnapshotStats, hist []repo.SnapshotStats) []string {
	return anomaly.Detect(kind, cur, hist)
}

// checkAnomaly analyses a finished backup run and flags it.
func (s *Store) checkAnomaly(ctx context.Context, runID int64) (string, error) {
	r, err := s.GetRun(ctx, runID)
	if errors.Is(err, ErrNotFound) {
		return "", nil // deleted meanwhile: nothing to flag
	}
	if err != nil || r.JobID == nil || len(r.Stats) == 0 || r.Status == api.StatusFailed ||
		(r.Kind != api.KindBackup && r.Kind != api.KindImageBackup && r.Kind != api.KindSystemBackup && r.Kind != api.KindVMBackup) {
		return "", err
	}
	var cur repo.SnapshotStats
	if json.Unmarshal(r.Stats, &cur) != nil {
		return "", nil
	}
	hist, err := s.recentStats(ctx, *r.JobID, r.ID, r.Kind, r.Part)
	if err != nil {
		return "", err
	}
	var mode string
	if err := s.db.QueryRow(ctx, `SELECT anomaly_mode FROM jobs WHERE id=$1`, *r.JobID).Scan(&mode); errors.Is(err, pgx.ErrNoRows) || mode == anomalyOff {
		return "", nil
	} else if err != nil {
		return "", err
	}
	grew, err := s.scopeGrewFor(ctx, &r)
	if err != nil {
		return "", err
	}
	files, err := s.usualFiles(ctx, *r.JobID, r.Kind, r.Part)
	if err != nil {
		return "", err
	}
	usual, err := s.usualBytes(ctx, *r.JobID, r.Kind, r.Part)
	if err != nil {
		return "", err
	}
	reasons := anomaly.DetectWith(r.Kind, cur, hist, anomaly.Options{ScopeGrew: grew, UsualBytes: usual, UsualFiles: files})
	if len(reasons) == 0 {
		// Say why a backup that would have been flagged was not.
		if grew && len(detectAnomaly(r.Kind, cur, hist)) > 0 {
			_, err = s.db.Exec(ctx, `UPDATE runs SET message=CASE WHEN message='' THEN $2 ELSE message || ' — ' || $2 END WHERE id=$1`, r.ID, scopeGrewNote)
		}
		return "", err
	}
	text := strings.Join(reasons, "; ")
	return text, s.flagAnomaly(ctx, r.ID, text)
}

// flagAnomaly marks a backup as suspicious and pauses its job's retention,
// both or neither. Other runs are left alone. A job that only warns goes on:
// nobody has to review the backup, so it counts as reviewed at once. One that
// is not checked is left alone too.
func (s *Store) flagAnomaly(ctx context.Context, runID int64, text string) error {
	_, err := s.db.Exec(ctx, `WITH r AS (UPDATE runs SET anomaly=$2, anomaly_ack=(j.anomaly_mode='warn') FROM jobs j WHERE runs.id=$1 AND j.id=runs.job_id
			AND j.anomaly_mode<>'off' AND runs.status IN ('success','warning')
			AND runs.kind IN ('backup','image-backup','system-backup','vm-backup') AND stats IS NOT NULL RETURNING runs.job_id)
		UPDATE jobs SET retention_hold=true WHERE anomaly_mode='' AND id IN (SELECT job_id FROM r)`, runID, text)
	return err
}

// anomalyUnknown is why a backup is flagged that could not be compared with
// the earlier ones.
const anomalyUnknown = "it could not be compared with the earlier backups because of a database error"

// checkFinished runs checkAnomaly for a finished run, with a few tries.
// When it still fails the backup counts as suspicious (L4): retention must
// not go on after a backup nobody checked.
func (s *Store) checkFinished(ctx context.Context, runID int64) {
	var why string
	err := s.afterFinish(ctx, "ransomware check", func(ctx context.Context) (err error) {
		why, err = s.checkAnomaly(ctx, runID)
		return err
	})
	if err != nil {
		slog.Error("compare a finished backup with the earlier ones", "run", runID, "err", err)
		if err := s.flagAnomaly(ctx, runID, anomalyUnknown); err != nil {
			slog.Error("pause retention after a backup that could not be checked", "run", runID, "err", err)
		}
		return
	}
	if why != "" {
		slog.Warn("suspicious backup: possible ransomware or mass deletion", "run", runID, "why", why)
	}
}

// scopeGrewNote ends the message of the first backup after the job grew
// that the check would have flagged for its new data or new files (#111).
const scopeGrewNote = "Not flagged as suspicious for its new data: the job backs up more than before (folders, VMs or disks added)"

// scopeGrewFor tells whether r is the first backup of its job (and part)
// since the job was edited to back up more, or a VM backup with guests its
// previous clean backup did not have (#111).
func (s *Store) scopeGrewFor(ctx context.Context, r *Run) (bool, error) {
	edited, err := s.scopeGrewSinceEdit(ctx, *r.JobID, r.ID, r.Kind, r.Part)
	if err != nil || edited {
		return edited, err
	}
	if r.Kind != api.KindVMBackup {
		return false, nil
	}
	known, err := s.knownGuests(ctx, *r.JobID, r.ID, r.Part)
	if err != nil {
		return false, err
	}
	return anomaly.NewGuests(known, runinfo.GuestKeys(r.Details)), nil
}

// scopeGrewSinceEdit tells whether the job was edited to back up more and
// no backup of kind and part (other than run) finished since.
func (s *Store) scopeGrewSinceEdit(ctx context.Context, jobID, run int64, kind, part string) (bool, error) {
	var grew bool
	err := s.db.QueryRow(ctx, `SELECT j.scope_grew_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.job_id=j.id AND r.id<>$2
		AND r.kind=$3 AND r.part=$4 AND r.status IN ('success','warning') AND r.trigger<>'recovered' AND r.finished_at > j.scope_grew_at)
		FROM jobs j WHERE j.id=$1`, jobID, run, kind, part).Scan(&grew)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return grew, err
}

// knownGuests are the guests of the job's newest clean VM backup (of part)
// before run.
func (s *Store) knownGuests(ctx context.Context, jobID, run int64, part string) ([]string, error) {
	var details []byte
	err := s.db.QueryRow(ctx, `SELECT details FROM runs WHERE job_id=$1 AND id<>$2 AND kind='vm-backup' AND part=$3
		AND status IN ('success','warning') AND anomaly='' AND details IS NOT NULL ORDER BY finished_at DESC LIMIT 1`, jobID, run, part).Scan(&details)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return runinfo.GuestKeys(details), err
}

// retentionHoldNote ends the message of a backup that removed nothing
// because retention of its job (of a copy job: of its source job) is paused
// after a suspicious backup.
const retentionHoldNote = "Retention paused after a suspicious backup"

// noteRetentionHold adds retentionHoldNote to a finished backup or copy of
// a job whose retention is paused, so that the run says so outside the
// console too (REST API, notifications, reports). The console decided when
// it handed the run to the agent; FinishRun calls this only for a run that
// removed nothing, so a run that still got a retention rule (a part of a
// VM backup started before the pause) is not marked.
func (s *Store) noteRetentionHold(ctx context.Context, runID int64) error {
	_, err := s.db.Exec(ctx, `UPDATE runs r SET message=CASE WHEN r.message='' THEN $2 ELSE r.message || ' — ' || $2 END
		FROM jobs j LEFT JOIN jobs src ON src.id=j.source_job_id
		WHERE r.id=$1 AND j.id=r.job_id AND (j.retention_hold OR COALESCE(src.retention_hold, false))
		AND r.kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log')`, runID, retentionHoldNote)
	return err
}

// holdRelease is what a request to resume retention covers: the suspicious
// backups its page showed.
type holdRelease struct {
	Runs []int64 `json:"runs"`
	// AcceptVolume: the amount of new data of these backups is usual from now
	// on (#204).
	AcceptVolume bool `json:"accept_volume,omitempty"`
	// AcceptFiles: their number of new and changed files is usual (#231).
	AcceptFiles bool `json:"accept_files,omitempty"`
}

// action is the approval request for it: the second user sees what is accepted.
func (o holdRelease) action() string {
	switch {
	case o.AcceptVolume && o.AcceptFiles:
		return "job.release_hold_both"
	case o.AcceptVolume:
		return "job.release_hold_volume"
	case o.AcceptFiles:
		return "job.release_hold_files"
	}
	return "job.release_hold"
}

// errNewerSuspicious: the release was asked for before a backup was flagged.
var errNewerSuspicious = errors.New("another backup of this job was flagged as suspicious since then; check it too and resume retention again")

// unreviewedRuns are the job's suspicious backups nobody has reviewed yet.
func unreviewedRuns(ctx context.Context, q runQuerier, jobID int64) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT id FROM runs WHERE job_id=$1 AND anomaly<>'' AND NOT anomaly_ack ORDER BY id`, jobID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// suspiciousAttention lists the jobs with a suspicious backup nobody has
// reviewed yet: without it the banner of the dashboard said that everything is
// OK while possible ransomware waited.
func (s *Server) suspiciousAttention(ctx context.Context, l *language) []Attention {
	rows, err := s.store.db.Query(ctx, `SELECT COALESCE(r.job_id, 0), COALESCE(j.name, ''), count(*), max(r.id) FROM runs r LEFT JOIN jobs j ON j.id=r.job_id
		WHERE r.anomaly<>'' AND NOT r.anomaly_ack AND (r.job_id IS NOT NULL OR NOT r.expired) GROUP BY 1, 2 ORDER BY 2, 1`)
	if err != nil {
		s.log.Error("dashboard: read the suspicious backups", "err", err)
		return nil
	}
	defer rows.Close()
	var out []Attention
	for rows.Next() {
		var job, run int64
		var name string
		var n int
		if err := rows.Scan(&job, &name, &n, &run); err != nil {
			s.log.Error("dashboard: read the suspicious backups", "err", err)
			return out
		}
		link := fmt.Sprintf("/jobs/%d", job)
		if job == 0 {
			name, link = l.T("Deleted job"), fmt.Sprintf("/runs/%d", run)
		}
		out = append(out, Attention{"failed", name, l.T("suspicious backups to review: %d (possible ransomware)", n), link, "", "", "", "", ""})
	}
	return out
}

// volumeFlagged tells whether one of runs was flagged for its amount of new
// data (the text of anomaly.DetectWith): only then can that be accepted.
func (s *Store) volumeFlagged(ctx context.Context, runs []int64) (yes bool, err error) {
	err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id = ANY($1) AND anomaly LIKE '% of new data — usually %')`, runs).Scan(&yes)
	return yes, err
}

// flaggedForFiles is the part of the text of anomaly.DetectWith about the
// number of new and changed files.
const flaggedForFiles = `anomaly LIKE '%) changed or new — usually %'`

// filesFlagged tells whether one of runs was flagged for its number of files,
// and whether that number can be accepted as usual.
func (s *Store) filesFlagged(ctx context.Context, runs []int64) (flagged, acceptable bool, err error) {
	if err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE id = ANY($1) AND `+flaggedForFiles+`)`, runs).Scan(&flagged); err != nil || !flagged {
		return false, false, err
	}
	counts, err := acceptableFiles(ctx, s.db, runs)
	return true, len(counts) > 0, err
}

// maxUsualFiles is how many accepted backups a new one is compared with.
const maxUsualFiles = 10

// usualFiles are the numbers of files accepted as usual for the job (of kind
// and part), the newest first.
func (s *Store) usualFiles(ctx context.Context, jobID int64, kind, part string) ([]repo.FileCounts, error) {
	rows, err := s.db.Query(ctx, `SELECT files_accepted FROM runs WHERE job_id=$1 AND kind=$2 AND part=$3 AND files_accepted IS NOT NULL
		ORDER BY finished_at DESC LIMIT $4`, jobID, kind, part, maxUsualFiles)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[repo.FileCounts])
}

// acceptedFiles is the most new and changed files accepted for any part of the
// job, for its page.
func (s *Store) acceptedFiles(ctx context.Context, jobID int64) (uint64, error) {
	var n int64
	err := s.db.QueryRow(ctx, `SELECT COALESCE(max((files_accepted->>'new')::bigint + (files_accepted->>'changed')::bigint), 0) FROM runs
		WHERE job_id=$1 AND files_accepted IS NOT NULL`, jobID).Scan(&n)
	return uint64(max(n, 0)), err // #nosec G115 -- not negative
}

// acceptableFiles are the numbers of files of those of runs that were flagged
// for them, each compared with the backup before it, but for those that look
// like encryption.
func acceptableFiles(ctx context.Context, q runQuerier, runs []int64) (map[int64]repo.FileCounts, error) {
	rows, err := q.Query(ctx, `SELECT r.id, r.stats, COALESCE((SELECT (p.stats->>'files')::bigint FROM runs p WHERE p.job_id=r.job_id AND p.kind=r.kind AND p.part=r.part
			AND p.id<>r.id AND p.status IN ('success','warning') AND p.trigger<>'recovered' AND p.stats IS NOT NULL AND p.finished_at < r.finished_at
			ORDER BY p.finished_at DESC LIMIT 1), 0) FROM runs r WHERE r.id = ANY($1) AND r.stats IS NOT NULL AND r.`+flaggedForFiles, runs)
	if err != nil {
		return nil, err
	}
	counts := map[int64]repo.FileCounts{}
	var id, prev int64
	var st repo.SnapshotStats
	_, err = pgx.ForEachRow(rows, []any{&id, &st, &prev}, func() error {
		c := anomaly.CountsOf(st, uint64(max(prev, 0))) // #nosec G115 -- not negative
		if !anomaly.Encrypting(c, st.Files) {
			counts[id] = c
		}
		st = repo.SnapshotStats{}
		return nil
	})
	return counts, err
}

// acceptFiles marks the numbers of files of runs as usual (acceptableFiles).
func acceptFiles(ctx context.Context, tx pgx.Tx, runs []int64) error {
	counts, err := acceptableFiles(ctx, tx, runs)
	if err != nil {
		return err
	}
	for id, c := range counts {
		if _, err := tx.Exec(ctx, `UPDATE runs SET files_accepted=$2 WHERE id=$1`, id, c); err != nil {
			return err
		}
	}
	return nil
}

// releaseRetentionHold resumes retention of a job and marks the suspicious
// backups reviewed as such. It fails when there is one that is not among
// them (C2): an approval may be days old.
func (s *Store) releaseRetentionHold(ctx context.Context, id int64, o holdRelease) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// flagAnomaly sets the pause after its flag: one that is not seen here
	// waits for this lock and pauses the job again.
	if err := lockJobRow(ctx, tx, id); err != nil {
		return err
	}
	runs, err := unreviewedRuns(ctx, tx, id)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if !slices.Contains(o.Runs, r) {
			return errNewerSuspicious
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET retention_hold=false WHERE id=$1`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET anomaly_ack=true, volume_accepted=$2 WHERE id = ANY($1)`, runs, o.AcceptVolume); err != nil {
		return err
	}
	if o.AcceptFiles {
		if err := acceptFiles(ctx, tx, runs); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Server) handleJobReleaseHold(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := fmt.Sprintf("/jobs/%d", id)
	o := holdRelease{AcceptVolume: r.FormValue("accept_volume") == "1", AcceptFiles: r.FormValue("accept_files") == "1"}
	for _, f := range strings.Fields(r.FormValue("reviewed")) {
		if n, err := strconv.ParseInt(f, 10, 64); err == nil {
			o.Runs = append(o.Runs, n)
		}
	}
	runs, err := unreviewedRuns(r.Context(), s.store.db, id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if slices.ContainsFunc(runs, func(n int64) bool { return !slices.Contains(o.Runs, n) }) {
		redirectErr(w, r, back, errNewerSuspicious)
		return
	}
	if s.needsApproval(w, r, back, o.action(), id, j.Name, o) {
		return
	}
	// The next run may then delete backups, as after shortening the
	// retention: the same confirmation (L2).
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.store.releaseRetentionHold(r.Context(), id, o); errors.Is(err, errNewerSuspicious) {
		redirectErr(w, r, back, err)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "job.anomaly_ack", "job %d: suspicious backups reviewed, retention resumed", id)
	if o.AcceptVolume {
		s.audit(r, "job.volume_accepted", "job %d: the amount of new data of the reviewed backups %v is usual from now on", id, o.Runs)
	}
	if o.AcceptFiles {
		s.audit(r, "job.files_accepted", "job %d: the number of new and changed files of the reviewed backups %v is usual from now on", id, o.Runs)
	}
	redirectMsg(w, r, back, "Retention resumed.")
}

// recentStats are the statistics of the job's last ten clean backups of
// kind (newest first), without the run except. A part of a split VMware
// backup is compared with the same part only (the proxies back up
// different VMs).
//
// Of the suspicious backups an administrator has reviewed only the newest
// counts, and only its number of files: the deletion was meant, so the next
// backup is not compared with the state before it (S4). What it changed or
// added stays out of the usual values, or a reviewed encryption would make
// the next one look normal.
func (s *Store) recentStats(ctx context.Context, jobID, except int64, kind, part string) ([]repo.SnapshotStats, error) {
	rows, err := s.db.Query(ctx, `SELECT stats FROM runs WHERE job_id=$1 AND id<>$2 AND kind=$3 AND part=$4
		AND status IN ('success','warning') AND trigger<>'recovered' AND stats IS NOT NULL AND anomaly='' ORDER BY finished_at DESC LIMIT 10`, jobID, except, kind, part)
	if err != nil {
		return nil, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, err
	}
	var hist []repo.SnapshotStats
	for _, b := range raws {
		var h repo.SnapshotStats
		if json.Unmarshal(b, &h) == nil {
			hist = append(hist, h)
		}
	}
	if len(hist) == 0 {
		return hist, nil
	}
	var raw []byte
	err = s.db.QueryRow(ctx, `SELECT stats FROM runs r WHERE job_id=$1 AND id<>$2 AND kind=$3 AND part=$4
		AND status IN ('success','warning') AND trigger<>'recovered' AND stats IS NOT NULL AND anomaly<>'' AND anomaly_ack
		AND NOT EXISTS (SELECT 1 FROM runs c WHERE c.job_id=$1 AND c.id<>$2 AND c.kind=$3 AND c.part=$4
			AND c.status IN ('success','warning') AND c.trigger<>'recovered' AND c.stats IS NOT NULL AND c.anomaly='' AND c.finished_at > r.finished_at)
		ORDER BY finished_at DESC LIMIT 1`, jobID, except, kind, part).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return hist, nil
	}
	if err != nil {
		return nil, err
	}
	var reviewed repo.SnapshotStats
	if json.Unmarshal(raw, &reviewed) == nil {
		hist[0] = withFileCount(hist[0], reviewed.Files)
	}
	return hist, nil
}

// usualBytes is the most new data of a backup of the job (of kind and part) that
// an administrator accepted as usual (#204); 0 when there is none.
func (s *Store) usualBytes(ctx context.Context, jobID int64, kind, part string) (uint64, error) {
	var n int64
	err := s.db.QueryRow(ctx, `SELECT COALESCE(max((stats->>'bytes_added')::numeric), 0)::bigint FROM runs
		WHERE job_id=$1 AND kind=$2 AND part=$3 AND volume_accepted AND stats IS NOT NULL`, jobID, kind, part).Scan(&n)
	return uint64(max(n, 0)), err // #nosec G115 -- not negative
}

// acceptedVolume is the most new data accepted for any part of the job, for its page.
func (s *Store) acceptedVolume(ctx context.Context, jobID int64) (uint64, error) {
	var n int64
	err := s.db.QueryRow(ctx, `SELECT COALESCE(max((stats->>'bytes_added')::numeric), 0)::bigint FROM runs
		WHERE job_id=$1 AND volume_accepted AND stats IS NOT NULL`, jobID).Scan(&n)
	return uint64(max(n, 0)), err // #nosec G115 -- not negative
}

// handleJobVolumeReset takes back "This amount of new data is normal": large
// backups of the job are flagged again.
func (s *Server) handleJobVolumeReset(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := s.store.db.Exec(r.Context(), `UPDATE runs SET volume_accepted=false WHERE job_id=$1 AND volume_accepted`, id); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "job.volume_reset", "job %d (%s): large amounts of new data are flagged again", id, j.Name)
	redirectMsg(w, r, fmt.Sprintf("/jobs/%d", id), "Saved.")
}

// handleJobFilesReset takes back "This number of files is normal".
func (s *Server) handleJobFilesReset(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := s.store.db.Exec(r.Context(), `UPDATE runs SET files_accepted=NULL WHERE job_id=$1 AND files_accepted IS NOT NULL`, id); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "job.files_reset", "job %d (%s): large numbers of new and changed files are flagged again", id, j.Name)
	redirectMsg(w, r, fmt.Sprintf("/jobs/%d", id), "Saved.")
}

// raiseVolume gives an agent before 0.83 the accepted amount of new data in the
// statistics it compares with: twice of it passes its check too. The share that
// was stored stays, so the check for encrypted data still works.
func raiseVolume(hist []repo.SnapshotStats, usual uint64) []repo.SnapshotStats {
	// Agents look at the share only of backups with at least 10 MiB of new
	// data. The small ones raised here get the usual share of those, or one that
	// says nothing: their own says nothing about large ones.
	const small = 10 << 20
	var shares []float64
	for _, h := range hist {
		if h.BytesAdded >= small {
			shares = append(shares, float64(h.BytesStored)/float64(h.BytesAdded))
		}
	}
	share := 1.0
	if len(shares) >= 2 {
		slices.Sort(shares)
		share = shares[len(shares)/2]
	}
	out := slices.Clone(hist)
	for i, h := range out {
		want := usual/5 + 1
		if h.BytesAdded >= want {
			continue
		}
		sh := share
		if h.BytesAdded >= small {
			sh = float64(h.BytesStored) / float64(h.BytesAdded)
		}
		out[i].BytesAdded = want
		out[i].BytesStored = uint64(sh * float64(want))
	}
	return out
}

// withFileCount is st as of a backup of files files, with the same share of
// new and changed ones. (Agents compare with this list too, so it stays one
// of plain statistics.)
func withFileCount(st repo.SnapshotStats, files uint64) repo.SnapshotStats {
	ratio := float64(files) / float64(max(st.Files, 1))
	st.FilesNew = uint64(float64(st.FilesNew) * ratio)
	st.FilesChanged = uint64(float64(st.FilesChanged) * ratio)
	st.FilesMoved = uint64(float64(st.FilesMoved) * ratio)
	st.Files = files
	return st
}
