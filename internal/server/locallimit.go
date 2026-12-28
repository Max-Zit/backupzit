package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/repo"
)

// Backups started on the computer itself (0.83, audit U2). Someone who took
// over a computer can click "Back up now" without end; every click made a
// restore point, and retention removed the good ones from before. So a job
// takes repo.LocalKept of them in a row. Backups started in the console, by
// its API, by the schedule or by another job are not limited.

// errLocalLimit refuses one more backup started on the computer.
var errLocalLimit = errors.New("this job was started on this computer " + strconv.Itoa(repo.LocalKept) +
	" times in a row; the next backup has to come from its schedule or be started in the console")

// maxLocalTries is how often a job may be started on its computer within a
// day, whatever comes of it: a computer somebody took over can also report
// every start as failed, each with a record the console keeps.
const maxLocalTries = 20

// errLocalTries refuses one more start on the computer that day.
var errLocalTries = fmt.Errorf("%w: started "+strconv.Itoa(maxLocalTries)+" times within a day", errLocalLimit)

// localLimitReset ends the count of a job that no schedule starts.
const localLimitReset = 24 * time.Hour

// checkLocalLimit returns errLocalLimit when j may not be started on its
// computer again: since its last good backup started any other way it made
// repo.LocalKept restore points like that. The caller holds the lock of the
// job's row and starts nothing while a backup of it is queued or running, so
// quick clicks do not slip through. A split VMware start counts once.
func checkLocalLimit(ctx context.Context, tx pgx.Tx, j Job, now time.Time) error {
	since := time.Time{}
	if !j.Enabled || NextRun(j.Schedule, now).IsZero() {
		since = now.Add(-localLimitReset)
	}
	var n int
	err := tx.QueryRow(ctx, `SELECT count(DISTINCT COALESCE(batch, id)) FROM runs
		WHERE job_id=$1 AND trigger=$2 AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup')
			AND status IN ('success','warning') AND snapshot_id<>''
			AND queued_at > $3
			AND id > COALESCE((SELECT max(id) FROM runs WHERE job_id=$1 AND trigger NOT IN ($2, 'imported', 'recovered')
				AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup')
				AND status IN ('success','warning') AND snapshot_id<>''), 0)`, j.ID, localTrigger, since).Scan(&n)
	if err != nil {
		return err
	}
	if n >= repo.LocalKept {
		return errLocalLimit
	}
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT COALESCE(batch, id)) FROM runs WHERE job_id=$1 AND trigger=$2 AND queued_at > $3`,
		j.ID, localTrigger, now.Add(-24*time.Hour)).Scan(&n); err != nil {
		return err
	}
	if n >= maxLocalTries {
		return errLocalTries
	}
	return nil
}

// missLocal is a refused start on the computer among the schedule misses:
// one notice per series, until a backup succeeds again. Its key has a prefix,
// so that it does not hide a missed schedule of the same job.
const (
	missLocal       = "local"
	missLocalPrefix = "local:"
)

// noteLocalRefused records a refused start and reports whether it is the
// first of its series.
func (s *Store) noteLocalRefused(ctx context.Context, jobID int64, now time.Time) (first bool) {
	key := missLocalPrefix + strconv.FormatInt(jobID, 10)
	last := s.lastSuccessAt(ctx, jobID)
	err := updateSettingMap(ctx, s, settingScheduleMisses, func(m map[string]scheduleMiss) bool {
		x, ok := m[key]
		if !ok || last.After(x.Since) {
			x, first = scheduleMiss{Kind: missLocal, Since: now}, true
		}
		x.Count++
		m[key] = x
		return true
	})
	if err != nil {
		slog.Error("note a refused start on the computer", "job", jobID, "err", err)
	}
	return first
}

// localRefusals are the jobs whose computer was refused another backup since
// the job's last successful one, with the time of the first refusal.
func (s *Store) localRefusals(ctx context.Context) map[int64]time.Time {
	m := map[string]scheduleMiss{}
	if err := s.GetSetting(ctx, settingScheduleMisses, &m); err != nil {
		return nil
	}
	out := map[int64]time.Time{}
	for key, x := range m {
		if x.Kind != missLocal {
			continue
		}
		id, err := strconv.ParseInt(key[len(missLocalPrefix):], 10, 64)
		if err == nil && !s.lastSuccessAt(ctx, id).After(x.Since) {
			out[id] = x.Since
		}
	}
	return out
}
