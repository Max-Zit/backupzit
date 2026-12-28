package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
)

// Job chains: a job with a SchedChain schedule starts when another job's
// backup has finished (by default only when it succeeded), e.g. first the
// database, then the file server.

// chainKinds are the runs that start the jobs chained after their job (SQL
// log backups every few minutes do not).
var chainKinds = map[string]bool{api.KindBackup: true, api.KindImageBackup: true, api.KindVMBackup: true,
	api.KindSystemBackup: true, api.KindSQLBackup: true, api.KindCopy: true}

// checkChain refuses a chain to a missing job, to the job itself or one that
// would loop back to it, also through copy jobs that run after each backup
// of their source job (C13).
func (s *Store) checkChain(ctx context.Context, jobID, after int64) error {
	if after == jobID && jobID != 0 {
		return errors.New("a job cannot run after itself")
	}
	cur := after
	for i := 0; i < 50; i++ {
		j, err := s.GetJob(ctx, cur)
		if err != nil {
			if i == 0 {
				return errors.New("the job to run after does not exist")
			}
			return nil
		}
		sc, err := ParseSchedule(j.Schedule)
		switch {
		case err == nil && sc.Kind == SchedChain:
			cur = sc.AfterJob
		case err == nil && sc.Kind == SchedAfter && j.SourceJobID != nil:
			cur = *j.SourceJobID
		default:
			return nil
		}
		if cur == jobID && jobID != 0 {
			return errors.New("the chain of jobs would run in a circle")
		}
	}
	return errors.New("the chain of jobs is too long")
}

// QueueChainAfter queues the jobs chained after a job whose run finished
// (ok: it succeeded or finished with warnings).
func (s *Store) QueueChainAfter(ctx context.Context, jobID int64, ok bool) ([]int64, error) {
	return s.queueChain(ctx, jobID, func(sc Schedule) bool { return ok || sc.AfterAny })
}

// queueChain queues the jobs chained after jobID whose chain want accepts.
func (s *Store) queueChain(ctx context.Context, jobID int64, want func(Schedule) bool) ([]int64, error) {
	rows, err := s.db.Query(ctx, `SELECT id, schedule FROM jobs WHERE enabled AND schedule LIKE '%"kind":"chain"%'`)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id    int64
		sched string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.sched); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil { // a list cut short would lose the rest of the chain
		return nil, err
	}
	// The chain is decided once (chained=true): one job that cannot be
	// queued does not keep the others from running; each error is
	// reported (0.71 S15).
	var queued []int64
	var errs []error
	for _, c := range cands {
		sc, err := ParseSchedule(c.sched)
		if err != nil || sc.Kind != SchedChain || sc.AfterJob != jobID || !want(sc) {
			continue
		}
		if v, _ := ctx.Value(agentStartedKey{}).(bool); v && s.startedLately(ctx, c.id) {
			slog.Info("chained job not started again: the job before it was started by its agent, and this one ran within the last hour", "job", c.id)
			continue
		}
		rid, err := s.QueueBackup(ctx, c.id, "after-job")
		if errors.Is(err, ErrRunActive) {
			s.noteStuckFollower(ctx, c.id)
			continue
		}
		if err != nil {
			s.noteFollowerMiss(ctx, c.id, missQueue)
			errs = append(errs, fmt.Errorf("chained job %d: %w", c.id, err))
			continue
		}
		queued = append(queued, rid)
	}
	return queued, errors.Join(errs...)
}

// agentStartedKey marks the chain of a backup its agent started itself
// ("Back up now" in the tray). An agent may do that as often as it likes for
// its own jobs; a chained job of another agent must not run each time, or
// its retention would soon hold only backups of the last minutes (0.82).
type agentStartedKey struct{}

// startedLately tells whether a job was started within the last hour.
func (s *Store) startedLately(ctx context.Context, jobID int64) bool {
	var lately bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE job_id=$1 AND kind = ANY($2) AND queued_at > now() - interval '1 hour')`,
		jobID, scheduledKinds).Scan(&lately)
	return lately || err != nil
}

// noChainKey marks a context whose queued backup does not start the jobs
// chained after its job (#165).
type noChainKey struct{}

// withoutChain is ctx for queueing a backup that runs its job only: the
// jobs chained after it are not started when it finishes ("Run this job
// only"; copies after each backup and replicas still follow).
func withoutChain(ctx context.Context) context.Context {
	return context.WithValue(ctx, noChainKey{}, true)
}

// QueueBackupOnly queues a backup of a job whose chained jobs do not
// follow it (#165).
func (s *Store) QueueBackupOnly(ctx context.Context, jobID int64, trigger string) (int64, error) {
	return s.QueueBackup(withoutChain(ctx), jobID, trigger)
}

// markNoChain records on the first run of a start queued withoutChain that
// it does not start the chained jobs, in the transaction that queues it.
//
// It also records a start on the computer itself (agentStartedKey): the copies
// and chained jobs that follow stay marked with it.
func markNoChain(ctx context.Context, tx pgx.Tx, runID int64) error {
	noChain, _ := ctx.Value(noChainKey{}).(bool)
	local, _ := ctx.Value(agentStartedKey{}).(bool)
	_, err := tx.Exec(ctx, `UPDATE runs SET no_chain=no_chain OR $2, local_start=local_start OR $3 OR trigger=$4 WHERE id=$1 AND ($2 OR $3 OR trigger=$4)`,
		runID, noChain, local, localTrigger)
	return err
}

// withLocalStart is ctx for queueing what follows a run: marked when a start
// on a computer began it. When that cannot be read, it counts as one.
func (s *Store) withLocalStart(ctx context.Context, runID int64) context.Context {
	var local bool
	if err := s.db.QueryRow(ctx, `SELECT COALESCE(bool_or(local_start OR trigger=$2), true) FROM runs WHERE id=$1 OR id=(SELECT batch FROM runs WHERE id=$1)`, runID, localTrigger).Scan(&local); err == nil && !local {
		return ctx
	}
	return context.WithValue(ctx, agentStartedKey{}, true)
}

// runNoChain reports a run started with "Run this job only" (for a split
// start: its first run, the batch). An error means it could not be told:
// the chained jobs are not started then (F7).
func (s *Store) runNoChain(ctx context.Context, runID int64) (bool, error) {
	var v bool
	if err := s.db.QueryRow(ctx, `SELECT no_chain FROM runs WHERE id=$1`, runID).Scan(&v); err != nil {
		return false, fmt.Errorf("read whether run %d was started with \"Run this job only\": %w", runID, err)
	}
	return v, nil
}

// chainUndecidedNote is added to a run whose chained jobs were not started
// because runNoChain failed.
const chainUndecidedNote = `The jobs chained after this job were not started: whether this backup was started with "Run this job only" could not be read`

// noteChainUndecided adds chainUndecidedNote to the run's message (best
// effort: the database just failed) and returns err for the log.
func (s *Store) noteChainUndecided(ctx context.Context, runID int64, err error) error {
	_, _ = s.db.Exec(ctx, `UPDATE runs SET message=CASE WHEN message='' THEN $2 ELSE message || ' — ' || $2 END WHERE id=$1`, runID, chainUndecidedNote)
	return err
}

// chainedAfterEnabled counts the enabled jobs chained after jobID: the ones
// a backup of it starts.
func (s *Store) chainedAfterEnabled(ctx context.Context, jobID int64) int {
	jobs, err := s.ListJobs(ctx)
	if err != nil {
		return 0
	}
	n := 0
	for _, j := range jobs {
		if sc, err := ParseSchedule(j.Schedule); err == nil && j.Enabled && sc.Kind == SchedChain && sc.AfterJob == jobID {
			n++
		}
	}
	return n
}

// chainAfterRun starts the jobs chained after a finished run's job.
func (s *Server) chainAfterRun(ctx context.Context, runID int64) {
	ids, err := s.store.chainAfterRun(ctx, runID)
	if err != nil {
		s.log.Error("queue chained jobs", "run", runID, "err", err)
	}
	if len(ids) > 0 { // also those queued before another one failed
		s.log.Info("chained jobs queued", "after_run", runID, "runs", ids)
	}
}

// chainAfterRun queues the jobs chained after the job of a finished run.
// Also runs the console ends itself (the time limit, a run that could not
// be handed out) trigger the chains that follow failures (L-14).
func (s *Store) chainAfterRun(ctx context.Context, runID int64) ([]int64, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil || run.JobID == nil || !chainKinds[run.Kind] || run.Status == api.StatusCancelled {
		return nil, nil
	}
	ctx = s.withLocalStart(ctx, run.ID)
	ok := run.Status == api.StatusSuccess || run.Status == api.StatusWarning
	if run.Batch == nil {
		// Once per run: the console may end a run (stale agent) and the agent
		// still report it later; the chain was decided the first time (a
		// late success adds the success-only chains: chainAfterLateSuccess).
		ct, err := s.db.Exec(ctx, `UPDATE runs SET chained=true WHERE id=$1 AND NOT chained`, run.ID)
		if err != nil {
			return nil, err
		}
		if ct.RowsAffected() == 0 {
			return nil, nil
		}
	}
	if run.Batch != nil {
		// A backup split over several proxies: the chain follows once, after
		// the last part, and as a success only if every part succeeded. The
		// claim on the first run decides who queues it.
		var allOK, anyOK, cancelled bool
		err := s.db.QueryRow(ctx, `UPDATE runs SET chained=true WHERE id=$1 AND NOT chained
			AND NOT EXISTS (SELECT 1 FROM runs o WHERE o.batch=$1 AND o.status IN ('queued','running'))
			RETURNING (SELECT bool_and(o.status IN ('success','warning')) FROM runs o WHERE o.batch=$1),
				(SELECT bool_or(o.status IN ('success','warning')) FROM runs o WHERE o.batch=$1),
				(SELECT bool_or(o.status='cancelled') FROM runs o WHERE o.batch=$1)`, *run.Batch).Scan(&allOK, &anyOK, &cancelled)
		if errors.Is(err, pgx.ErrNoRows) || cancelled {
			return nil, nil // parts still run, already decided, or one was cancelled
		}
		if err != nil {
			return nil, err
		}
		ok = allOK
		// "After each backup" copies follow once too, when a part has a
		// backup to copy (also when the console ended the last part). A copy
		// that cannot be queued does not stop the chain (decided now, once).
		if anyOK && isBackupKind(run.Kind) {
			// Not readable: the copies follow without their chains, as
			// after a backup in one run (0.77 F4).
			noChain, err := s.runNoChain(ctx, *run.Batch)
			cctx := ctx
			if err != nil || noChain {
				cctx = withoutChain(ctx) // the copies do not start their chains either
			}
			_, cerr := s.QueueCopiesAfter(cctx, *run.JobID)
			if err != nil {
				return nil, errors.Join(s.noteChainUndecided(ctx, *run.Batch, err), cerr)
			}
			if noChain {
				return nil, cerr
			}
			queued, err := s.QueueChainAfter(ctx, *run.JobID, ok)
			return queued, errors.Join(cerr, err)
		}
		if noChain, err := s.runNoChain(ctx, *run.Batch); err != nil {
			return nil, s.noteChainUndecided(ctx, *run.Batch, err)
		} else if noChain {
			return nil, nil
		}
	} else if noChain, err := s.runNoChain(ctx, run.ID); err != nil {
		return nil, s.noteChainUndecided(ctx, run.ID, err)
	} else if noChain {
		return nil, nil // "Run this job only" (#165)
	}
	if !ok && run.Trigger == localTrigger {
		// The limit for backups started on the computer counts the good ones
		// only: with failed ones it could start other jobs without end.
		return nil, nil
	}
	return s.QueueChainAfter(ctx, *run.JobID, ok)
}

// chainAfterLateSuccess starts the success-only chained jobs of a run that
// the console had failed as stale (its agent did not poll for minutes) and
// whose agent then reported success after all (MED 10). The chain was
// decided at the stale fail as after a failure: the jobs that also follow a
// failure have run then; the ones that follow only a success follow now.
// A split start is decided once for all its parts and is left as it is.
func (s *Store) chainAfterLateSuccess(ctx context.Context, runID int64) ([]int64, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil || run.JobID == nil || !chainKinds[run.Kind] || run.Batch != nil ||
		(run.Status != api.StatusSuccess && run.Status != api.StatusWarning) {
		return nil, nil
	}
	if noChain, err := s.runNoChain(ctx, run.ID); err != nil {
		return nil, s.noteChainUndecided(ctx, run.ID, err)
	} else if noChain {
		return nil, nil
	}
	return s.queueChain(s.withLocalStart(ctx, run.ID), *run.JobID, func(sc Schedule) bool { return !sc.AfterAny })
}

// chainTargets are the jobs a job can run after (not itself).
func chainTargets(jobs []Job, self int64) []Job {
	var out []Job
	for _, j := range jobs {
		if j.ID != self && !strings.EqualFold(j.Kind, "") {
			out = append(out, j)
		}
	}
	return out
}

// jobWindowClosedTmpl is an SQL condition on jobs j: the job has a backup
// window, and it is closed at the hour $H.
const jobWindowClosedTmpl = `(COALESCE((j.options->>'window')::boolean, false)
	AND NOT (CASE WHEN COALESCE((j.options->>'window_from')::int,0) < COALESCE((j.options->>'window_to')::int,0)
		THEN $H >= COALESCE((j.options->>'window_from')::int,0) AND $H < COALESCE((j.options->>'window_to')::int,0)
		ELSE $H >= COALESCE((j.options->>'window_from')::int,0) OR $H < COALESCE((j.options->>'window_to')::int,0) END))`

// windowClosedTmpl is an SQL condition on runs r joined with jobs j: the
// run waits for its job's backup window (scheduled and chained runs and the
// repeats of cut-off backups (0.78 F1) only; $H stands for the parameter
// with the console's current hour). The window
// is for the job's backups and copies (MED 9): SQL log backups keep
// point-in-time restore going all day, a replica follows its backup, and
// restore tests and data checks are queued while the window is open
// instead; none of them waits for the window or is cancelled by it.
const windowClosedTmpl = `(r.trigger IN ('schedule','after-job','after-backup','catch-up')
	AND r.kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup','copy') AND ` + jobWindowClosedTmpl + `)`

// expireWindowRuns cancels scheduled and chained backups and copies that
// could not start within their job's backup window (queued over a minute
// ago, window closed now), so they do not start during working hours. The
// repeat of a cut-off backup (catch-up) is not cancelled: it is queued
// whenever the backup was cut off, also outside the window, and waits for
// the window to open instead (X3); cancelling it would send a notice of a
// missed window for a job that missed nothing.
func (s *Store) expireWindowRuns(ctx context.Context, now time.Time) ([]int64, error) {
	rows, err := s.db.Query(ctx, `UPDATE runs r SET status='cancelled', finished_at=now(), notified=true,
		message=format('Not started: the backup window %s:00–%s:00 closed', lpad(COALESCE(j.options->>'window_from','0'),2,'0'), lpad(COALESCE(j.options->>'window_to','0'),2,'0'))
		FROM jobs j WHERE j.id=r.job_id AND r.status='queued' AND r.queued_at < $2 AND r.trigger<>'catch-up' AND `+windowClosed(1)+`
		RETURNING r.job_id`,
		now.Hour(), now.Add(-time.Minute))
	if err != nil {
		return nil, err
	}
	// The runs' own notices stay off (notified): one notice per job goes
	// out instead (scheduleMissAlerts, B2).
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// windowClosed is windowClosedTmpl with the hour as parameter $n.
func windowClosed(n int) string {
	return strings.ReplaceAll(windowClosedTmpl, "$H", fmt.Sprintf("$%d", n))
}

// jobWindowClosed is jobWindowClosedTmpl with the hour as parameter $n.
func jobWindowClosed(n int) string {
	return strings.ReplaceAll(jobWindowClosedTmpl, "$H", fmt.Sprintf("$%d", n))
}

// afterJob is the job a chained job runs after (nil if none).
func (s *Server) afterJob(ctx context.Context, j Job) *Job {
	sc, err := ParseSchedule(j.Schedule)
	if err != nil || sc.Kind != SchedChain {
		return nil
	}
	a, err := s.store.GetJob(ctx, sc.AfterJob)
	if err != nil {
		return nil
	}
	return &a
}

// afterJobGone reports a chained job whose job to run after no longer
// exists (deleted, or removed with its agent): it never starts again, which
// the job page and Needs attention say instead of nothing (LOW 2).
func (s *Server) afterJobGone(ctx context.Context, j Job) bool {
	sc, err := ParseSchedule(j.Schedule)
	if err != nil || sc.Kind != SchedChain {
		return false
	}
	_, err = s.store.GetJob(ctx, sc.AfterJob)
	return errors.Is(err, ErrNotFound)
}

// chainedAfter counts the jobs chained after jobID.
func (s *Store) chainedAfter(ctx context.Context, jobID int64) int {
	jobs, err := s.ListJobs(ctx)
	if err != nil {
		return 0
	}
	n := 0
	for _, j := range jobs {
		if sc, err := ParseSchedule(j.Schedule); err == nil && sc.Kind == SchedChain && sc.AfterJob == jobID {
			n++
		}
	}
	return n
}
