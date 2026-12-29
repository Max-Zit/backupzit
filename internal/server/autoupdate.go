package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/max-zit/backupzit/internal/update"
)

// Automatic updates of the console (0.84): off until an administrator turns
// them on. A release is installed some days after it came out, in the chosen
// hour, and only while nothing runs or is about to: never in the middle of a
// job. It is the same installation as with the button, with its copy of the
// database and the way back; a version that failed is not tried again.

const (
	defaultAutoDays = 3
	maxAutoDays     = 60
	// autoQuiet is how long before the next scheduled start of a job no
	// update begins.
	autoQuiet = 10 * time.Minute
	// frequentJob: jobs that start more often than this leave no such gap.
	// The update then only waits for the one that runs.
	frequentJob = 20 * time.Minute
	// autoHold is how long the console waits for its restart before it starts
	// jobs again: longer than the helper may take (30 minutes), for what is
	// recorded while it works is lost when it goes back.
	autoHold = 45 * time.Minute
	// autoWaitNotice: after so many days without a quiet moment the
	// administrators are told.
	autoWaitNotice = 4 * 24 * time.Hour
)

const (
	settingUpdateFailed = "update_failed"    // version that failed or was rolled back
	settingAutoWait     = "update_auto_wait" // autoWait
	settingAutoTry      = "update_auto_try"  // autoTry
)

// autoTry is the installation, automatic or not, whose result is not known yet. The
// helper takes the request away when it begins, so that says nothing.
type autoTry struct {
	Version string    `json:"version"`
	At      time.Time `json:"at"`
}

// autoTried tells whether an installation is under way. One that
// nobody answered for counts as failed.
func (s *Server) autoTried(ctx context.Context) bool {
	var t autoTry
	if err := s.store.GetSetting(ctx, settingAutoTry, &t); err != nil {
		return !errors.Is(err, ErrNotFound)
	}
	if t.Version == "" {
		return false
	}
	if update.Newer(t.Version, s.Version) {
		if time.Since(t.At) < autoHold {
			return true
		}
		// The helper must not find the request later, in the middle of a job.
		if err := os.Remove(filepath.Join(s.upd.dir, "request.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Error("take back the update request", "err", err)
			return true
		}
		if err := s.store.SetSetting(ctx, settingUpdateFailed, t.Version); err != nil {
			s.log.Error("note the failed update", "err", err)
			return true
		}
		s.mailAdmins(ctx, func(l *language) (string, string) {
			return "[BackupZit] " + l.T("Console update to %s: %s", t.Version, "failed"),
				l.T("The update service gave no answer. Install the version by hand under Settings → Updates.") + "\n"
		})
	}
	s.endAutoTry(ctx)
	return false
}

func (s *Server) endAutoTry(ctx context.Context) {
	if err := s.store.SetSetting(ctx, settingAutoTry, autoTry{}); err != nil {
		s.log.Error("note the end of the automatic update", "err", err)
	}
}

// autoWait tells why the version that is due is not installed yet.
type autoWait struct {
	Version string    `json:"version"`
	Since   time.Time `json:"since"` // the first time it was due
	Reason  string    `json:"reason,omitempty"`
	Told    bool      `json:"told,omitempty"`
}

// AutoDays is after how many days a release is installed.
func (u UpdateSettings) AutoDays() int {
	if u.AutoAfterDays == nil {
		return defaultAutoDays
	}
	return *u.AutoAfterDays
}

// holdStarts keeps the console from starting jobs and handing out runs until
// it restarts, or for d.
func (s *Store) holdStarts(d time.Duration) { s.held.Store(time.Now().Add(d).UnixNano()) }

func (s *Store) releaseStarts() { s.held.Store(0) }

func (s *Store) startsHeld() bool { return time.Now().UnixNano() < s.held.Load() }

// updateBusy says why this is no moment to restart the console ("": it is).
func (s *Server) updateBusy(ctx context.Context, now time.Time) (string, error) {
	var running, queued int
	if err := s.store.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status='running'`).Scan(&running); err != nil {
		return "", err
	}
	if running > 0 {
		return fmt.Sprintf("%d backups or restores are running", running), nil
	}
	if s.background.Load() > 0 {
		return "backups are being deleted on a storage", nil
	}
	if s.consoleBackups.Load() > 0 {
		return "the backup of the console is running", nil
	}
	// Queued and about to start: its agent is there, and its backup window is
	// open or opens now. (One for a computer that is switched off would hold
	// the update for good; it stays queued over the restart.)
	soon := now.Add(autoQuiet)
	if err := s.store.db.QueryRow(ctx, `SELECT count(*) FROM runs r JOIN agents a ON a.id=r.agent_id LEFT JOIN jobs j ON j.id=r.job_id
		WHERE r.status='queued' AND a.removed_at IS NULL AND a.last_seen_at > now() - interval '3 minutes'
		AND NOT (j.id IS NOT NULL AND `+windowClosed(1)+` AND `+windowClosed(2)+`)`, now.Hour(), soon.Hour()).Scan(&queued); err != nil {
		return "", err
	}
	if queued > 0 {
		return fmt.Sprintf("%d runs are queued", queued), nil
	}
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		return "", err
	}
	for _, j := range jobs {
		if !j.Enabled || j.Schedule == "" {
			continue
		}
		next := NextRun(j.Schedule, now)
		if next.IsZero() || next.After(soon) || !j.Options.inWindow(next.Hour()) {
			continue
		}
		if again := NextRun(j.Schedule, next); !again.IsZero() && again.Sub(next) < frequentJob {
			continue
		}
		return fmt.Sprintf("the job %q starts at %s", j.Name, next.Format("15:04")), nil
	}
	return "", nil
}

// autoDue is the release to install automatically now, apart from what the
// jobs do; nil: none.
func (s *Server) autoDue(ctx context.Context, cfg UpdateSettings, now time.Time) (*update.Manifest, []byte, string) {
	u := s.upd
	if u == nil || !u.helper || !cfg.AutoInstall {
		return nil, nil, ""
	}
	u.mu.Lock()
	m, raw, sig := u.available, u.raw, u.sig
	u.mu.Unlock()
	if m == nil || !update.Newer(m.Version, s.Version) {
		return nil, nil, ""
	}
	if m.Released.IsZero() || now.Before(m.Released.AddDate(0, 0, cfg.AutoDays())) {
		return nil, nil, ""
	}
	var failed string
	if err := s.store.GetSetting(ctx, settingUpdateFailed, &failed); err != nil || failed == m.Version {
		return nil, nil, ""
	}
	return m, raw, sig
}

// autoUpdateTick installs the release that is due when this is the chosen
// hour and nothing is in the way. It is called every minute.
func (s *Server) autoUpdateTick(ctx context.Context, now time.Time) {
	// The result first: it ends the hold and names a version that failed.
	s.reportUpdateResult(ctx)
	if s.autoTried(ctx) {
		return
	}
	cfg := s.updateSettings(ctx)
	if now.Hour() != cfg.AutoHour {
		return
	}
	m, raw, sig := s.autoDue(ctx, cfg, now)
	if m == nil {
		return
	}
	if _, err := os.Stat(filepath.Join(s.upd.dir, "request.json")); err == nil {
		return
	}
	reason, err := s.updateBusy(ctx, now)
	if err != nil {
		s.log.Error("automatic update: look for running jobs", "err", err)
		return
	}
	if reason == "" {
		reason, err = s.autoInstall(ctx, cfg, m, raw, sig)
	}
	if err != nil {
		s.log.Error("automatic update", "version", m.Version, "err", err)
		reason = err.Error()
	}
	if reason != "" {
		s.noteAutoWait(ctx, m.Version, reason, now)
	}
}

// autoInstall downloads the release and asks the helper to install it, unless
// something started meanwhile (reason).
func (s *Server) autoInstall(ctx context.Context, cfg UpdateSettings, m *update.Manifest, raw []byte, sig string) (reason string, err error) {
	f, ok := m.Find("server", packageFormat(), "amd64")
	if !ok {
		return "", fmt.Errorf("the release has no %s package of the console", packageFormat())
	}
	// The download can take long, so it comes before the last look. A file of
	// an earlier try is used again.
	pkg := filepath.Join(s.upd.dir, f.Name)
	if update.CheckFile(pkg, f) != nil {
		dctx, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		if err := (update.Source{Base: cfg.Source}).Download(dctx, f, pkg); err != nil {
			return "", fmt.Errorf("download %s: %w", f.Name, err)
		}
	}
	// From here on nothing starts any more; what was being handed out shows
	// as running after a moment.
	s.store.holdStarts(autoHold)
	if !sleepCtx(ctx, autoSettle) {
		s.store.releaseStarts()
		return "", ctx.Err()
	}
	if reason, err = s.updateBusy(ctx, time.Now()); reason != "" || err != nil {
		s.store.releaseStarts()
		return reason, err
	}
	have := func(update.File, string) error { return nil }
	if err := s.stageUpdate(ctx, m, raw, sig, have, "automatic"); err != nil {
		s.store.releaseStarts()
		return "", err
	}
	s.log.Info("automatic update started", "from", s.Version, "to", m.Version)
	s.appendAudit(ctx, "", "update.install", fmt.Sprintf("%s → %s, automatic", s.Version, m.Version), "")
	return "", nil
}

// autoSettle is the pause between the hold and the last look (tests shorten it).
var autoSettle = 3 * time.Second

// noteAutoWait remembers why the update waits, for the Updates page, and
// tells the administrators once when it has waited for days.
func (s *Server) noteAutoWait(ctx context.Context, version, reason string, now time.Time) {
	var w autoWait
	_ = s.store.GetSetting(ctx, settingAutoWait, &w)
	if w.Version != version {
		w = autoWait{Version: version, Since: now}
	}
	tell := !w.Told && now.Sub(w.Since) >= autoWaitNotice
	if w.Reason == reason && !tell {
		return
	}
	w.Reason, w.Told = reason, w.Told || tell
	if err := s.store.SetSetting(ctx, settingAutoWait, w); err != nil {
		s.log.Error("automatic update: note the wait", "err", err)
		return
	}
	if tell {
		s.mailAdmins(ctx, func(l *language) (string, string) {
			return "[BackupZit] " + l.T("Version %s could not be installed automatically yet", version),
				l.T("There was no quiet moment in the chosen hour since %s. The last reason: %s.", dayMonthText(l, w.Since, false), reason) + "\n\n" +
					l.T("Choose another hour or install it by hand under Settings → Updates.") + "\n"
		})
	}
}

// runAutoUpdates looks every minute whether an automatic update is due.
func (s *Server) runAutoUpdates(ctx context.Context) {
	for sleepCtx(ctx, time.Minute) {
		s.autoUpdateTick(ctx, time.Now())
	}
}

// autoStatus is the line about automatic updates on the Updates page.
type autoStatus struct {
	Version string    // the release it is about; "" = nothing to do
	From    time.Time // installed from this day on
	Failed  bool      // it failed before and is not tried again
	Reason  string    // why it waits
}

func (s *Server) autoStatusNow(ctx context.Context, cfg UpdateSettings, m *update.Manifest) (a autoStatus) {
	if !cfg.AutoInstall || m == nil || m.Released.IsZero() {
		return a
	}
	a.Version, a.From = m.Version, m.Released.AddDate(0, 0, cfg.AutoDays())
	var failed string
	_ = s.store.GetSetting(ctx, settingUpdateFailed, &failed)
	a.Failed = failed == m.Version
	var w autoWait
	if s.store.GetSetting(ctx, settingAutoWait, &w) == nil && w.Version == m.Version {
		a.Reason = w.Reason
	}
	return a
}

var errAutoDays = errors.New("automatic updates wait 0 to 60 days after a release, and begin in an hour from 0 to 23")
