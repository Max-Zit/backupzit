package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// Missed schedules (B2, 0.62). A scheduled backup that is skipped because
// the job's previous run is still active, or that is cancelled because it
// did not start within the job's backup window, was only in the console
// log: a run that hangs could keep a job from backing up for days. Each
// such job now gets one notice (email and chat, with the failure
// notifications); the next notice only after the job backed up
// successfully in between and misses again.

const settingScheduleMisses = "schedule_misses"

const (
	missSkipped = "skipped" // previous run still active
	missWindow  = "window"  // not started within the backup window
	missQueue   = "queue"   // could not be queued (0.70 review L7)
)

// scheduleMiss is the state of one job's missed schedules.
type scheduleMiss struct {
	Kind     string    `json:"kind"`
	Since    time.Time `json:"since"`
	Count    int       `json:"count"`
	Notified bool      `json:"notified,omitempty"`
	// MailPending: the chat notice went out but the email failed; it is
	// tried again on the next pass (0.78 F1).
	MailPending bool `json:"mail_pending,omitempty"`
}

// noteScheduleMiss records a missed schedule of a job, in one transaction
// with the other writers (the notifier, LOW: before, a stale copy written
// back lost entries, and a failed read wrote over all of them).
func (s *Store) noteScheduleMiss(ctx context.Context, jobID int64, kind string, now time.Time) error {
	key := strconv.FormatInt(jobID, 10)
	return updateSettingMap(ctx, s, settingScheduleMisses, func(m map[string]scheduleMiss) bool {
		x, ok := m[key]
		if !ok {
			x = scheduleMiss{Kind: kind, Since: now}
		}
		x.Count++
		if x.Kind != kind && !x.Notified {
			x.Kind = kind
		}
		m[key] = x
		return true
	})
}

// followerStuck is how long a run of a job that follows another one may wait
// in the queue before the starts skipped meanwhile are reported.
const followerStuck = 12 * time.Hour

// noteFollowerMiss is noteScheduleMiss for a job that runs after another
// job (a copy after each backup, a chained job): nothing else tells that it
// no longer starts, as it has no times of its own to be overdue.
func (s *Store) noteFollowerMiss(ctx context.Context, jobID int64, kind string) {
	if err := s.noteScheduleMiss(ctx, jobID, kind, time.Now()); err != nil {
		slog.Error("note a job that could not follow another one", "job", jobID, "err", err)
	}
}

// noteStuckFollower notes a skipped start when the run in the way has been
// waiting for its agent for long (an agent switched off for good), not when
// it is only still busy.
func (s *Store) noteStuckFollower(ctx context.Context, jobID int64) {
	var stuck bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE job_id=$1 AND status='queued' AND queued_at < now() - make_interval(secs => $2))`,
		jobID, followerStuck.Seconds()).Scan(&stuck); err != nil {
		slog.Error("look for a waiting run", "job", jobID, "err", err)
		return
	}
	if stuck {
		s.noteFollowerMiss(ctx, jobID, missSkipped)
	}
}

// scheduledKinds are the runs a job's schedule starts: its backups and
// copies. A log backup between two full SQL backups is not one (S2), nor is
// a restore or a restore test (C4).
var scheduledKinds = []string{api.KindBackup, api.KindImageBackup, api.KindVMBackup, api.KindSystemBackup, api.KindSQLBackup, api.KindCopy}

// lastSuccessAt is when the newest successful (or warning) backup of the
// job finished, zero if none.
func (s *Store) lastSuccessAt(ctx context.Context, jobID int64) time.Time {
	var t *time.Time
	_ = s.db.QueryRow(ctx, `SELECT max(finished_at) FROM runs WHERE job_id=$1 AND status IN ('success','warning') AND trigger<>'recovered' AND kind = ANY($2)`, jobID, scheduledKinds).Scan(&t)
	if t == nil {
		return time.Time{}
	}
	return *t
}

// scheduleMissAlerts sends the notices of missed schedules and forgets the
// jobs that backed up successfully since.
func (n *Notifier) scheduleMissAlerts(ctx context.Context, l *language, e EmailSettings, chat ChatSettings) {
	m := map[string]scheduleMiss{}
	if err := n.store.GetSetting(ctx, settingScheduleMisses, &m); err != nil || len(m) == 0 {
		return
	}
	var drop, notified, mailPending []string
	mailBroken := false // the mail server failed in this pass: no further tries
	for key, x := range m {
		id, err := strconv.ParseInt(strings.TrimPrefix(key, missLocalPrefix), 10, 64)
		if err != nil {
			drop = append(drop, key)
			continue
		}
		j, err := n.store.GetJob(ctx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			continue // the database did not answer: again on the next pass
		}
		if err != nil || n.store.lastSuccessAt(ctx, id).After(x.Since) {
			drop = append(drop, key) // deleted, or it backed up since
			continue
		}
		if x.Notified && !x.MailPending {
			continue
		}
		var subject, text, event string
		since := x.Since.Local().Format("2006-01-02 15:04")
		check := l.T("Check the job's running backup and the agent; until a backup succeeds, no further notice is sent for this job.")
		switch x.Kind {
		case missLocal:
			subject = "[BackupZit] " + l.T("Many backups started on the computer: %s", j.Name)
			text = l.T("%d backups of %s in a row were started on %s itself; further ones are refused since %s.", repo.LocalKept, j.Name, j.Hostname, since)
			check = l.T("If nobody there did that, check the computer: someone may be trying to push out the older backups. They are kept.")
			event = "job.local_limit"
		case missWindow:
			subject = "[BackupZit] " + l.T("Backup not started in its window: %s", j.Name)
			text = l.T("The backup of %s on %s did not start within its backup window (first missed at %s).", j.Name, j.Hostname, since)
			event = "schedule.window_missed"
		case missQueue:
			subject = "[BackupZit] " + l.T("Scheduled backup not started: %s", j.Name)
			text = l.T("The scheduled backup of %s on %s could not be started (first at %s); the console log has the reason.", j.Name, j.Hostname, since)
			event = "schedule.not_started"
		default:
			subject = "[BackupZit] " + l.T("Scheduled backup skipped: %s", j.Name)
			text = l.T("The scheduled backup of %s on %s was skipped because its previous run is still active (first skipped at %s).", j.Name, j.Hostname, since)
			event = "schedule.skipped"
		}
		var b strings.Builder
		b.WriteString(text + "\n\n")
		b.WriteString(check + "\n")
		if u := n.publicURL(); u != "" {
			fmt.Fprintf(&b, "\n%s %s/jobs/%d\n", l.T("Details:"), u, j.ID)
		}
		// Email and chat go apart: a failing mail server does not hold back
		// the chat notice, and is tried once per pass (0.78 F1).
		pending := false
		if e.Enabled && e.OnFailure && e.Host != "" && len(e.To) > 0 {
			if mailBroken {
				pending = true
			} else if err := n.send(ctx, e, subject, b.String()); err != nil {
				n.log.Warn("send missed schedule notification", "job", j.ID, "err", err)
				mailBroken, pending = true, true
			}
		}
		for _, c := range chat.Channels {
			if !c.OnFailure || x.Notified {
				continue
			}
			if err := n.sendChatText(ctx, l, c, strings.TrimPrefix(subject, "[BackupZit] "), text, fmt.Sprintf("/jobs/%d", j.ID), map[string]any{
				"event": event, "job_id": j.ID, "job": j.Name, "agent": j.Hostname, "count": x.Count, "since": x.Since}); err != nil {
				n.log.Warn("send missed schedule chat notification", "job", j.ID, "channel", c.Name, "err", err)
			}
		}
		if pending {
			mailPending = append(mailPending, key)
		} else {
			notified = append(notified, key)
		}
	}
	// Only what this pass did is written: misses noted meanwhile stay.
	if err := settleNotices(ctx, n.store, settingScheduleMisses, m, drop, notified,
		func(x scheduleMiss) time.Time { return x.Since }, func(x scheduleMiss) scheduleMiss { x.Notified, x.MailPending = true, false; return x }); err != nil {
		n.log.Error("save missed schedules", "err", err)
	}
	if err := settleNotices(ctx, n.store, settingScheduleMisses, m, nil, mailPending,
		func(x scheduleMiss) time.Time { return x.Since }, func(x scheduleMiss) scheduleMiss { x.Notified, x.MailPending = true, true; return x }); err != nil {
		n.log.Error("save missed schedules", "err", err)
	}
}
