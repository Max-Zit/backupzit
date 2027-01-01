package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/update"
)

// Console self-update: the console checks a release source for signed
// releases, downloads the server package and asks the root helper
// (backupzit-update.path/.service) to install it.

const settingUpdates = "updates"

// settingUpdateCheck keeps the time and error of the last release check, so
// the Updates page still shows it after the console restarted (for example
// after installing an update).
const settingUpdateCheck = "update_check"

type updateCheck struct {
	Time time.Time `json:"time"`
	Err  string    `json:"err,omitempty"`
	// Manifest and Sig are the newer release the check found (manifest.json
	// and its signature): a restart within updateCheckEvery reads no source,
	// so the console offers that release from here, checked again.
	Manifest []byte `json:"manifest,omitempty"`
	Sig      string `json:"sig,omitempty"`
}

// settingUpdateAnnounced keeps the newest version the administrators were
// emailed about, so a restart of the console does not send the same
// "new version available" email again.
const settingUpdateAnnounced = "update_announced"

// The console reads its release source every updateCheckEvery, counted from
// the last check (automatic or manual, also one before a restart), so
// restarting the console does not read it more often. updateStartDelay lets
// the console start first. Variables so that tests can shorten them.
var (
	updateCheckEvery = 6 * time.Hour
	updateStartDelay = time.Minute
)

// osStatusEvery is how often the root helper refreshes the operating system
// status (it runs apt-get update or dnf check-update): once a day.
const osStatusEvery = 24 * time.Hour

// DefaultUpdateSource is where official releases are published: the assets
// of the newest GitHub release (manifest.json, its signature, the packages).
const DefaultUpdateSource = "https://github.com/Max-Zit/backupzit/releases/latest/download"

// UpdateSettings are configured under Settings → Updates.
type UpdateSettings struct {
	// Source is an HTTPS address or a local folder with manifest.json,
	// manifest.json.sig and the packages.
	Source string `json:"source"`
	// AutoAgents updates outdated agents after the console was updated.
	AutoAgents bool `json:"auto_agents"`
	// Notify emails the administrators when a new version is available.
	Notify bool `json:"notify"`
	// KeepAgentVersions: how many agent versions dist/ keeps (#112); nil: 2,
	// 0: all.
	KeepAgentVersions *int `json:"keep_agent_versions,omitempty"`
	// KeepPreUpgrade: how many copies made before updates are kept
	// (containers); nil: 3.
	KeepPreUpgrade *int `json:"keep_pre_upgrade,omitempty"`
	// AutoInstall installs new versions of the console by itself, in the hour
	// that begins at AutoHour (server time), AutoAfterDays days after their
	// release (nil: 3; autoupdate.go).
	AutoInstall   bool `json:"auto_install,omitempty"`
	AutoHour      int  `json:"auto_hour,omitempty"`
	AutoAfterDays *int `json:"auto_after_days,omitempty"`
}

type updater struct {
	dir    string // data directory/update
	helper bool   // the root helper is installed

	reporting sync.Mutex // one reportUpdateResult at a time
	mu        sync.Mutex
	checked   time.Time
	checkErr  string
	available *update.Manifest
	raw       []byte
	sig       string
	notified  string // newest version announced by email (settingUpdateAnnounced)
}

// StartUpdates prepares self-update and checks for releases every
// updateCheckEvery.
func (s *Server) StartUpdates(ctx context.Context, dataDir string) {
	s.upd = &updater{dir: filepath.Join(dataDir, "update"), helper: updateHelperInstalled() && !InContainer()}
	_ = os.MkdirAll(s.upd.dir, 0o750)
	if s.UpdatedFrom != "" {
		s.containerUpdated(ctx, s.UpdatedFrom)
	}
	// The agent packages of old versions go when a version starts (#112).
	s.cleanupAfterUpdate(ctx)
	var last updateCheck
	if s.store.GetSetting(ctx, settingUpdateCheck, &last) == nil {
		s.upd.checked, s.upd.checkErr = last.Time, last.Err
		// The release found before the restart, if it is still signed and
		// newer than this console (not after installing it).
		if len(last.Manifest) > 0 {
			if m, err := update.Verify(last.Manifest, last.Sig, nil); err == nil && update.Newer(m.Version, s.Version) {
				s.upd.available, s.upd.raw, s.upd.sig = m, last.Manifest, last.Sig
			}
		}
	}
	_ = s.store.GetSetting(ctx, settingUpdateAnnounced, &s.upd.notified)
	s.reportUpdateResult(ctx)
	// The helper writes its result after the new version has started (or
	// after the rollback), so look for it again for a while.
	go func() {
		for i := 0; i < 20; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			s.reportUpdateResult(ctx)
		}
	}()
	// The timings are read here, once, so that the loops never touch the
	// variables a test changes.
	start, every := updateStartDelay, updateCheckEvery
	go s.releaseCheckLoop(ctx, s.upd, start, every)
	if s.upd.helper {
		go s.runAutoUpdates(ctx)
	}
	if s.upd.helper { // refresh the operating system status daily
		go func() {
			wait := start
			for sleepCtx(ctx, wait) {
				_ = s.requestOS(ctx, update.ActionOSStatus, false, "")
				wait = osStatusEvery
			}
		}()
	}
}

// releaseCheckLoop reads the release source whenever the last check is
// every old. After a start that is at once (after the start delay) only when
// the last check before the restart is that old already; otherwise it waits
// for the rest of the time, so restarts add no checks. A manual check moves
// the next automatic one as well.
func (s *Server) releaseCheckLoop(ctx context.Context, u *updater, start, every time.Duration) {
	if !sleepCtx(ctx, start) {
		return
	}
	for {
		u.mu.Lock()
		last := u.checked
		u.mu.Unlock()
		wait := updateCheckWait(last, time.Now(), every)
		if wait <= 0 {
			_ = s.checkUpdates(ctx)
			wait = every
		}
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

// updateCheckWait is how long after now the next automatic release check is
// due (zero or less: due now). A last check in the future (the clock was set
// back since) counts as one made now, so the wait is never longer than
// every.
func updateCheckWait(last, now time.Time, every time.Duration) time.Duration {
	if last.After(now) {
		last = now
	}
	return last.Add(every).Sub(now)
}

// sleepCtx waits for d; false when ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func updateHelperInstalled() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	for _, p := range []string{"/usr/lib/systemd/system/backupzit-update.path", "/lib/systemd/system/backupzit-update.path"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// packageFormat is the package type of this machine.
func packageFormat() string {
	if _, err := exec.LookPath("dpkg"); err == nil {
		return "deb"
	}
	return "rpm"
}

func (s *Server) updateSettings(ctx context.Context) UpdateSettings {
	u := UpdateSettings{Notify: true, AutoAgents: true}
	_ = s.store.GetSetting(ctx, settingUpdates, &u)
	if u.Source == "" {
		u.Source = DefaultUpdateSource
	}
	return u
}

// checkUpdates reads the release source and remembers a newer release.
func (s *Server) checkUpdates(ctx context.Context) error {
	cfg := s.updateSettings(ctx)
	u := s.upd
	if cfg.Source == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m, raw, sig, err := update.Source{Base: cfg.Source}.Latest(cctx)
	if err != nil && strings.Contains(err.Error(), "404") {
		if strings.TrimRight(cfg.Source, "/") == DefaultUpdateSource {
			err = errors.New("no BackupZit release is available from GitHub yet (github.com/Max-Zit/backupzit has no public release); try again later or install an update from files")
		} else {
			err = fmt.Errorf("the update source has no manifest.json (%s): check the address", strings.TrimRight(cfg.Source, "/")+"/manifest.json")
		}
	}
	last := updateCheck{Time: time.Now()}
	u.mu.Lock()
	u.checked = last.Time
	if err != nil {
		// A failed check keeps the release found before.
		last.Err = err.Error()
		u.checkErr = last.Err
	} else {
		u.checkErr = ""
		if update.Newer(m.Version, s.Version) {
			u.available, u.raw, u.sig = m, raw, sig
		} else {
			u.available, u.raw, u.sig = nil, nil, ""
		}
	}
	if u.available != nil {
		last.Manifest, last.Sig = u.raw, u.sig
	}
	// Each version is announced once, also across restarts of the console;
	// only a still newer one is announced again.
	announce := err == nil && u.available != nil && cfg.Notify && update.Newer(m.Version, u.notified)
	if announce {
		u.notified = m.Version
	}
	u.mu.Unlock()
	if serr := s.store.SetSetting(ctx, settingUpdateCheck, last); serr != nil {
		s.log.Error("save update check", "err", serr)
	}
	if err != nil {
		return err
	}
	if announce {
		if serr := s.store.SetSetting(ctx, settingUpdateAnnounced, m.Version); serr != nil {
			s.log.Error("save announced version", "err", serr)
		}
		s.mailAdmins(ctx, func(l *language) (string, string) {
			return "[BackupZit] " + l.T("Version %s is available", m.Version),
				l.T("BackupZit %s is available (installed: %s).", m.Version, s.Version) + "\n\n" + m.Notes +
					"\n\n" + l.T("Install it under Settings → Updates.") + "\n"
		})
	}
	return nil
}

// reportUpdateResult records the outcome of the last update once, and
// updates the agents after a successful console update.
func (s *Server) reportUpdateResult(ctx context.Context) {
	s.upd.reporting.Lock()
	defer s.upd.reporting.Unlock()
	var res update.Result
	if update.ReadJSON(filepath.Join(s.upd.dir, "result.json"), &res) != nil {
		return
	}
	var seen time.Time
	_ = s.store.GetSetting(ctx, "update_result_seen", &seen)
	if !res.Finished.After(seen) {
		return
	}
	// The failed version is noted before anything ends the wait for the result.
	if res.Status != "installed" && update.Newer(res.Version, s.Version) {
		if err := s.store.SetSetting(ctx, settingUpdateFailed, res.Version); err != nil {
			s.log.Error("note the failed update", "err", err)
			return // looked at again
		}
	}
	_ = s.store.SetSetting(ctx, "update_result_seen", res.Finished)
	s.endAutoTry(ctx)
	detail := fmt.Sprintf("%s → %s: %s", res.From, res.Version, res.Status)
	if _, err := s.store.AppendAudit(ctx, "", "update.result", detail+": "+res.Message, ""); err != nil {
		s.log.Error("audit log", "err", err)
	}
	if res.Status != "installed" {
		s.store.releaseStarts() // jobs go on; this version is not tried again by itself
		s.mailAdmins(ctx, func(l *language) (string, string) {
			return "[BackupZit] " + l.T("Console update to %s: %s", res.Version, res.Status), res.Message + "\n"
		})
		return
	}
	if s.updateSettings(ctx).AutoAgents {
		s.updateAgentsAfterConsole(ctx, res.Version)
	}
}

// updateAgentsAfterConsole queues the agent packages of the new console for
// every agent that is older.
func (s *Server) updateAgentsAfterConsole(ctx context.Context, version string) {
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return
	}
	n := 0
	for id, u := range s.availableUpdates(agents) {
		if _, err := s.store.QueueAgentUpdate(ctx, id, u); err == nil {
			n++
		}
	}
	s.log.Info("console updated; agent updates queued", "version", version, "agents", n)
}

// updatePage is what the Updates tab shows.
type updatePage struct {
	Settings      UpdateSettings
	DefaultSource string
	Version       string
	Helper        bool
	Container     bool // updated by pulling a new image
	Checked       time.Time
	CheckErr      string
	Available     *update.Manifest
	Pending       bool
	Last          *update.Result
	// Dist and PreUpgrade: the space old versions and copies use (#112).
	Dist        distUsage
	PreUpgrade  uint64
	PreUpgradeN int
	Auto        autoStatus
}

func (s *Server) updatePageData(ctx context.Context) updatePage {
	p := updatePage{Version: s.Version, DefaultSource: DefaultUpdateSource, Settings: s.updateSettings(ctx), Container: InContainer()}
	p.Dist = s.distUsageNow(ctx)
	if s.DistDir != "" {
		data := filepath.Dir(s.DistDir)
		p.PreUpgrade, p.PreUpgradeN = uint64(max(dirSize(filepath.Join(data, PreUpgradeDir)), 0)), len(PreUpgradeCopies(data)) // #nosec G115 -- not negative
	}
	if s.upd == nil {
		return p
	}
	u := s.upd
	u.mu.Lock()
	p.Helper, p.Checked, p.CheckErr, p.Available = u.helper, u.checked, u.checkErr, u.available
	u.mu.Unlock()
	if _, err := os.Stat(filepath.Join(u.dir, "request.json")); err == nil {
		p.Pending = true
	}
	p.Auto = s.autoStatusNow(ctx, p.Settings, p.Available)
	var res update.Result
	if update.ReadJSON(filepath.Join(u.dir, "result.json"), &res) == nil {
		p.Last = &res
	}
	return p
}

// sourceOf is the update source, also when it is left empty.
func sourceOf(c UpdateSettings) string {
	if c.Source == "" {
		return DefaultUpdateSource
	}
	return c.Source
}

// weakerThan tells whether with u updates come from elsewhere than with old,
// later or not at all, or fewer copies to go back to are kept.
func (u UpdateSettings) weakerThan(old UpdateSettings) bool {
	return sourceOf(u) != sourceOf(old) || old.Notify && !u.Notify || old.AutoAgents && !u.AutoAgents ||
		old.AutoInstall && (!u.AutoInstall || u.AutoDays() > old.AutoDays()) || u.PreUpgradeKept() < old.PreUpgradeKept()
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/updates"
	src := strings.TrimSpace(r.FormValue("source"))
	if src != "" && !strings.HasPrefix(src, "https://") && !strings.HasPrefix(src, "file://") && !filepath.IsAbs(src) {
		redirectErr(w, r, back, errors.New("the update source is an https:// address or a folder on the server (/path or file:///path)"))
		return
	}
	cfg := UpdateSettings{Source: src, AutoAgents: r.FormValue("auto_agents") == "on", Notify: r.FormValue("notify") == "on"}
	// Old agent versions and copies before updates (#112); a form without
	// the fields keeps the saved values.
	old := s.updateSettings(r.Context())
	cfg.KeepAgentVersions, cfg.KeepPreUpgrade = old.KeepAgentVersions, old.KeepPreUpgrade
	cfg.AutoInstall, cfg.AutoHour, cfg.AutoAfterDays = old.AutoInstall, old.AutoHour, old.AutoAfterDays
	if r.FormValue("auto_form") != "" { // only where the console can install them
		hour, err1 := strconv.Atoi(r.FormValue("auto_hour"))
		days, err2 := strconv.Atoi(r.FormValue("auto_after_days"))
		if err1 != nil || err2 != nil || hour < 0 || hour > 23 || days < 0 || days > maxAutoDays {
			redirectErr(w, r, back, errAutoDays)
			return
		}
		cfg.AutoInstall, cfg.AutoHour, cfg.AutoAfterDays = r.FormValue("auto_install") == "on", hour, &days
	}
	for _, f := range []struct {
		name     string
		min      int
		dst      **int
		errorMsg string
	}{
		{"keep_agent_versions", 0, &cfg.KeepAgentVersions, "keep 0 (all) to 100 agent versions"},
		{"keep_pre_upgrade", 1, &cfg.KeepPreUpgrade, "keep 1 to 100 copies of the console made before updates"},
	} {
		v := strings.TrimSpace(r.FormValue(f.name))
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < f.min || n > maxKeep {
			redirectErr(w, r, back, errors.New(f.errorMsg))
			return
		}
		*f.dst = &n
	}
	// Without updates known holes stay open, and another source decides which
	// (signed) release is offered: a stolen session must not be enough.
	if cfg.weakerThan(old) {
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	}
	if err := s.store.SetSetting(r.Context(), settingUpdates, cfg); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "settings.updates", "source %q, agents automatically %v, agent versions kept %d, copies before updates kept %d, new versions installed automatically %v (from %d:00, %d days after the release)",
		cfg.Source, cfg.AutoAgents, cfg.AgentVersionsKept(), cfg.PreUpgradeKept(), cfg.AutoInstall, cfg.AutoHour, cfg.AutoDays())
	if cfg.Source != "" && s.upd != nil {
		if err := s.checkUpdates(r.Context()); err != nil {
			redirectErr(w, r, back, fmt.Errorf("saved, but the source cannot be read: %v", err))
			return
		}
	}
	redirectMsg(w, r, back, "Update settings saved.")
}

// handleUpdateCleanup serves POST /settings/updates/cleanup: removes the
// agent packages of old versions and the oldest copies made before updates
// now, as the settings say (#112).
func (s *Server) handleUpdateCleanup(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/updates"
	cfg := s.updateSettings(r.Context())
	if cfg.AgentVersionsKept() == 0 {
		redirectErr(w, r, back, errors.New("all agent versions are kept (setting 0); set how many to keep first"))
		return
	}
	removed, freed, err := s.cleanDist(r.Context())
	if s.DistDir != "" {
		pre := filepath.Join(filepath.Dir(s.DistDir), PreUpgradeDir)
		before := dirSize(pre)
		pruneDirs(pre, max(cfg.PreUpgradeKept(), 1))
		freed += before - dirSize(pre)
	}
	s.audit(r, "update.cleanup", "agent packages of %s removed, %s freed", strings.Join(append([]string{}, removed...), ", "), humanBytes(uint64(max(freed, 0)))) // #nosec G115 -- a size, not negative
	if err != nil {
		redirectErr(w, r, back, fmt.Errorf("some old agent packages could not be removed: %v", err))
		return
	}
	redirectMsg(w, r, back, fmt.Sprintf("Old versions removed: %s freed.", humanBytes(uint64(max(freed, 0))))) // #nosec G115 -- not negative
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/updates"
	if s.upd == nil || s.updateSettings(r.Context()).Source == "" {
		redirectErr(w, r, back, errors.New("set an update source first"))
		return
	}
	if err := s.checkUpdates(r.Context()); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	p := s.updatePageData(r.Context())
	if p.Available == nil {
		redirectMsg(w, r, back, "BackupZit "+s.Version+" is up to date.")
		return
	}
	redirectMsg(w, r, back, "Version "+p.Available.Version+" is available.")
}

// stageUpdate checks a release and hands its server package to the root helper.
func (s *Server) stageUpdate(ctx context.Context, m *update.Manifest, raw []byte, sig string, fetch func(f update.File, dst string) error, user string) error {
	u := s.upd
	if !u.helper {
		return errors.New("updates from the console need the Linux package of the console (the backupzit-update service is not installed); update with the package manager instead")
	}
	if !update.Newer(m.Version, s.Version) {
		return fmt.Errorf("version %s is not newer than the installed %s", m.Version, s.Version)
	}
	f, ok := m.Find("server", packageFormat(), "amd64")
	if !ok {
		return fmt.Errorf("the release has no %s package of the console", packageFormat())
	}
	var running int
	_ = s.store.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status='running'`).Scan(&running)
	if running > 0 {
		return fmt.Errorf("%d backups or restores are running; install the update when they have finished", running)
	}
	if _, err := os.Stat(filepath.Join(u.dir, "request.json")); err == nil {
		return errors.New("an update is already being installed")
	}
	s.reportUpdateResult(ctx)
	if s.autoTried(ctx) {
		return errors.New("an update is already being installed")
	}
	if err := fetch(f, filepath.Join(u.dir, f.Name)); err != nil {
		return fmt.Errorf("download %s: %w", f.Name, err)
	}
	if err := s.store.SetSetting(ctx, settingAutoTry, autoTry{Version: m.Version, At: time.Now()}); err != nil {
		return err
	}
	err := update.WriteJSON(filepath.Join(u.dir, "request.json"),
		update.Request{Manifest: raw, Signature: sig, File: f.Name, Requested: time.Now().UTC(), User: user}, 0o640)
	if err != nil {
		s.endAutoTry(ctx)
	}
	return err
}

func (s *Server) handleUpdateInstall(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/settings/updates"
	if s.upd == nil {
		redirectErr(w, r, back, errors.New("updates are not available in this mode"))
		return
	}
	// Ask the source again first: it may offer another version by now (the
	// testing channel keeps only the newest candidate, so the files of the
	// version seen hours ago are gone and their download fails with 404).
	src := update.Source{Base: s.updateSettings(r.Context()).Source}
	if src.Base != "" {
		if err := s.checkUpdates(r.Context()); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	}
	s.upd.mu.Lock()
	m, raw, sig := s.upd.available, s.upd.raw, s.upd.sig
	s.upd.mu.Unlock()
	if m == nil {
		redirectErr(w, r, back, errors.New("no newer version is known; check for updates first"))
		return
	}
	// Never install another version than the one whose notes were shown.
	if seen := r.FormValue("version"); seen != "" && seen != m.Version {
		redirectMsg(w, r, back, "The update source now offers "+m.Version+" instead of "+seen+": read its notes below, then install it.")
		return
	}
	fetch := func(f update.File, dst string) error { return src.Download(r.Context(), f, dst) }
	if err := s.stageUpdate(r.Context(), m, raw, sig, fetch, user); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "update.install", "%s → %s", s.Version, m.Version)
	redirectMsg(w, r, back, "Installing BackupZit "+m.Version+". The console restarts within a few minutes; reload this page then.")
}

// handleUpdateUpload installs a release uploaded as files (no internet access).
func (s *Server) handleUpdateUpload(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/settings/updates"
	if s.upd == nil {
		redirectErr(w, r, back, errors.New("updates are not available in this mode"))
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		redirectErr(w, r, back, errors.New("upload manifest.json, manifest.json.sig and the server package"))
		return
	}
	read := func(name string, max int64) ([]byte, error) {
		f, _, err := r.FormFile(name)
		if err != nil {
			return nil, fmt.Errorf("%s is missing", name)
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, max))
	}
	raw, err1 := read("manifest", 1<<20)
	sigB, err2 := read("signature", 4096)
	if err := errors.Join(err1, err2); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	sig := strings.TrimSpace(string(sigB))
	m, err := update.Verify(raw, sig, nil)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	fetch := func(f update.File, dst string) error {
		in, _, err := r.FormFile("package")
		if err != nil {
			return errors.New("the server package is missing")
		}
		defer in.Close()
		out, err := os.OpenFile(dst+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640) // #nosec G302 G304 -- package file, readable by the service group
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		_ = out.Close()
		if err := update.CheckFile(dst+".part", f); err != nil {
			_ = os.Remove(dst + ".part")
			return err
		}
		return os.Rename(dst+".part", dst)
	}
	if err := s.stageUpdate(r.Context(), m, raw, sig, fetch, user); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "update.install", "%s → %s (uploaded)", s.Version, m.Version)
	redirectMsg(w, r, back, "Installing BackupZit "+m.Version+". The console restarts within a few minutes; reload this page then.")
}

// osPage is the operating system part of the Updates tab.
type osPage struct {
	Status  *update.OSStatus
	Result  *update.OSResult
	Pending bool
}

func (s *Server) osPageData() osPage {
	var p osPage
	if s.upd == nil {
		return p
	}
	var st update.OSStatus
	if update.ReadJSON(filepath.Join(s.upd.dir, "os-status.json"), &st) == nil {
		p.Status = &st
	}
	var res update.OSResult
	if update.ReadJSON(filepath.Join(s.upd.dir, "os-result.json"), &res) == nil {
		p.Result = &res
	}
	if _, err := os.Stat(filepath.Join(s.upd.dir, "request.json")); err == nil {
		p.Pending = true
	}
	return p
}

// requestOS hands an operating system task to the root helper.
func (s *Server) requestOS(ctx context.Context, action string, enable bool, user string) error {
	if s.upd == nil || !s.upd.helper {
		return errors.New("operating system updates need the Linux package of the console")
	}
	if _, err := os.Stat(filepath.Join(s.upd.dir, "request.json")); err == nil {
		return errors.New("another update task is in progress; try again in a minute")
	}
	if action == update.ActionReboot {
		var running int
		_ = s.store.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status='running'`).Scan(&running)
		if running > 0 {
			return fmt.Errorf("%d backups or restores are running; restart the server when they have finished", running)
		}
	}
	return update.WriteJSON(filepath.Join(s.upd.dir, "request.json"),
		update.Request{Action: action, Enable: enable, Requested: time.Now().UTC(), User: user}, 0o640)
}

func (s *Server) handleOSAction(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/settings/updates#os"
	var action, msg string
	enable := false
	switch r.FormValue("action") {
	case "status":
		action, msg = update.ActionOSStatus, "Checking for operating system updates; reload the page in a minute."
	case "auto-on":
		action, enable, msg = update.ActionOSAuto, true, "Switching on automatic security updates."
	case "auto-off":
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		action, msg = update.ActionOSAuto, "Switching off automatic security updates."
	case "upgrade":
		action, msg = update.ActionOSUpgrade, "Installing all operating system updates; this can take a few minutes."
	case "reboot":
		action, msg = update.ActionReboot, "The server restarts now; the console is back in a few minutes."
	default:
		redirectErr(w, r, back, errors.New("unknown action"))
		return
	}
	if err := s.requestOS(r.Context(), action, enable, user); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "os."+r.FormValue("action"), "")
	redirectMsg(w, r, back, msg)
}
