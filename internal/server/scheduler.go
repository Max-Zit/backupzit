package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// NextRun returns the next scheduled time after t for a stored schedule,
// or zero for manual jobs.
func NextRun(stored string, t time.Time) time.Time {
	s, err := ParseSchedule(stored)
	if err != nil {
		return time.Time{}
	}
	return s.Next(t)
}

// DescribeSchedule renders a stored schedule for humans.
func DescribeSchedule(stored string) string { return describeSchedule(languages[0], stored) }

func describeSchedule(l *language, stored string) string {
	s, err := ParseSchedule(stored)
	if err != nil {
		return l.T("invalid schedule")
	}
	return s.DescribeIn(l)
}

// nextRunText is the next scheduled run in the language's format, e.g.
// "Mon 2026-10-05 22:00" (datetime.go).
func nextRunText(l *language, stored string) string {
	t := NextRun(stored, time.Now())
	if t.IsZero() {
		return "—"
	}
	return nextRunAt(l, t)
}

// Scheduler queues scheduled backups and fails runs of vanished agents.
type Scheduler struct {
	store    *Store
	log      *slog.Logger
	interval time.Duration
	// StaleAfter is how long an agent may be silent while a run is in progress.
	StaleAfter time.Duration
	// Notifier, if set, sends alerts and daily reports on every tick.
	Notifier *Notifier
	// notifying is set while a pass of Notifier runs, notices waits for it.
	notifying atomic.Bool
	// reporting is the same for its reports.
	reporting atomic.Bool
	notices   sync.WaitGroup
	// started is when the console started: no agent could poll before
	// (FailStaleRuns).
	started time.Time
}

// clockSlack is how far a noted time may be ahead of the clock.
const clockSlack = 10 * time.Minute

func NewScheduler(store *Store, log *slog.Logger) *Scheduler {
	return &Scheduler{store: store, log: log, interval: 20 * time.Second, StaleAfter: 10 * time.Minute, started: time.Now()}
}

// Run loops until ctx is done.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	defer s.notices.Wait()
	for {
		s.Tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// notify starts the alerts and the reports next to the scheduler and to each
// other: a mail server or webhook that does not answer takes up to 20 seconds per notice,
// and new backups must not wait for a backlog of them (0.80 L3). While a
// pass runs no second one starts; what it does not send stays marked as due
// in the database and goes out with a later tick.
func (s *Scheduler) notify(ctx context.Context, now time.Time) {
	if s.Notifier == nil {
		return
	}
	s.beside(&s.notifying, func() { s.Notifier.Alerts(ctx, now) })
	s.beside(&s.reporting, func() { s.Notifier.Reports(ctx, now) })
}

func (s *Scheduler) beside(running *atomic.Bool, pass func()) {
	if !running.CompareAndSwap(false, true) {
		return
	}
	s.notices.Add(1)
	go func() {
		defer s.notices.Done()
		defer running.Store(false)
		defer func() {
			if x := recover(); x != nil {
				s.log.Error("send notices", "panic", x)
			}
		}()
		pass()
	}()
}

// Tick performs one scheduling pass.
func (s *Scheduler) Tick(ctx context.Context, now time.Time) {
	if s.store.startsHeld() {
		return // the console is about to restart for an update
	}
	defer s.notify(ctx, now)
	s.store.refreshVMware(ctx, now)
	s.store.autoLeftoverCleanup(ctx, now)
	if ids, err := s.store.FailStaleRuns(ctx, s.StaleAfter, s.started); err != nil {
		s.log.Error("fail stale runs", "err", err)
	} else if len(ids) > 0 {
		s.log.Warn("marked runs of unresponsive agents as failed", "count", len(ids))
		s.chainAfter(ctx, ids)
		for _, id := range ids {
			if rid, err := s.store.catchUpInterrupted(ctx, id, now); err != nil {
				s.log.Error("queue the interrupted backup again", "run", id, "err", err)
			} else if rid != 0 {
				s.log.Info("interrupted backup queued again", "run", id, "new", rid)
			}
		}
	}
	if ids, err := s.store.failStaleParts(ctx, time.Hour); err != nil {
		s.log.Error("fail stale parts", "err", err)
	} else if len(ids) > 0 {
		s.log.Warn("failed queued parts of proxies that went away", "count", len(ids))
		s.chainAfter(ctx, ids)
	}
	if stopped, err := s.store.enforceTimeLimits(ctx, now); err != nil {
		s.log.Error("job time limits", "err", err)
	} else {
		for _, r := range stopped {
			s.log.Warn("stopping a run over its job's time limit", "run", r.ID, "job", deref(r.JobName))
			if _, err := s.store.AppendAudit(ctx, "", "run.cancel", fmt.Sprintf("run %d stopped: over the job's time limit", r.ID), ""); err != nil {
				s.log.Error("audit log", "err", err)
			}
		}
	}
	if err := s.store.pruneAgentLogs(ctx); err != nil {
		s.log.Error("prune agent logs", "err", err)
	}
	if ids, err := s.store.expireWindowRuns(ctx, now); err != nil {
		s.log.Error("expire runs outside their backup window", "err", err)
	} else if len(ids) > 0 {
		s.log.Warn("runs not started within their backup window were cancelled", "count", len(ids))
		for _, id := range ids {
			if err := s.store.noteScheduleMiss(ctx, id, missWindow, now); err != nil {
				s.log.Error("note a missed backup window", "job", id, "err", err)
			}
		}
	}
	if names, err := s.store.RemoveStaleRecoveryAgents(ctx, now); err != nil {
		s.log.Error("remove old recovery agents", "err", err)
	} else {
		for _, n := range names {
			s.log.Info("removed recovery agent offline for a week", "host", n)
			if _, err := s.store.AppendAudit(ctx, "", "agent.delete", "recovery agent "+n+" removed automatically after a week offline", ""); err != nil {
				s.log.Error("audit log", "err", err)
			}
		}
	}

	// Agents that joined since: members of the group jobs that cover them.
	if err := s.store.syncGroups(ctx); err != nil {
		s.log.Error("group jobs", "err", err)
	}
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		s.log.Error("list jobs", "err", err)
		return
	}
	for _, j := range jobs {
		if !j.Enabled || j.Schedule == "" {
			continue
		}
		from := j.CreatedAt
		if j.LastSched != nil {
			from = *j.LastSched
		}
		// The clock was ahead once and has been set back: a start noted in
		// the future would keep the job from running until then.
		if from.After(now.Add(clockSlack)) {
			s.log.Warn("the last start of a job is in the future (the clock was changed); its schedule goes on from now", "job", j.Name, "was", from)
			if _, err := s.store.db.Exec(ctx, `UPDATE jobs SET last_scheduled_at=$2, created_at=LEAST(created_at, $2) WHERE id=$1`, j.ID, now); err != nil {
				s.log.Error("update job schedule", "job", j.ID, "err", err)
			}
			continue
		}
		next := NextRun(j.Schedule, from)
		if next.IsZero() || next.After(now) {
			continue
		}
		// An interval goes on while the backup window is closed: its start
		// waits for the window to open instead of being queued, cancelled and
		// reported as missed (C11).
		if !j.Options.inWindow(now.Hour()) && !fixedTimes(j.Schedule) {
			continue
		}
		// Advance the marker first so a missed window is not queued repeatedly.
		if _, err := s.store.db.Exec(ctx, `UPDATE jobs SET last_scheduled_at=$2 WHERE id=$1`, j.ID, now); err != nil {
			s.log.Error("update job schedule", "job", j.ID, "err", err)
			continue
		}
		id, err := s.store.QueueBackup(ctx, j.ID, "schedule")
		switch {
		case errors.Is(err, ErrRunActive):
			s.log.Warn("skipping scheduled backup, previous run still active", "job", j.Name)
			if err := s.store.noteScheduleMiss(ctx, j.ID, missSkipped, now); err != nil {
				s.log.Error("note a skipped schedule", "job", j.ID, "err", err)
			}
		case err != nil:
			s.log.Error("queue scheduled backup", "job", j.ID, "err", err)
			// The marker moved on already: without this the schedule was
			// missed with only a log line (0.70 review L7).
			if err := s.store.noteScheduleMiss(ctx, j.ID, missQueue, now); err != nil {
				s.log.Error("note a schedule that could not start", "job", j.ID, "err", err)
			}
		default:
			s.log.Info("queued scheduled backup", "job", j.Name, "run", id)
		}
	}
	if ids, err := s.store.queueDueSQLLogs(ctx, now); err != nil {
		s.log.Error("queue SQL log backups", "err", err)
	} else if len(ids) > 0 {
		s.log.Info("queued SQL log backups", "runs", ids)
	}
	// Restore tests after backups, so backups go first.
	if ids, err := s.store.queueDueRestoreTests(ctx, now); err != nil {
		s.log.Error("queue restore tests", "err", err)
	} else if len(ids) > 0 {
		s.log.Info("queued restore tests", "runs", ids)
	}
	if n, err := s.store.expireRepoChecks(ctx, now); err != nil {
		s.log.Error("cancel data checks outside their hours", "err", err)
	} else if n > 0 {
		s.log.Info("data checks not started within their hours", "runs", n)
	}
	if ids, err := s.store.queueDueRepoChecks(ctx, now); err != nil {
		s.log.Error("queue data checks", "err", err)
	} else if len(ids) > 0 {
		s.log.Info("queued checks of the stored data", "runs", ids)
	}
}

// fixedTimes tells whether a schedule names the times of its starts (they
// lie in the job's window, checkSchedule).
func fixedTimes(stored string) bool {
	sc, err := ParseSchedule(stored)
	return err == nil && (sc.Kind == SchedDaily || sc.Kind == SchedMonthly)
}

// chainAfter decides the chained jobs (and, for split starts, the copies)
// after runs the console ended itself: a single run chains once as before,
// a split start once its last part ended (L-14, L-N20, M-N3).
func (s *Scheduler) chainAfter(ctx context.Context, ids []int64) {
	for _, id := range ids {
		queued, err := s.store.chainAfterRun(ctx, id)
		if err != nil {
			s.log.Error("chain after run", "run", id, "err", err)
		}
		if len(queued) > 0 {
			s.log.Info("chained jobs queued", "after", id, "runs", queued)
		}
	}
}
