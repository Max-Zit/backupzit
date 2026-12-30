package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// Recovering what an interrupted files backup uploaded (#151). A files or
// NAS backup that failed or was cancelled before its snapshot leaves its
// finished folders on the storage, and since 0.73 a recover note naming
// them. Its run page offers "Recover what was uploaded": a recover run on
// the backup's agent adds those folders as one restore point (trigger
// "recovered", shown with a badge), under their real paths. Or the offer is
// dismissed: the agent removes the note, so that prune frees the data. Prune
// keeps what a note names for repo.RecoverGrace anyway, so the offer ends
// after that.
//
// Recovering only adds a restore point (from data already on the storage,
// nothing is deleted or overwritten): it needs the permission to run
// backups, like a backup, and no four-eyes approval or second sign-in.
// Dismissing gives up data at most a week before prune would anyway, from
// a backup that has no restore point: the jobs permission, like a repair,
// without four-eyes approval (deleting restore points needs it because they
// are kept for as long as retention says).

// minRecoverVersion is the first agent that recovers from the console.
const minRecoverVersion = "0.73.0"

// recoverDismissFlag in the paths of a recover run: dismiss the offer.
const recoverDismissFlag = "dismiss"

var errRecoverDismissHold = errors.New("Retention of a job on this storage is paused after a suspicious backup: resume it before dismissing the recovery, or recover the backup instead.")

// recoverOffer is what the run page shows about recovering an interrupted
// files backup.
type recoverOffer struct {
	// State: "" offered, "recovered" or "dismissed".
	State string
	// Point is the restore point the recovery added; Pending a recover run
	// queued or running.
	Point, Pending int64
	// Noted is how many finished folders the agent's note names (-1: not
	// reported: an older agent, or the agent stopped before it could say).
	Noted int
	// Until: prune keeps the data until about then.
	Until time.Time
	// Expired: past Until, the data may be gone.
	Expired bool
	// AgentOld is the version of an agent too old to recover.
	AgentOld string
}

// CanStart tells whether the buttons are shown.
func (o *recoverOffer) CanStart() bool {
	return o.State == "" && o.Pending == 0 && !o.Expired && o.AgentOld == ""
}

// recoverable tells whether run is an interrupted files backup whose data
// can be recovered from the console.
func (s *Server) recoverable(ctx context.Context, run Run) bool {
	if run.Kind != api.KindBackup || (run.Status != api.StatusFailed && run.Status != api.StatusCancelled) ||
		run.SnapshotID != "" || run.JobID == nil || run.TargetID == nil || run.RepoURL == "" || run.AgentRemoved ||
		run.FinishedAt == nil || run.Trigger == "recovered" || run.Trigger == "imported" {
		return false
	}
	// Rotating USB disks: the disk connected now may be another one.
	if strings.HasPrefix(run.RepoURL, "usb://") {
		return false
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	return err == nil && (j.Kind == JobFiles || j.Kind == JobNAS)
}

// recoverOffer is what the run page of run offers (nil: nothing).
func (s *Server) recoverOffer(ctx context.Context, run Run) *recoverOffer {
	if !s.recoverable(ctx, run) {
		return nil
	}
	o := &recoverOffer{Noted: -1, Until: run.FinishedAt.Add(repo.RecoverGrace)}
	if err := s.store.db.QueryRow(ctx, `SELECT f.recover_state,
			COALESCE((SELECT max(p.id) FROM runs p WHERE p.recover_of=f.id AND p.trigger='recovered'), 0),
			COALESCE((SELECT max(q.id) FROM runs q WHERE q.recover_of=f.id AND q.kind='recover' AND q.status IN ('queued','running')), 0)
		FROM runs f WHERE f.id=$1`, run.ID).Scan(&o.State, &o.Point, &o.Pending); err != nil {
		return nil
	}
	if len(run.Details) > 0 {
		var d struct {
			NotedFolders *int `json:"noted_folders"`
		}
		if json.Unmarshal(run.Details, &d) == nil && d.NotedFolders != nil {
			o.Noted = *d.NotedFolders
		}
	}
	if o.State == "" && o.Noted == 0 {
		return nil // the agent says nothing finished: nothing to offer
	}
	o.Expired = time.Now().After(o.Until)
	if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && agentOlder(a, minRecoverVersion) {
		o.AgentOld = a.Version
	}
	return o
}

// recoverOf is the interrupted backup a recover run works on (0: none).
func (s *Store) recoverOf(ctx context.Context, runID int64) int64 {
	var of *int64
	if err := s.db.QueryRow(ctx, `SELECT recover_of FROM runs WHERE id=$1`, runID).Scan(&of); err != nil || of == nil {
		return 0
	}
	return *of
}

// queueRecover queues a recover run of the interrupted backup run, unless
// one is queued or running (pgx.ErrNoRows). The interrupted run's row is
// locked first, so that two clicks at once cannot both find none queued
// and both insert (0.73 review L6): the second waits, and its check then
// sees the first one's run.
func (s *Store) queueRecover(ctx context.Context, run Run, dismiss bool) (int64, error) {
	paths := []string{}
	if dismiss {
		paths = []string{recoverDismissFlag}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked int64
	if err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE id=$1 FOR UPDATE`, run.ID).Scan(&locked); err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, paths, recover_of, notified, chat_notified)
		SELECT $1,$2,'recover','manual',$3,$4,$5,$6,true,true
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE kind='recover' AND recover_of=$6 AND status IN ('queued','running'))
		RETURNING id`, run.AgentID, *run.JobID, run.RepoURL, *run.TargetID, paths, run.ID).Scan(&id); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

// handleRecover serves POST /runs/{id}/recover and, with dismiss,
// POST /runs/{id}/recover-dismiss.
func (s *Server) handleRecover(dismiss bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, _ string) {
		id, _ := pathID(r)
		back := fmt.Sprintf("/runs/%d", id)
		run, err := s.store.GetRun(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		o := s.recoverOffer(r.Context(), run)
		switch {
		case o == nil:
			redirectErr(w, r, back, errors.New("only a files backup that failed or was cancelled before its restore point can be recovered"))
			return
		case o.State == "recovered":
			redirectErr(w, r, back, errors.New("this backup was recovered already"))
			return
		case o.State == "dismissed":
			redirectErr(w, r, back, errors.New("the recovery of this backup was dismissed"))
			return
		case o.Pending != 0:
			redirectErr(w, r, back, errors.New("a recovery of this backup is already queued"))
			return
		case o.AgentOld != "":
			redirectErr(w, r, back, fmt.Errorf("the agent on %s (%s) cannot recover backups from the console yet; update it to %s or newer", run.Hostname, o.AgentOld, minRecoverVersion))
			return
		case o.Expired && !dismiss:
			redirectErr(w, r, back, errors.New("this backup ended more than 7 days ago: a prune may have removed what it uploaded"))
			return
		case dismiss && s.store.repoRetentionHold(r.Context(), *run.TargetID, run.RepoURL):
			// Like a repair that removes backups: while retention is paused
			// after a suspicious backup, nothing on the storage is given up
			// (0.73 review L7).
			redirectErr(w, r, back, errRecoverDismissHold)
			return
		}
		rid, err := s.store.queueRecover(r.Context(), run, dismiss)
		if errors.Is(err, pgx.ErrNoRows) {
			redirectErr(w, r, back, errors.New("a recovery of this backup is already queued"))
			return
		}
		if err != nil {
			s.serverError(w, err)
			return
		}
		if dismiss {
			s.audit(r, "run.recover-dismiss", "run %d for backup run %d", rid, id)
			redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Queued: the agent removes the recover note, and the next prune frees what the backup left.")
			return
		}
		s.audit(r, "run.recover", "run %d for backup run %d", rid, id)
		redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Recovery queued: the agent adds the folders the backup finished as a new restore point.")
	}
}

// finishRecover records what a recover run did: the restore point it added
// (a backup run of the job with trigger "recovered", listed just before the
// interrupted backup, so that the job's latest result stays that failure),
// or the dismissed offer.
func (s *Store) finishRecover(ctx context.Context, run Run, res api.RunResult) error {
	of := s.recoverOf(ctx, run.ID)
	if of == 0 || res.Status == api.StatusFailed {
		return nil
	}
	if slices.Contains(run.Paths, recoverDismissFlag) {
		_, err := s.db.Exec(ctx, `UPDATE runs SET recover_state='dismissed' WHERE id=$1 AND recover_state=''`, of)
		return err
	}
	if res.SnapshotID == "" {
		return nil
	}
	if _, err := repo.ParseID(res.SnapshotID); err != nil {
		return fmt.Errorf("recover run %d: invalid snapshot id", run.ID)
	}
	capResult(&res) // bounded as in the run itself
	var stats any
	if len(res.Stats) > 0 {
		stats = res.Stats
	}
	errs := res.Errors
	if errs == nil {
		errs = []string{}
	}
	msg := fmt.Sprintf("Recovered from interrupted backup #%d by run #%d: only the folders it had finished.", of, run.ID)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, status, trigger, repo_url, target_id, paths, snapshot_id,
			queued_at, started_at, finished_at, stats, errors, message, recover_of, notified, chat_notified, source_kind, source_ref)
		SELECT f.agent_id, f.job_id, 'backup', 'warning', 'recovered', f.repo_url, f.target_id, f.paths, $2,
			f.queued_at - interval '1 millisecond', f.started_at, f.finished_at, $3, $4, $5, f.id, true, true, f.source_kind, f.source_ref
		FROM runs f WHERE f.id=$1
		AND NOT EXISTS (SELECT 1 FROM runs o WHERE o.snapshot_id=$2 AND o.repo_url=f.repo_url AND o.target_id IS NOT DISTINCT FROM f.target_id)`,
		of, res.SnapshotID, stats, errs, msg); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET recover_state='recovered' WHERE id=$1`, of); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// recoverRunPage is what the page of a recover run shows.
type recoverRunPage struct {
	Of, Point int64
	Dismiss   bool
	Details   api.RecoverDetails
}

// recoverRunData is the page data of a recover run (nil for other runs).
func (s *Server) recoverRunData(ctx context.Context, run Run) *recoverRunPage {
	if run.Kind != api.KindRecover {
		return nil
	}
	p := &recoverRunPage{Of: s.store.recoverOf(ctx, run.ID), Dismiss: slices.Contains(run.Paths, recoverDismissFlag)}
	if len(run.Details) > 0 {
		_ = json.Unmarshal(run.Details, &p.Details)
	}
	if p.Of != 0 && !p.Dismiss {
		_ = s.store.db.QueryRow(ctx, `SELECT COALESCE(max(id), 0) FROM runs WHERE recover_of=$1 AND trigger='recovered'`, p.Of).Scan(&p.Point)
	}
	return p
}
