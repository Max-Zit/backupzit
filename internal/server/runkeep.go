package server

import (
	"net/http"
	"strconv"

	"github.com/max-zit/backupzit/internal/api"
)

// handleRunKeep serves POST /api/agent/runs/{id}/keep: the agent holds the
// exclusive lock of the repository and is about to remove backups. The list it
// got with the run can be hours old (0.84): a VM may run from one of them now,
// or the retention may have been paused.
func (s *Server) handleRunKeep(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid run id")
		return
	}
	ctx := r.Context()
	run, err := s.store.GetRun(ctx, id)
	var active bool // also one the console gave up on while the agent was silent
	if err == nil {
		err = s.store.db.QueryRow(ctx, `SELECT status='running' OR status='failed' AND stale_failed FROM runs WHERE id=$1`, id).Scan(&active)
	}
	if err != nil || run.AgentID != a.ID || !active {
		// Not 404: the agent would take it for a console that does not know
		// the question. A run the console ended removes nothing any more.
		writeAPIError(w, http.StatusConflict, "this run is not running (any more)")
		return
	}
	var out api.KeepReply
	if out.KeepSnapshots, out.LockedSnapshots, err = s.store.keepLists(ctx); err != nil {
		s.log.Error("list the backups that must stay", "run", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "database error")
		return
	}
	switch {
	case run.Kind == api.KindRepoRepair && run.TargetID != nil:
		out.Hold = s.store.repoRetentionHold(ctx, *run.TargetID, run.RepoURL)
	case run.JobID != nil: // the job's own, and for a copy that of its source
		if err := s.store.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.retention_hold
			AND (j.id=$1 OR j.id=(SELECT source_job_id FROM jobs WHERE id=$1)))`, *run.JobID).Scan(&out.Hold); err != nil {
			out.Hold = true
		}
	}
	writeJSON(w, http.StatusOK, out)
}
