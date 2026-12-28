package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// trayRunKinds are the runs that count as a job's backups for the tray
// app (a restore or a check is not what "last backup" means).
const trayRunKinds = `'backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log'`

// agentStatus summarises an agent's jobs for its tray app. One query reads
// the agent's jobs with the last finished run and the running state of each:
// it used to load every job of the console and ask once more for each job of
// the agent.
func (s *Server) agentStatus(ctx context.Context, agentID int64) (*api.AgentStatus, error) {
	rows, err := s.store.db.Query(ctx, `SELECT j.id, j.name, j.kind, j.enabled, j.schedule,
			COALESCE(l.status, ''), l.finished_at, COALESCE(l.message, ''),
			EXISTS (SELECT 1 FROM runs WHERE job_id=j.id AND kind IN (`+trayRunKinds+`) AND status IN ('queued','running'))
		FROM jobs j
		LEFT JOIN LATERAL (SELECT status, finished_at, message FROM runs WHERE job_id=j.id
			AND kind IN (`+trayRunKinds+`) AND status NOT IN ('queued','running')
			ORDER BY queued_at DESC LIMIT 1) l ON true
		WHERE j.agent_id=$1
		ORDER BY j.name`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	st := &api.AgentStatus{Jobs: []api.JobStatus{}, ConsoleURL: s.ConsoleURL()}
	for rows.Next() {
		var j Job
		var js api.JobStatus
		if err := rows.Scan(&j.ID, &j.Name, &j.Kind, &j.Enabled, &j.Schedule,
			&js.LastStatus, &js.LastFinished, &js.LastMessage, &js.Running); err != nil {
			return nil, err
		}
		js.ID, js.Name, js.Kind, js.Enabled, js.Schedule = j.ID, j.Name, j.Kind, j.Enabled, DescribeSchedule(j.Schedule)
		if j.Enabled {
			if t := NextRun(j.Schedule, s.clock()); !t.IsZero() {
				js.NextRun = &t
			}
		}
		st.Jobs = append(st.Jobs, js)
	}
	return st, rows.Err()
}

// handleAgentJobRun serves POST /api/agent/jobs/{id}/run: "Back up now"
// from the tray app, for the agent's own jobs only.
func (s *Server) handleAgentJobRun(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil || j.AgentID != a.ID {
		writeAPIError(w, http.StatusNotFound, "job not found")
		return
	}
	runID, err := s.store.QueueBackup(r.Context(), id, localTrigger)
	if errors.Is(err, ErrRunActive) {
		writeAPIError(w, http.StatusConflict, "this job is already queued or running")
		return
	} else if errors.Is(err, errLocalLimit) {
		limit := fmt.Sprintf("%d backups in a row", repo.LocalKept)
		if errors.Is(err, errLocalTries) {
			limit = fmt.Sprintf("%d backups within a day", maxLocalTries)
		}
		if s.store.noteLocalRefused(r.Context(), id, time.Now()) {
			s.log.Warn("backup started on the computer refused: too many in a row", "job", id, "agent", a.Hostname)
			if _, err := s.store.AppendAudit(r.Context(), "", "job.local_limit",
				fmt.Sprintf("job %d (%s): %s started on the computer %s; further ones are refused", id, j.Name, limit, a.Hostname), remoteIP(r)); err != nil {
				s.log.Error("audit a refused start", "job", id, "err", err)
			}
		}
		writeAPIError(w, http.StatusConflict, err.Error())
		return
	} else if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "could not queue the backup")
		return
	}
	s.log.Info("backup started from the agent", "job", id, "run", runID, "agent", a.Hostname)
	writeJSON(w, http.StatusOK, map[string]int64{"run_id": runID})
}
