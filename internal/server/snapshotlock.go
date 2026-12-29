package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// Locked restore points (0.84, #212): for a dispute, a long holiday or the
// state before a migration. Nothing the console starts removes them until
// somebody unlocks them: retention, copies, repairs, the storage pages and the
// removal of an agent. They take no place of the retention rules.
//
// On ordinary storage this protects against BackupZit itself, not against
// somebody who has the storage's credentials. On immutable storage the
// protection of the files ends after its own period; the console extends it
// for locked restore points once a day (keepLocked), also when their job is
// disabled or gone.

// SnapshotLock is a locked restore point.
type SnapshotLock struct {
	Lead       int64
	RunID      int64
	TargetID   int64
	TargetName string
	RepoURL    string
	SnapshotID string
	Reason     string
	By         string
	At         time.Time
	Until      *time.Time
	ExtendedAt *time.Time
	ExtendErr  string
	LostAt     *time.Time
	Snapshots  int // under this lock
}

var (
	errLocked         = errors.New("A locked restore point is among them: unlock it on its run page first.")
	errLockGone       = errors.New("this restore point was removed from the storage already and cannot be locked")
	errLockKind       = errors.New("only finished backups with a restore point can be locked")
	errLockCopySQL    = errors.New("lock the original database backup instead of its copy")
	errLockIncomplete = errors.New("the full backup this log backup needs is no longer there")
	errLockedAlready  = errors.New("this restore point is locked already")
	errLockRunning    = errors.New("other parts of this backup are still queued or running; lock the restore point when they have finished")
	errLockUntil      = errors.New("the end of the lock must be a day in the future")
)

const (
	maxLockReason = 500
	// lockExtendEvery is how often the console extends the protection of
	// locked restore points on immutable storage, lockExtendLate when a
	// missing extension is shown.
	lockExtendEvery = 24 * time.Hour
	lockExtendLate  = 3 * 24 * time.Hour
)

// liveLock is an SQL condition: the lock l is in force. Also when its restore
// point is said to be gone (lost_at): an agent's report must not end a lock,
// and a deleted snapshot can come back (undelete on immutable storage).
const liveLock = `(l.until IS NULL OR l.until > now())`

const lockCols = `l.lead, l.run_id, l.target_id, COALESCE(st.name, ''), l.repo_url, l.snapshot_id, l.reason, l.locked_by, l.locked_at, l.until, l.extended_at, l.extend_error, l.lost_at,
	(SELECT count(*) FROM snapshot_locks c WHERE c.lead=l.lead)`

func scanLock(r pgx.CollectableRow) (SnapshotLock, error) {
	var l SnapshotLock
	err := r.Scan(&l.Lead, &l.RunID, &l.TargetID, &l.TargetName, &l.RepoURL, &l.SnapshotID, &l.Reason, &l.By, &l.At, &l.Until, &l.ExtendedAt, &l.ExtendErr, &l.LostAt, &l.Snapshots)
	return l, err
}

// lockedSnapshots are the snapshot IDs that are locked now.
func (s *Store) lockedSnapshots(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT l.snapshot_id FROM snapshot_locks l WHERE `+liveLock)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// keepLists are the snapshots nothing may remove now: those VMs run from and
// the locked ones (also alone: they take no place of the retention rules).
func (s *Store) keepLists(ctx context.Context) (keep, locked []string, err error) {
	if keep, err = s.instantSnapshots(ctx); err != nil {
		return nil, nil, err
	}
	if locked, err = s.lockedSnapshots(ctx); err != nil {
		return nil, nil, err
	}
	return append(keep, locked...), locked, nil
}

// lockedIn refuses to delete a whole repository, or (ids) some of its
// restore points, while one of them is locked. A failed check refuses too.
func (s *Store) lockedIn(ctx context.Context, targetID int64, repoURL string, ids []string) error {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM snapshot_locks l WHERE l.target_id=$1 AND ($2='' OR l.repo_url=$2)
		AND ($3::text[] IS NULL OR l.snapshot_id = ANY($3)) AND `+liveLock, targetID, repoURL, ids).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return errLocked
	}
	return nil
}

// runLock is the lock of a run's restore point; nil when it has none.
func (s *Store) runLock(ctx context.Context, run Run) (*SnapshotLock, error) {
	if run.SnapshotID == "" || run.TargetID == nil {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT `+lockCols+` FROM snapshot_locks l LEFT JOIN storage_targets st ON st.id=l.target_id
		WHERE l.target_id=$1 AND l.repo_url=$2 AND l.snapshot_id=$3 AND (l.until IS NULL OR l.until > now()) ORDER BY l.lost_at NULLS FIRST, l.id LIMIT 1`,
		*run.TargetID, run.RepoURL, run.SnapshotID)
	if err != nil {
		return nil, err
	}
	l, err := pgx.CollectExactlyOneRow(rows, scanLock)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

// lockSet are the runs whose snapshots one lock covers: all parts of a split
// VMware backup, and for a database log the full backup and the logs before it.
func (s *Store) lockSet(ctx context.Context, run Run) ([]Run, error) {
	if run.SnapshotID == "" || run.TargetID == nil || !isBackupKind(run.Kind) && run.Kind != api.KindCopy && run.Kind != api.KindSQLLog {
		return nil, errLockKind
	}
	if run.Expired {
		return nil, errLockGone
	}
	const parts = `r.batch=$1 OR r.id=$1`
	where, args := `r.id=$1`, []any{run.ID}
	switch {
	case run.Batch != nil:
		where, args = parts, []any{*run.Batch}
	case run.Kind == api.KindVMBackup: // it may be the first part itself
		where = parts
	case run.Kind == api.KindCopy && s.sourceKind(ctx, run) == JobSQL:
		return nil, errLockCopySQL
	case run.Kind == api.KindSQLLog:
		var full int64
		err := s.db.QueryRow(ctx, `SELECT COALESCE(max(f.id), 0) FROM runs f JOIN runs l ON l.id=$1
			WHERE f.kind='sql-backup' AND f.id < l.id AND f.status IN ('success','warning') AND f.snapshot_id<>'' AND NOT f.expired
			AND f.target_id=l.target_id AND f.repo_url=l.repo_url AND COALESCE(f.job_id, f.job_ref) IS NOT DISTINCT FROM COALESCE(l.job_id, l.job_ref)`, run.ID).Scan(&full)
		if err != nil {
			return nil, err
		}
		if full == 0 {
			return nil, errLockIncomplete
		}
		where = `r.id BETWEEN $2 AND $1 AND r.kind IN ('sql-backup','sql-log') AND EXISTS (SELECT 1 FROM runs l WHERE l.id=$1
			AND r.target_id=l.target_id AND r.repo_url=l.repo_url AND COALESCE(r.job_id, r.job_ref) IS NOT DISTINCT FROM COALESCE(l.job_id, l.job_ref))`
		args = []any{run.ID, full}
	}
	if where == parts {
		// The lock would cover only the parts that have finished. All parts are
		// queued at once, so none comes later.
		var active bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs r WHERE (`+parts+`) AND r.status IN ('queued','running'))`, args...).Scan(&active); err != nil {
			return nil, err
		}
		if active {
			return nil, errLockRunning
		}
	}
	rows, err := s.db.Query(ctx, `SELECT `+runCols+runFrom+` WHERE (`+where+`) AND r.snapshot_id<>'' AND NOT r.expired AND r.target_id IS NOT NULL ORDER BY r.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Run, error) { return scanRun(r) })
}

// lockRun locks the restore point of a run. The rows of its runs are locked
// first: a retention that reports it as removed at the same moment comes
// either before (then it is refused) or after (then the lock says so).
func (s *Store) lockRun(ctx context.Context, run Run, by, reason string, until *time.Time) (n int, err error) {
	if until != nil && !until.After(time.Now()) {
		return 0, errLockUntil
	}
	set, err := s.lockSet(ctx, run)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var lead int64
	for _, x := range set {
		var expired, locked bool
		if err := tx.QueryRow(ctx, `SELECT expired FROM runs WHERE id=$1 FOR UPDATE`, x.ID).Scan(&expired); err != nil {
			return 0, notFound(err)
		}
		if expired {
			return 0, errLockGone
		}
		if x.ID == run.ID {
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM snapshot_locks l WHERE l.target_id=$1 AND l.repo_url=$2 AND l.snapshot_id=$3 AND `+liveLock+`)`,
				*x.TargetID, x.RepoURL, x.SnapshotID).Scan(&locked); err != nil {
				return 0, err
			}
			if locked {
				return 0, errLockedAlready
			}
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO snapshot_locks(lead, run_id, target_id, repo_url, snapshot_id, reason, locked_by, until)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, lead, x.ID, *x.TargetID, x.RepoURL, x.SnapshotID, reason, by, until).Scan(&id); err != nil {
			return 0, err
		}
		if lead == 0 {
			lead = id
			if _, err := tx.Exec(ctx, `UPDATE snapshot_locks SET lead=id WHERE id=$1`, id); err != nil {
				return 0, err
			}
		}
	}
	return len(set), tx.Commit(ctx)
}

// unlock ends a lock.
func (s *Store) unlock(ctx context.Context, lead int64) (SnapshotLock, error) {
	rows, err := s.db.Query(ctx, `SELECT `+lockCols+` FROM snapshot_locks l LEFT JOIN storage_targets st ON st.id=l.target_id WHERE l.id=$1 AND l.lead=$1`, lead)
	if err != nil {
		return SnapshotLock{}, err
	}
	l, err := pgx.CollectExactlyOneRow(rows, scanLock)
	if err != nil {
		return l, notFound(err)
	}
	_, err = s.db.Exec(ctx, `DELETE FROM snapshot_locks WHERE lead=$1`, lead)
	return l, err
}

// endLocks removes the locks whose end has come and returns them.
func (s *Store) endLocks(ctx context.Context) ([]SnapshotLock, error) {
	rows, err := s.db.Query(ctx, `SELECT `+lockCols+` FROM snapshot_locks l LEFT JOIN storage_targets st ON st.id=l.target_id
		WHERE l.id=l.lead AND l.until IS NOT NULL AND l.until <= now()`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, scanLock)
	if err != nil {
		return nil, err
	}
	for i, l := range list {
		if _, err := s.db.Exec(ctx, `DELETE FROM snapshot_locks WHERE lead=$1`, l.Lead); err != nil {
			return list[:i], err
		}
	}
	return list, nil
}

// noteLostLocks marks the locks whose restore points went all the same: an
// agent before 0.84, somebody with the storage's credentials, or a deletion
// that was under way.
func (s *Store) noteLostLocks(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `UPDATE snapshot_locks l SET lost_at=CASE WHEN r.expired THEN now() END,
		extended_at=CASE WHEN r.expired THEN NULL ELSE l.extended_at END FROM runs r
		WHERE r.id=l.run_id AND r.expired = (l.lost_at IS NULL)`)
	return err
}

// ---- immutable storage

// keepLocked extends the protection of the locked restore points on immutable
// storage, each at most once a day. It runs beside the scheduler.
func (s *Server) keepLocked(ctx context.Context) {
	rows, err := s.store.db.Query(ctx, `SELECT `+lockCols+` FROM snapshot_locks l LEFT JOIN storage_targets st ON st.id=l.target_id
		WHERE `+liveLock+` AND (l.extended_at IS NULL OR l.extended_at < now() - make_interval(secs => $1)) ORDER BY l.target_id, l.repo_url`, lockExtendEvery.Seconds())
	if err != nil {
		s.log.Error("locked restore points", "err", err)
		return
	}
	list, err := pgx.CollectRows(rows, scanLock)
	if err != nil {
		s.log.Error("locked restore points", "err", err)
		return
	}
	for len(list) > 0 {
		n := 1
		for n < len(list) && list[n].TargetID == list[0].TargetID && list[n].RepoURL == list[0].RepoURL {
			n++
		}
		part := list[:n]
		list = list[n:]
		t, err := s.store.GetTarget(ctx, part[0].TargetID)
		if err != nil || !t.Immutable() || vmDeleteRefusal(t) != "" {
			continue // nothing to extend, or only an agent reaches it (lockAttention)
		}
		ids := make([]string, len(part))
		for i, l := range part {
			ids[i] = l.SnapshotID
		}
		missing, err := s.extendLocked(ctx, t, part[0].RepoURL, ids)
		text := ""
		if err != nil {
			text = clip(err.Error(), 500)
			s.log.Warn("extend the protection of locked restore points", "repo", part[0].RepoURL, "err", err)
		}
		if err := s.store.noteExtended(ctx, t.ID, part[0].RepoURL, ids, missing, text); err != nil {
			s.log.Error("note the protection of locked restore points", "err", err)
		}
	}
}

// noteExtended records what the console found on the storage itself: that
// counts more than what an agent reported, in both directions.
func (s *Store) noteExtended(ctx context.Context, target int64, url string, ids, missing []string, text string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE snapshot_locks SET extend_error=$4, extended_at=CASE WHEN $4='' THEN now() ELSE extended_at END
		WHERE target_id=$1 AND repo_url=$2 AND snapshot_id = ANY($3)`, target, url, ids, text); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET expired=true WHERE target_id=$1 AND repo_url=$2 AND snapshot_id = ANY($3) AND NOT expired`, target, url, missing); err != nil {
		return err
	}
	if text == "" { // every other one was read
		if _, err := tx.Exec(ctx, `UPDATE runs SET expired=false, hidden_until=NULL WHERE target_id=$1 AND repo_url=$2 AND snapshot_id = ANY($3)
			AND NOT snapshot_id = ANY($4) AND expired`, target, url, ids, missing); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// extendLocked extends the protection of the data of snapshots; missing are
// those that are no longer on the storage.
func (s *Server) extendLocked(ctx context.Context, t Target, url string, ids []string) (missing []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	missing = []string{}
	be, done, err := openTargetBackend(ctx, t, url)
	if err != nil {
		return missing, err
	}
	defer done()
	r, err := repo.Open(ctx, be, repo.Password(t.RecoveryKey))
	if err != nil {
		return missing, err
	}
	defer r.Close()
	lock, err := r.Lock(ctx, false, 10*time.Minute)
	if err != nil {
		return missing, err
	}
	defer lock.Unlock()
	var sns []*repo.Snapshot
	for _, id := range ids {
		sn, err := r.LoadSnapshot(ctx, id)
		if errors.Is(err, backend.ErrNotFound) || errors.Is(err, repo.ErrNoSnapshot) {
			missing = append(missing, id)
			continue
		}
		if err != nil {
			return missing, err
		}
		sns = append(sns, sn)
	}
	_, err = r.KeepImmutable(ctx, sns...)
	return missing, err
}

// lockPass is run by the scheduler: ends locks and, beside it, extends the
// protection of the others.
func (s *Server) lockPass(ctx context.Context) {
	ended, err := s.store.endLocks(ctx)
	if err != nil {
		s.log.Error("end the locks of restore points", "err", err)
	}
	for _, l := range ended {
		s.appendAudit(ctx, "", "backup.unlock", fmt.Sprintf("restore point of run #%d on %s: the lock of %s has ended", l.RunID, l.TargetName, l.By), "")
	}
	if err := s.store.noteLostLocks(ctx); err != nil {
		s.log.Error("check the locked restore points", "err", err)
	}
	if !s.extending.CompareAndSwap(false, true) {
		return
	}
	s.cleanups.Add(1)
	go func() { // #nosec G118 -- background work of the scheduler
		defer s.cleanups.Done()
		defer s.extending.Store(false)
		s.keepLocked(ctx)
	}()
}

// RunLocks looks after the locked restore points until ctx ends.
func (s *Server) RunLocks(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		s.lockPass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// lockAttention lists the locked restore points that are gone or whose
// protection on immutable storage could not be extended.
func (s *Server) lockAttention(ctx context.Context, l *language, now time.Time) []Attention {
	rows, err := s.store.db.Query(ctx, `SELECT `+lockCols+` FROM snapshot_locks l LEFT JOIN storage_targets st ON st.id=l.target_id
		WHERE (l.until IS NULL OR l.until > now()) ORDER BY l.lead, l.lost_at NULLS LAST, l.extended_at NULLS FIRST`)
	if err != nil {
		s.log.Error("dashboard: read the locked restore points", "err", err)
		return nil
	}
	list, err := pgx.CollectRows(rows, scanLock)
	if err != nil {
		s.log.Error("dashboard: read the locked restore points", "err", err)
		return nil
	}
	var out []Attention
	var last int64
	targets := map[int64]*Target{}
	for _, x := range list {
		if x.Lead == last {
			continue
		}
		last = x.Lead
		title, link := l.T("Locked restore point of run #%d", x.RunID), fmt.Sprintf("/runs/%d", x.RunID)
		if x.LostAt != nil {
			out = append(out, Attention{Severity: "failed", Title: title, Detail: l.T("it is no longer on the storage %s although it was locked", x.TargetName), Link: link})
			continue
		}
		t := targets[x.TargetID]
		if t == nil {
			got, err := s.store.GetTarget(ctx, x.TargetID)
			if err != nil {
				continue
			}
			t = &got
			targets[x.TargetID] = t
		}
		since := x.At
		if x.ExtendedAt != nil {
			since = *x.ExtendedAt
		}
		if !t.Immutable() || now.Sub(since) < lockExtendLate {
			continue
		}
		detail := l.T("the console does not reach the storage %s, so only the runs of its job extend its protection there", x.TargetName)
		if vmDeleteRefusal(*t) == "" {
			detail = l.T("its protection on %s could not be extended since %s: %s", x.TargetName, dayMonthText(l, since, false), x.ExtendErr)
		}
		out = append(out, Attention{Severity: "warning", Title: title, Detail: detail, Link: link})
	}
	return out
}

// ---- pages

// handleRunLock serves POST /runs/{id}/lock.
func (s *Server) handleRunLock(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/runs/%d", id)
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	reason := strings.Join(strings.Fields(r.FormValue("reason")), " ")
	if reason == "" {
		redirectErr(w, r, back, errors.New("say why the restore point is locked"))
		return
	}
	var until *time.Time
	if v := strings.TrimSpace(r.FormValue("until")); v != "" {
		d, err := time.ParseInLocation("2006-01-02", v, time.Local)
		if err != nil {
			redirectErr(w, r, back, errLockUntil)
			return
		}
		d = d.AddDate(0, 0, 1) // until the end of that day
		until = &d
	}
	n, err := s.store.lockRun(r.Context(), run, user, clip(reason, maxLockReason), until)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	end := "until it is unlocked"
	if until != nil {
		end = "until " + until.Add(-time.Second).Format("2006-01-02")
	}
	s.audit(r, "backup.lock", "restore point of run #%d (%d snapshots) %s: %s", id, n, end, clip(reason, maxLockReason))
	redirectMsg(w, r, back, "The restore point is locked: nothing removes it until it is unlocked.")
}

type unlockRequest struct {
	Lead int64 `json:"lead"`
}

// handleRunUnlock serves POST /runs/{id}/unlock: like deleting backups it needs
// the right to manage storage, a confirmation and with four-eyes approval a
// second user, for after it the retention may remove the restore point.
func (s *Server) handleRunUnlock(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/runs/%d", id)
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	l, err := s.store.runLock(r.Context(), run)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if l == nil {
		redirectErr(w, r, back, errors.New("this restore point is not locked"))
		return
	}
	if err := s.confirmIdentity(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if s.needsApproval(w, r, back, "backup.unlock", id, fmt.Sprintf("#%d, %s", id, l.Reason), unlockRequest{l.Lead}) {
		return
	}
	if _, err := s.store.unlock(r.Context(), l.Lead); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "backup.unlock", "restore point of run #%d, locked by %s: %s", id, l.By, l.Reason)
	redirectMsg(w, r, back, "The restore point is unlocked; the retention of its job counts for it again.")
}

func (s *Server) executeUnlock(ctx context.Context, a Approval) error {
	var p unlockRequest
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	_, err := s.store.unlock(ctx, p.Lead)
	if errors.Is(err, ErrNotFound) {
		return errors.New("this restore point is not locked")
	}
	return err
}
