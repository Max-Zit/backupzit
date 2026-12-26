package server

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// localTrigger marks a backup started on the computer itself ("Back up now"
// of its tray app).
const localTrigger = "agent"

// jobOrigins are the console's records of a job's backups, the newest first
// and at most api.MaxOrigins, also of those removed from this storage already:
// a copy job may still hold them. Backups found on storage are not the job's.
func (s *Store) jobOrigins(ctx context.Context, jobID int64) ([]repo.Origin, error) {
	rows, err := s.db.Query(ctx, `SELECT snapshot_id, floor(extract(epoch FROM COALESCE(started_at, queued_at)))::bigint,
			ceil(extract(epoch FROM COALESCE(finished_at, now())))::bigint, trigger=$2, trigger='recovered'
		FROM runs WHERE job_id=$1 AND snapshot_id<>'' AND trigger<>'imported'
			AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup','sql-log')
		ORDER BY id DESC LIMIT $3`, jobID, localTrigger, api.MaxOrigins)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []repo.Origin
	for rows.Next() {
		var o repo.Origin
		if err := rows.Scan(&o.ID, &o.From, &o.To, &o.Local, &o.Recovered); err != nil {
			return nil, err
		}
		if o.Recovered {
			o.From, o.To = 0, math.MaxInt32
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// addOrigins tells the agent of a run what the console knows about the job's
// backups (for a copy: about those of its source).
func (s *Server) addOrigins(ctx context.Context, run *Run, j Job, ar *api.Run) error {
	id := j.ID
	if j.Kind == JobCopy {
		if j.SourceJobID == nil {
			return nil
		}
		id = *j.SourceJobID
	}
	var err error
	ar.Origins, err = s.store.jobOrigins(ctx, id)
	ar.StartedLocally = run.Trigger == localTrigger
	return err
}

// tagOrigins looks up the origins of the snapshots tagged tag ("job:N") in a
// repository; nil when the console has none.
func (s *Store) tagOrigins(ctx context.Context, tag string) (*repo.Origins, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(tag, "job:"), 10, 64)
	if err != nil {
		return nil, nil
	}
	j, err := s.GetJob(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	isCopy := j.Kind == JobCopy && j.SourceJobID != nil
	if isCopy {
		id = *j.SourceJobID
	}
	list, err := s.jobOrigins(ctx, id)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	o := repo.NewOrigins(list)
	if isCopy {
		o = o.Copies()
	}
	return o, nil
}
