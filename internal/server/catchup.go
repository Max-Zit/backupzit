package server

import (
	"context"
	"errors"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// Interrupted backups (#91). A backup that is due while its agent is off
// waits in the queue and starts when the agent is back. A backup that was
// cut off instead, because the machine was shut down or the agent stopped
// in the middle of it, is failed (FailStaleRuns, failOrphanedRuns), and the
// job waited for its next scheduled time. With the job's CatchUp option
// such a backup is queued once more: it starts as soon as the agent is
// back, unless the job's next scheduled backup is near anyway.

// triggerCatchUp marks the repeated backup. One that is cut off as well is
// not repeated again.
const triggerCatchUp = "catch-up"

// catchUpMargin: no repetition when the next scheduled backup is closer.
const catchUpMargin = time.Hour

// catchUpInterrupted queues the job of the interrupted run runID once more
// if the job asks for it; it returns the new run's ID (0: none).
func (s *Store) catchUpInterrupted(ctx context.Context, runID int64, now time.Time) (int64, error) {
	r, err := s.GetRun(ctx, runID)
	if err != nil || r.JobID == nil || r.Trigger == triggerCatchUp || r.Batch != nil {
		return 0, err
	}
	// A run that was stopped (by a user, or by its time limit) was not cut
	// off: the agent reports even such a run as stopped when its service
	// ends before it confirmed the stop (0.78 F1).
	if r.Status != api.StatusFailed || r.CancelReason != nil {
		return 0, nil
	}
	// Nor one started on the computer: its repeat would count as the console's
	// own backup, and a computer that keeps "breaking off" would get past the
	// limit for such backups (locallimit.go).
	if r.Trigger == localTrigger {
		return 0, nil
	}
	switch r.Kind {
	case api.KindBackup, api.KindImageBackup, api.KindVMBackup, api.KindSystemBackup, api.KindSQLBackup, api.KindCopy:
	default:
		return 0, nil
	}
	j, err := s.GetJob(ctx, *r.JobID)
	if err != nil || !j.Enabled || !j.Options.CatchUp {
		return 0, err
	}
	// A copy that runs after each backup of its source job does not start
	// while the source's retention is paused after a suspicious backup
	// (QueueCopiesAfter): its repetition must not either, or a ransomware
	// run would reach the off-site copy before someone checked the machine.
	if j.Kind == JobCopy && j.SourceJobID != nil {
		if sc, err := ParseSchedule(j.Schedule); err == nil && sc.Kind == SchedAfter {
			if src, err := s.GetJob(ctx, *j.SourceJobID); err != nil || src.RetentionHold {
				return 0, nil
			}
		}
	}
	if j.Schedule != "" {
		if next := NextRun(j.Schedule, now); !next.IsZero() && next.Sub(now) < catchUpMargin {
			return 0, nil
		}
	}
	// The repeat of "Run this job only" (#165); when that cannot be read,
	// the chained jobs do not follow either (F7).
	ctx = s.withLocalStart(ctx, r.ID)
	if noChain, err := s.runNoChain(ctx, r.ID); err != nil || noChain {
		ctx = withoutChain(ctx)
	}
	id, err := s.QueueBackup(ctx, j.ID, triggerCatchUp)
	if errors.Is(err, ErrRunActive) {
		return 0, nil // another backup of the job waits already
	}
	return id, err
}
