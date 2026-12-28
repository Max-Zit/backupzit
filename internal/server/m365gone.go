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
)

// Accounts and sites that are no longer in Microsoft 365 (0.84): the agent
// keeps their last state in every new backup and names them. The
// administrators are told once; the job page lists them until somebody removes
// them from the backups (or they are there again).

// M365Gone is such an account (address) or site (web address).
type M365Gone struct {
	JobID     int64
	Name      string
	Since     time.Time // a backup saw it last
	NotedAt   time.Time
	RemovedAt *time.Time
	RemovedBy string
}

const maxM365Gone = 5000

func (s *Store) m365GoneList(ctx context.Context, jobID int64) ([]M365Gone, error) {
	rows, err := s.db.Query(ctx, `SELECT job_id, name, since, noted_at, removed_at, removed_by FROM m365_gone WHERE job_id=$1 ORDER BY removed_at NULLS FIRST, since DESC, name`, jobID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (g M365Gone, err error) {
		err = r.Scan(&g.JobID, &g.Name, &g.Since, &g.NotedAt, &g.RemovedAt, &g.RemovedBy)
		return g, err
	})
}

// m365Forget are the names the agent no longer carries on.
func (s *Store) m365Forget(ctx context.Context, jobID int64) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT name FROM m365_gone WHERE job_id=$1 AND removed_at IS NOT NULL ORDER BY name`, jobID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// noteM365Gone records what a finished backup said and returns the names the
// administrators have not been told yet.
func (s *Store) noteM365Gone(ctx context.Context, run Run) (untold []string, err error) {
	if run.JobID == nil || run.Kind != api.KindBackup || run.Status != api.StatusSuccess && run.Status != api.StatusWarning {
		return nil, nil
	}
	var d api.M365Details
	if len(run.Details) > 0 && json.Unmarshal(run.Details, &d) != nil {
		return nil, nil
	}
	if !d.GoneKnown { // an agent before 0.84, or no Microsoft 365 backup
		return nil, nil
	}
	names, since := []string{}, []time.Time{}
	for i, g := range d.Gone {
		if n := strings.ToLower(clip(strings.TrimSpace(g.Name), 1024)); n != "" && i < maxM365Gone {
			names, since = append(names, n), append(since, g.Since)
		}
	}
	back := []string{}
	for _, n := range d.Back {
		back = append(back, strings.ToLower(n))
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Not named any more: it is there again (or the job no longer covers it).
	// One that was removed stays on the list until the agent sees it again.
	if _, err := tx.Exec(ctx, `DELETE FROM m365_gone WHERE job_id=$1 AND (removed_at IS NULL AND NOT name = ANY($2) OR removed_at IS NOT NULL AND name = ANY($3))`,
		*run.JobID, names, back); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO m365_gone(job_id, name, since) SELECT DISTINCT ON (n) $1::bigint, n, t FROM unnest($2::text[], $3::timestamptz[]) x(n, t) ORDER BY n
		ON CONFLICT (job_id, name) DO NOTHING`, *run.JobID, names, since); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `UPDATE m365_gone SET told=true WHERE job_id=$1 AND NOT told AND removed_at IS NULL RETURNING name`, *run.JobID)
	if err != nil {
		return nil, err
	}
	if untold, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, err
	}
	return untold, tx.Commit(ctx)
}

// m365GoneAfter notes the accounts and sites a finished backup no longer
// found, and tells the administrators about new ones, once.
func (s *Server) m365GoneAfter(ctx context.Context, runID int64) {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return
	}
	names, err := s.store.noteM365Gone(ctx, run)
	if err != nil {
		s.log.Error("note the accounts that are no longer in Microsoft 365", "run", runID, "err", err)
		return
	}
	if len(names) == 0 {
		return
	}
	s.log.Info("no longer in Microsoft 365, the last state is kept", "job", *run.JobID, "names", len(names))
	s.background.Add(1)
	s.cleanups.Add(1)
	go func() { // #nosec G118 -- a mail that outlives the request on purpose
		defer s.cleanups.Done()
		defer s.background.Add(-1)
		mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		s.mailAdmins(mctx, func(l *language) (string, string) {
			list, more := names, ""
			if len(list) > 50 {
				list, more = list[:50], "\n  "+l.T("... and %d more", len(names)-50)
			}
			return "[BackupZit] " + l.T("No longer in Microsoft 365: %d accounts or sites", len(names)),
				l.T("The job %s no longer finds these in Microsoft 365. Their last state stays in every new backup until somebody removes them on the page of the job:", deref(run.JobName)) +
					"\n\n  " + strings.Join(list, "\n  ") + more + "\n\n" + fmt.Sprintf("%s/jobs/%d#m365-gone\n", s.ConsoleURL(), *run.JobID)
		})
	}()
}

// goneShown is how long the dashboard shows an account that is gone.
const goneShown = 14 * 24 * time.Hour

// goneAttention lists the jobs with accounts that disappeared lately.
func (s *Server) goneAttention(ctx context.Context, l *language, now time.Time) []Attention {
	rows, err := s.store.db.Query(ctx, `SELECT g.job_id, j.name, count(*), min(g.name) FROM m365_gone g JOIN jobs j ON j.id=g.job_id
		WHERE g.removed_at IS NULL AND g.noted_at > $1 GROUP BY 1, 2 ORDER BY 2`, now.Add(-goneShown))
	if err != nil {
		s.log.Error("dashboard: accounts no longer in Microsoft 365", "err", err)
		return nil
	}
	defer rows.Close()
	var out []Attention
	for rows.Next() {
		var id, n int64
		var job, name string
		if rows.Scan(&id, &job, &n, &name) != nil {
			return out
		}
		text := l.T("%s is no longer in Microsoft 365; its data stays in the backups", name)
		if n > 1 {
			text = l.T("%d accounts or sites are no longer in Microsoft 365; their data stays in the backups", n)
		}
		out = append(out, Attention{Severity: "warning", Title: job, Detail: text, Link: fmt.Sprintf("/jobs/%d#m365-gone", id)})
	}
	return out
}

var errM365NotGone = errors.New("this account or site is not on the list of those no longer in Microsoft 365")

func (s *Store) removeM365Gone(ctx context.Context, jobID int64, name, by string) error {
	tag, err := s.db.Exec(ctx, `UPDATE m365_gone SET removed_at=now(), removed_by=$3 WHERE job_id=$1 AND name=$2 AND removed_at IS NULL`, jobID, name, by)
	if err == nil && tag.RowsAffected() == 0 {
		return errM365NotGone
	}
	return err
}

type m365GoneRequest struct {
	Name string `json:"name"`
	By   string `json:"by"`
}

// handleM365GoneRemove serves POST /jobs/{id}/m365-gone-remove: new backups
// leave the account out, and the older ones go with the retention. As it is
// the last copy of the data, it asks like deleting backups.
func (s *Server) handleM365GoneRemove(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil || j.Kind != JobM365 {
		http.NotFound(w, r)
		return
	}
	back := fmt.Sprintf("/jobs/%d#m365-gone", id)
	name := r.FormValue("name")
	list, err := s.store.m365GoneList(r.Context(), id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	known := false
	for _, g := range list {
		known = known || g.Name == name && g.RemovedAt == nil
	}
	if !known {
		redirectErr(w, r, back, errM365NotGone)
		return
	}
	if err := s.confirmIdentity(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if s.needsApproval(w, r, back, "job.m365_remove", j.ID, j.Name+": "+m365IgnoreLabel(name), m365GoneRequest{name, user}) {
		return
	}
	if err := s.store.removeM365Gone(r.Context(), id, name, user); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "job.m365_remove", "job %d %s: %s is left out of new backups", id, j.Name, m365IgnoreLabel(name))
	redirectMsg(w, r, back, "Removed: new backups leave it out; the older ones that hold it go with the retention.")
}

func (s *Server) executeM365GoneRemove(ctx context.Context, a Approval) error {
	var p m365GoneRequest
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	return s.store.removeM365Gone(ctx, a.ObjectID, p.Name, p.By)
}
