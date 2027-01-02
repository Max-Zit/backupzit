package server

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// handleRunReviewed serves POST /runs/{id}/reviewed: somebody looked at a
// suspicious backup whose job was deleted. The others are reviewed on the page
// of their job, where that also lets the retention go on.
func (s *Server) handleRunReviewed(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	tag, err := s.store.db.Exec(r.Context(), `UPDATE runs SET anomaly_ack=true WHERE id=$1 AND job_id IS NULL AND anomaly<>'' AND NOT anomaly_ack`, id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		http.NotFound(w, r)
		return
	}
	s.audit(r, "run.anomaly_ack", "run %d: suspicious backup of a deleted job reviewed", id)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", id), "Saved.")
}

// insertSavedJob brings back a job that was saved as JSON when its agent was
// removed. Columns it does not have yet, because an older console saved it, get
// their default: as NULL they would refuse the whole job (0.89).
func insertSavedJob(ctx context.Context, tx pgx.Tx, job string) error {
	var cols string
	if err := tx.QueryRow(ctx, `SELECT string_agg(quote_ident(column_name), ', ' ORDER BY ordinal_position) FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='jobs' AND $1::jsonb ? column_name`, job).Scan(&cols); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO jobs (`+cols+`) SELECT `+cols+` FROM jsonb_populate_record(NULL::jobs, $1::jsonb)`, job) // #nosec G202 -- names of the table's own columns, quoted by PostgreSQL
	return err
}
