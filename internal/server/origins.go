package server

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// localTrigger marks a backup started on the computer itself ("Back up now"
// of its tray app).
const localTrigger = "agent"

// jobOrigins are the console's records of a job's backups, the newest first
// and at most api.MaxOrigins (and api.MaxLogOrigins), also of those removed from this storage already:
// a copy job may still hold them. Backups found on storage are not the job's.
//
// Log backups, which can come every few minutes, have places of their own: they
// must not push out the full backups of a year.
func (s *Store) jobOrigins(ctx context.Context, jobID int64) ([]repo.Origin, error) {
	return s.originsWhere(ctx, "job_id=$1", jobID)
}

// goneJobOrigins is jobOrigins for a job that was deleted, also with its agent:
// its runs keep its number.
func (s *Store) goneJobOrigins(ctx context.Context, jobID int64) ([]repo.Origin, error) {
	return s.originsWhere(ctx, "job_id IS NULL AND job_ref=$1", jobID)
}

// maxLocalOrigins are the places of the backups started on the computer. They
// have their own, like the log backups: a computer somebody took over makes
// as many records as it may, and must not push out those of the good backups.
const maxLocalOrigins = 1000

func (s *Store) originsWhere(ctx context.Context, where string, jobID int64) ([]repo.Origin, error) {
	const sel = `(SELECT id, snapshot_id, floor(extract(epoch FROM COALESCE(started_at, queued_at)))::bigint AS from_s,
			ceil(extract(epoch FROM COALESCE(finished_at, now())))::bigint AS to_s, trigger=$2 AS local, trigger='recovered' AS recovered
		FROM runs WHERE `
	rows, err := s.db.Query(ctx, `SELECT snapshot_id, from_s, to_s, local, recovered FROM (`+ // #nosec G202 -- where is one of two constants
		sel+where+` AND snapshot_id<>'' AND trigger NOT IN ('imported', $2)
			AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup') ORDER BY id DESC LIMIT $3)
		UNION ALL `+sel+where+` AND snapshot_id<>'' AND trigger=$2
			AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup') ORDER BY id DESC LIMIT $5)
		UNION ALL `+sel+where+` AND snapshot_id<>'' AND trigger<>'imported'
			AND kind='sql-log' ORDER BY id DESC LIMIT $4)) o ORDER BY id DESC`, jobID, localTrigger, api.MaxOrigins-maxLocalOrigins, api.MaxLogOrigins, maxLocalOrigins)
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
	var source *int64
	j, err := s.GetJob(ctx, id)
	if errors.Is(err, ErrNotFound) {
		// Removed with its agent, whose backups are being cleaned up now.
		err = s.db.QueryRow(ctx, `SELECT (j->'job'->>'source_job_id')::bigint FROM agents,
				jsonb_array_elements(CASE WHEN jsonb_typeof(removed_jobs)='array' THEN removed_jobs ELSE '[]'::jsonb END) j
			WHERE removed_jobs IS NOT NULL AND (j->'job'->>'id')::bigint=$1 ORDER BY agents.id DESC LIMIT 1`, id).Scan(&source)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
	} else if err == nil && j.Kind == JobCopy {
		source = j.SourceJobID
	}
	if err != nil {
		return nil, err
	}
	isCopy := source != nil
	if isCopy {
		id = *source
	}
	list, err := s.jobOrigins(ctx, id)
	if err == nil && len(list) == 0 {
		list, err = s.goneJobOrigins(ctx, id)
	}
	if err != nil || len(list) == 0 {
		return nil, err
	}
	o := repo.NewOrigins(list)
	if isCopy {
		o = o.Copies()
	}
	return o, nil
}
