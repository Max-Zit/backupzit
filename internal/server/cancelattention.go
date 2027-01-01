package server

import (
	"context"
	"fmt"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// A restore test or data check that somebody cancelled, and that is overdue,
// is listed under Needs attention until one runs again (0.88): cancelling sends
// no message, and the storage stays untested meanwhile.

// cancelledCheckSQL finds the jobs whose newest run of kind $1 a user cancelled
// while none was done since $2. Data checks count by repository: another job
// may have checked it, and a young one is not due yet. $3: cloud storage is
// checked too. A run the console itself ended without a user (the hours for data
// checks were over) says nothing, nor does an interrupted one; a job without a
// backup to test is not overdue.
var cancelledCheckSQL = `SELECT j.name, t.name, r.id, r.cancel_by, r.cancel_at, r.target_id, r.repo_url FROM (
		SELECT DISTINCT ON (CASE WHEN kind='repo-check' THEN target_id || ' ' || repo_url ELSE job_id::text END) *
		FROM runs WHERE kind=$1 AND job_id IS NOT NULL AND NOT (status='cancelled' AND COALESCE(cancel_by,'')='')
		ORDER BY CASE WHEN kind='repo-check' THEN target_id || ' ' || repo_url ELSE job_id::text END, queued_at DESC, id DESC) r
	JOIN jobs j ON j.id=r.job_id JOIN storage_targets t ON t.id=r.target_id
	WHERE r.status='cancelled' AND r.cancel_by<>'' AND j.enabled
	AND ($3 OR r.kind<>'repo-check' OR t.kind NOT IN ('s3','azure'))
	AND NOT EXISTS (SELECT 1 FROM runs d WHERE d.kind=$1 AND d.status<>'cancelled' AND NOT ` + interrupted("d") + ` AND d.queued_at > $2
		AND CASE WHEN $1='repo-check' THEN d.target_id=r.target_id AND d.repo_url=r.repo_url ELSE d.job_id=r.job_id END)
	AND ($1<>'repo-check' OR EXISTS (SELECT 1 FROM runs o WHERE o.target_id=r.target_id AND o.repo_url=r.repo_url AND o.status IN ('success','warning') AND o.finished_at < $2))
	AND ($1<>'verify' OR EXISTS (SELECT 1 FROM runs b WHERE b.job_id=r.job_id AND b.kind IN ` + testedKinds + `
		AND b.status IN ('success','warning') AND b.snapshot_id<>'' AND NOT b.expired))
	ORDER BY j.name, r.id`

// cancelledCheckAttention names them; repos are the repositories (repoRunKey)
// among them.
func (s *Server) cancelledCheckAttention(ctx context.Context, l *language, now time.Time) (out []Attention, repos map[string]bool) {
	x := s.store.restoreTestSettings(ctx)
	repos = map[string]bool{}
	add := func(kind string, every time.Duration, text func(storage, by, at string) string) {
		rows, err := s.store.db.Query(ctx, cancelledCheckSQL, kind, now.Add(-every), x.CheckCloud)
		if err != nil {
			s.log.Error("dashboard: cancelled restore tests and data checks", "err", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var job, storage, by string
			var run, target int64
			var url string
			var at time.Time
			if err := rows.Scan(&job, &storage, &run, &by, &at, &target, &url); err != nil {
				s.log.Error("dashboard: cancelled restore tests and data checks", "err", err)
				return
			}
			if kind == api.KindRepoCheck {
				repos[repoRunKey(target, url)] = true
			}
			out = append(out, Attention{Severity: "warning", Title: job, Detail: text(storage, by, at.Local().Format("2006-01-02 15:04")), Link: fmt.Sprintf("/runs/%d", run)})
		}
	}
	if x.Enabled {
		add(api.KindVerify, x.interval(), func(_, by, at string) string {
			return l.T("the restore test is overdue: %s cancelled it at %s. It is queued again a day later", by, at)
		})
	}
	if every := x.repoCheckInterval(); every > 0 {
		add(api.KindRepoCheck, every, func(storage, by, at string) string {
			return l.T("the check of the stored data on %s is overdue: %s cancelled it at %s. It is queued again a day later", storage, by, at)
		})
	}
	return out, repos
}
