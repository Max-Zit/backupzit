package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/netcfg"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/update"
)

// EnableUpdateHelper pretends the root update helper is installed (tests).
func (s *Server) EnableUpdateHelper() { s.upd.helper = true }

// UseLocalAddrs replaces the addresses of this machine's network cards.
func UseLocalAddrs(ips ...string) func() {
	saved := localAddrs
	localAddrs = func() (out []net.Addr, _ error) {
		for _, ip := range ips {
			out = append(out, &net.IPNet{IP: net.ParseIP(ip), Mask: net.CIDRMask(24, 32)})
		}
		return out, nil
	}
	return func() { localAddrs = saved }
}

// PackageFormat is the package type the update installs on this machine.
var PackageFormat = packageFormat

// QueueDueSQLLogs is queueDueSQLLogs for tests.
func (s *Store) QueueDueSQLLogs(ctx context.Context, now time.Time) ([]int64, error) {
	return s.queueDueSQLLogs(ctx, now)
}

// APIRun is what the agent gets for a run (tests).
func (s *Server) APIRun(ctx context.Context, runID int64) (*api.Run, error) {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	return s.toAPIRun(ctx, &run)
}

// UseNetSystem replaces the system whose network settings the console shows.
func UseNetSystem(s *netcfg.System) func() {
	saved := netSystem
	netSystem = s
	return func() { netSystem = saved }
}

// SetAvailableUpdate pretends the release check found version (tests).
func (s *Server) SetAvailableUpdate(version string) {
	s.upd.mu.Lock()
	s.upd.available = &update.Manifest{Version: version}
	s.upd.mu.Unlock()
}

// SetUpdateStartDelay changes how long the release check waits after
// StartUpdates (tests); it returns a function that restores it.
func SetUpdateStartDelay(d time.Duration) func() {
	old := updateStartDelay
	updateStartDelay = d
	return func() { updateStartDelay = old }
}

// SetOrphanGrace changes how long a run may be missing from the agent's
// list before it is failed (tests); it returns the old value.
func SetOrphanGrace(d time.Duration) time.Duration {
	old := orphanGrace
	orphanGrace = d
	return old
}

// ChainAfterRun is chainAfterRun for tests.
func (s *Store) ChainAfterRun(ctx context.Context, runID int64) ([]int64, error) {
	return s.chainAfterRun(ctx, runID)
}

// SetLog replaces the console log (tests that read it).
func (s *Server) SetLog(l *slog.Logger) { s.log = l }

// AgentRepoURLs are the repositories agent removal treats as the agent's.
func (s *Store) AgentRepoURLs(ctx context.Context, agentID int64) []string {
	repos, _ := s.agentRepos(ctx, agentID)
	var out []string
	for _, r := range repos {
		out = append(out, r.URL)
	}
	return out
}

// TrustChatTLS makes the webhook client trust the test server's
// certificate (as http.DefaultTransport did before A18); it returns a
// function that restores it.
func TrustChatTLS(c *http.Client) func() {
	tr := chatClient.Transport.(*http.Transport)
	old := tr.TLSClientConfig
	tr.TLSClientConfig = c.Transport.(*http.Transport).TLSClientConfig.Clone()
	return func() { tr.TLSClientConfig = old }
}

// UseLDAPLookup replaces the directory check of API tokens (B8); it returns
// a function that restores it.
func UseLDAPLookup(f func(username string) (string, error)) func() {
	old := ldapLookup
	ldapLookup = func(_ context.Context, _ LDAPSettings, u, _ string) (string, error) { return f(u) }
	return func() { ldapLookup = old }
}

// ForgetLDAPTokenChecks empties the cache of directory checks.
func (s *Server) ForgetLDAPTokenChecks() {
	s.ldapTokens.mu.Lock()
	s.ldapTokens.m = nil
	s.ldapTokens.mu.Unlock()
}

// Directory answers for UseLDAPLookup.
var (
	ErrLDAPNoAccount = errBadLogin
	ErrLDAPNoRole    = errNoRole
)

// CreateSingleUseToken makes an enrollment code that works once (B9).
func (s *Store) CreateSingleUseToken(ctx context.Context, ttl time.Duration) (string, error) {
	return s.createSingleUseToken(ctx, ttl)
}

// AutoLeftoverCleanup is autoLeftoverCleanup for tests.
func (s *Store) AutoLeftoverCleanup(ctx context.Context, now time.Time) {
	s.autoLeftoverCleanup(ctx, now)
}

// CatchUpInterrupted is catchUpInterrupted for tests.
func (s *Store) CatchUpInterrupted(ctx context.Context, runID int64, now time.Time) (int64, error) {
	return s.catchUpInterrupted(ctx, runID, now)
}

// FailJobCoverage makes reading the jobs' newest backups fail (tests).
func (s *Store) FailJobCoverage(err error) { s.coverageErr = err }

// CheckAnomaly is checkAnomaly for tests.
func (s *Store) CheckAnomaly(ctx context.Context, runID int64) error {
	_, err := s.checkAnomaly(ctx, runID)
	return err
}

// CheckFailedUpdate is checkFailedUpdate for tests.
func (s *Store) CheckFailedUpdate(ctx context.Context, a Agent) error {
	return s.checkFailedUpdate(ctx, a)
}

// TargetRepository is targetRepository for tests.
func TargetRepository(t Target, url string) api.Repository { return targetRepository(t, url) }

// StorageUsageForTest returns the space used on a target now (#127).
func (s *Store) StorageUsageForTest(ctx context.Context, targetID int64) (uint64, error) {
	u, err := s.storageUsage(ctx, time.Now())
	if err != nil || u[targetID] == nil {
		return 0, err
	}
	return u[targetID].Used, nil
}

// RecordRepoSizeForTest is recordRepoSize for tests.
func (s *Store) RecordRepoSizeForTest(ctx context.Context, targetID int64, repoURL string, bytes uint64) error {
	return s.recordRepoSize(ctx, targetID, repoURL, bytes)
}

// NoteMissingGuestsForTest is noteMissingGuests for tests (#107).
func (s *Store) NoteMissingGuestsForTest(ctx context.Context, runID int64) error {
	return s.noteMissingGuests(ctx, runID)
}

// ReportTextForTest and ReportPDFForTest render a report in English.
func (rep *Report) ReportTextForTest() string { return rep.Text(languages[0], "https://console") }
func (rep *Report) ReportPDFForTest() ([]byte, error) {
	return rep.PDF(context.Background(), languages[0], "https://console")
}

// HoldConsoleBackup holds the lock of a running console backup (tests);
// it returns the function that releases it.
func (s *Server) HoldConsoleBackup() func() {
	s.consoleBackupMu.Lock()
	s.consoleBackups.Add(1)
	return func() {
		s.consoleBackups.Add(-1)
		s.consoleBackupMu.Unlock()
	}
}

// LearnSAMLBase is learnSAMLBase for tests.
func (s *Server) LearnSAMLBase(ctx context.Context, base string) { s.learnSAMLBase(ctx, base) }

// SaveConsoleBackupResult is saveConsoleBackupResult for tests.
func (s *Server) SaveConsoleBackupResult(ctx context.Context, cfg ConsoleBackupSettings, ok bool) error {
	return s.saveConsoleBackupResult(ctx, cfg, ok)
}

// LiveProgressRuns is how many runs the console holds progress of (tests).
func (s *Server) LiveProgressRuns() int {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	return len(s.live.m)
}

// SyncGroups is syncGroups for tests.
func (s *Store) SyncGroups(ctx context.Context) error { return s.syncGroups(ctx) }

// AgentStatusForTest is what the tray app gets for an agent (benchmarks).
func (s *Server) AgentStatusForTest(ctx context.Context, agentID int64) (*api.AgentStatus, error) {
	return s.agentStatus(ctx, agentID)
}

// CoverageLastForTest runs the overview's "newest run of every job" query (benchmarks).
func (s *Store) CoverageLastForTest(ctx context.Context) (int, error) {
	l, err := s.coverageLast(ctx)
	return len(l), err
}

// LastGoodForTest is what the missed-schedule check, the dashboard
// coverage, the Prometheus metrics and the anomaly baseline take as the
// job's last good backup (zero: none), and how many runs the baseline has.
func (s *Store) LastGoodForTest(ctx context.Context, jobID int64) (sched, coverage, metric time.Time, baseline int, err error) {
	sched = s.lastSuccessAt(ctx, jobID)
	l, err := s.coverageLast(ctx)
	if err != nil {
		return
	}
	for _, c := range l {
		if c.jobID == jobID {
			coverage = c.finishedAt
		}
	}
	good, err := s.lastGoodBackups(ctx)
	if err != nil {
		return
	}
	metric = good[jobID]
	hist, err := s.recentStats(ctx, jobID, 0, "backup", "")
	return sched, coverage, metric, len(hist), err
}

// UseConsoleHost sets the host name and addresses of the console's computer
// (runOnConsoleHost) for a test.
func UseConsoleHost(host string, ips ...string) func() {
	saved := consoleHostIdentity
	consoleHostIdentity = func() (string, []string) { return host, ips }
	return func() { consoleHostIdentity = saved }
}

// RunOnConsoleHost is runOnConsoleHost for tests.
func (s *Server) RunOnConsoleHost(ctx context.Context, run Run, snapHost string) bool {
	return s.runOnConsoleHost(ctx, run, snapHost)
}

// UseTelegramAPI points Telegram channels at u (#178); it returns a
// function that restores the Bot API address.
func UseTelegramAPI(u string) func() {
	old := telegramAPI
	telegramAPI = u
	return func() { telegramAPI = old }
}

// FailRunReportPDF makes the PDF of a run's report fail (#107 follow-up);
// it returns a function that restores it.
func FailRunReportPDF() func() {
	old := runReportPDF
	runReportPDF = func(context.Context, *Report, *language, string) ([]byte, error) {
		return nil, errors.New("PDF broken for the test")
	}
	return func() { runReportPDF = old }
}

// SetMaxForeignSnapshots changes how many imported backups a run names
// (X7) and returns the function that restores it.
func SetMaxForeignSnapshots(n int) func() {
	old := maxForeignSnapshots
	maxForeignSnapshots = n
	return func() { maxForeignSnapshots = old }
}

// RetentionSkipNote is retentionSkipNote for tests.
func (s *Server) RetentionSkipNote(runID int64, res *api.RunResult) { s.retentionSkipNote(runID, res) }

// ReleaseRetentionHold is releaseRetentionHold for tests.
func (s *Store) ReleaseRetentionHold(ctx context.Context, id int64) error {
	runs, err := unreviewedRuns(ctx, s.db, id)
	if err != nil {
		return err
	}
	return s.releaseRetentionHold(ctx, id, holdRelease{Runs: runs})
}

// AddForeign is addForeign for tests.
func (s *Server) AddForeign(ctx context.Context, run *Run, ar *api.Run) error {
	return s.addForeign(ctx, run, ar)
}

// Migrate applies the migrations that are not applied yet (tests).
var Migrate = migrate

// ImportRepo is importRepo for tests.
func (s *Store) ImportRepo(ctx context.Context, t Target, base, dir string, sns []*repo.Snapshot) (int64, int, error) {
	return s.importRepo(ctx, t, base, dir, sns)
}

// SetMaxWizardPoints changes how many restore points the wizard looks at at
// once (tests); it returns a function that restores it.
func SetMaxWizardPoints(n int) func() {
	old := maxWizardPoints
	maxWizardPoints = n
	return func() { maxWizardPoints = old }
}

// SoftRemoveAgent is softRemoveAgent for tests.
func (s *Store) SoftRemoveAgent(ctx context.Context, id int64) error {
	_, err := s.softRemoveAgent(ctx, id)
	return err
}

// SQLRestorePoints is sqlRestorePoints for tests.
func (s *Store) SQLRestorePoints(ctx context.Context, full Run) []SQLRestorePoint {
	return s.sqlRestorePoints(ctx, full)
}

// ForgetProtectionForTest empties the caches of the protection settings.
func (s *Server) ForgetProtectionForTest() {
	s.reloadWebAccess()
	s.guard.reload()
	s.sessCache.mu.Lock()
	s.sessCache.at = time.Time{}
	s.sessCache.mu.Unlock()
}

func (s *Server) SessionSettingsForTest(ctx context.Context) SessionSettings {
	return s.sessionSettings(ctx)
}

func (s *Store) SaveLeftoversForTest(ctx context.Context, agentID int64, raw string) error {
	return s.saveLeftovers(ctx, agentID, json.RawMessage(raw))
}

func (s *Store) CountLeftoversForTest(ctx context.Context) int {
	return len(s.listLeftovers(ctx, time.Now()))
}

// ExecForTest runs one SQL statement.
func (s *Store) ExecForTest(ctx context.Context, sql string, args ...any) error {
	_, err := s.db.Exec(ctx, sql, args...)
	return err
}

// CheckAnomalyForTest compares a finished backup with the earlier ones.
func (s *Store) CheckAnomalyForTest(ctx context.Context, id int64) error {
	_, err := s.checkAnomaly(ctx, id)
	return err
}

// OldTOTPColumnForTest is the secret a console before 0.83 would use.
func (s *Store) OldTOTPColumnForTest(ctx context.Context, userID int64) (string, error) {
	var sealed string
	if err := s.db.QueryRow(ctx, `SELECT totp_secret FROM users WHERE id=$1`, userID).Scan(&sealed); err != nil {
		return "", err
	}
	return s.box.open(totpSeal, sealed)
}

// AddAppForTest adds an app as the request of session would.
func (s *Store) AddAppForTest(ctx context.Context, userID int64, session string) error {
	return s.addApp(ctx, userID, session, "late", newTOTPSecret(), 1, nil)
}

// ReconcileFactorsForTest is what every start does with the second factors.
func (s *Store) ReconcileFactorsForTest(ctx context.Context) error {
	return reconcileFactors(ctx, s.db)
}

// SealTOTPForTest seals a secret as the console stores it.
func (s *Store) SealTOTPForTest(secret string) string { return s.box.seal(totpSeal, secret) }

// CountFactorsForTest counts the apps and keys of a user.
func (s *Store) CountFactorsForTest(ctx context.Context, userID int64, n *int) error {
	return s.db.QueryRow(ctx, `SELECT count(*) FROM user_factors WHERE user_id=$1`, userID).Scan(n)
}

// CatchUpForTest repeats a run that was cut off, when its job asks for it.
func (s *Store) CatchUpForTest(ctx context.Context, runID int64) (int64, error) {
	return s.catchUpInterrupted(ctx, runID, time.Now())
}

// TagOriginsForTest is tagOrigins for tests.
func (s *Store) TagOriginsForTest(ctx context.Context, tag string) (*repo.Origins, error) {
	return s.tagOrigins(ctx, tag)
}

// JobOriginsForTest is jobOrigins.
func (s *Store) JobOriginsForTest(ctx context.Context, job int64) ([]repo.Origin, error) {
	return s.jobOrigins(ctx, job)
}

// QueueCopiesAfterRunForTest queues the copies that follow a finished run.
func (s *Store) QueueCopiesAfterRunForTest(ctx context.Context, job, run int64) ([]int64, error) {
	return s.QueueCopiesAfter(s.withLocalStart(ctx, run), job)
}

// ChainAfterRunForTest is chainAfterRun.
func (s *Store) ChainAfterRunForTest(ctx context.Context, run int64) ([]int64, error) {
	return s.chainAfterRun(ctx, run)
}

// LockPassForTest is one pass over the locked restore points.
func (s *Server) LockPassForTest(ctx context.Context) {
	s.lockPass(ctx)
	s.cleanups.Wait()
}

// WaitCleanups waits for deletions in the background.
func (s *Server) WaitCleanups() { s.cleanups.Wait() }

// AutoUpdateForTest offers release m and runs one pass of the automatic
// updates at now; request tells whether the helper was asked.
func (s *Server) AutoUpdateForTest(ctx context.Context, m *update.Manifest, now time.Time) (request bool, reason string) {
	s.upd.mu.Lock()
	s.upd.available, s.upd.raw, s.upd.sig = m, []byte("{}"), "x"
	s.upd.mu.Unlock()
	autoSettle = time.Millisecond
	s.autoUpdateTick(ctx, now)
	_, err := os.Stat(filepath.Join(s.upd.dir, "request.json"))
	var w autoWait
	_ = s.store.GetSetting(ctx, settingAutoWait, &w)
	return err == nil, w.Reason
}

// ForgetUpdateRequest takes the request away, as the helper does.
func (s *Server) ForgetUpdateRequest() { _ = os.Remove(filepath.Join(s.upd.dir, "request.json")) }

// UpdateDir is where the update helper finds its request.
func (s *Server) UpdateDir() string { return s.upd.dir }

// ReportUpdateResult is reportUpdateResult.
func (s *Server) ReportUpdateResult(ctx context.Context) { s.reportUpdateResult(ctx) }

// StartsHeld tells whether runs are held back for an update.
func (s *Store) StartsHeld() bool { return s.startsHeld() }

// HoldStarts is holdStarts.
func (s *Store) HoldStarts(d time.Duration) { s.holdStarts(d) }

// M365GoneAfter is m365GoneAfter.
func (s *Server) M365GoneAfter(ctx context.Context, run int64) { s.m365GoneAfter(ctx, run) }

// M365Forget is m365Forget.
func (s *Store) M365Forget(ctx context.Context, job int64) ([]string, error) {
	return s.m365Forget(ctx, job)
}

// LockedForTest is lockedSnapshots.
func (s *Store) LockedForTest(ctx context.Context) ([]string, error) { return s.lockedSnapshots(ctx) }

// NoteExtendedForTest is noteExtended.
func (s *Store) NoteExtendedForTest(ctx context.Context, target int64, url string, ids, missing []string, text string) error {
	return s.noteExtended(ctx, target, url, ids, missing, text)
}

// CommandOutputPrefixForTest starts the run errors with a command's output.
const CommandOutputPrefixForTest = commandOutputPrefix

// RepoVersionForTest is the version of a hardened repository the console
// knows; SetRepoVersionForTest sets it.
func (s *Server) RepoVersionForTest(id int64) string       { return s.repoVersions.get(id) }
func (s *Server) SetRepoVersionForTest(id int64, v string) { s.repoVersions.set(id, v) }

// CancelRequestsOfForTest is cancelRequestsOf.
func CancelRequestsOfForTest(s *Store, ctx context.Context, id int64) error {
	return s.cancelRequestsOf(ctx, id)
}

// ResumeCleanupsAtOnce lets clean-ups go on right after the start.
func ResumeCleanupsAtOnce(t interface{ Cleanup(func()) }) {
	after, wait := cleanupResumeAfter, cleanupResumeWait
	cleanupResumeAfter, cleanupResumeWait = 0, 0
	t.Cleanup(func() { cleanupResumeAfter, cleanupResumeWait = after, wait })
}

// CleanRunNumbersForTest looks through the stored runs, batch IDs at a time,
// and tells where it was when it stopped.
func (s *Store) CleanRunNumbersForTest(ctx context.Context, batch int64) (below int64, done bool, err error) {
	old := runNumbersBatch
	runNumbersBatch = batch
	defer func() { runNumbersBatch = old }()
	err = s.cleanRunNumbers(ctx)
	var st runNumbers
	if e := s.GetSetting(context.Background(), settingRunNumbers, &st); e != nil {
		return 0, false, e
	}
	return st.Below, st.Done, err
}

// CleanupStillWantedForTest is what a clean-up asks once it has the
// repository for itself.
func (s *Store) CleanupStillWantedForTest(ctx context.Context, id int64) error {
	return s.cleanupWanted(ctx, id)
}

// DeleteSnapshotsForTest removes restore points as deleteInBackground does,
// without what follows once the space is freed.
func (s *Server) DeleteSnapshotsForTest(ctx context.Context, t Target, url string, ids []string) (string, []string) {
	detail, removed, _ := s.deleteSnapshots(ctx, t, url, ids)
	return detail, removed
}

// ToAPIRunForTest is what the agent gets for a run.
func (s *Server) ToAPIRunForTest(ctx context.Context, id int64) (*api.Run, error) {
	run, err := s.store.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.toAPIRun(ctx, &run)
}

// SQLRestorePointsForTest is sqlRestorePoints.
func (s *Store) SQLRestorePointsForTest(ctx context.Context, full Run) []SQLRestorePoint {
	return s.sqlRestorePoints(ctx, full)
}

// ScanTargetForTest counts the backups in folders of enrolled agents that a
// search on t offers.
func (s *Server) ScanTargetForTest(ctx context.Context, t Target) (offered int, err error) {
	res, err := s.scanTarget(ctx, t)
	for _, f := range res.Enrolled {
		offered += f.Backups
	}
	return offered, err
}

// DirectorySignIn is the sign-in of a person of a directory or provider.
func (s *Store) DirectorySignIn(ctx context.Context, source, id, name, email, role string) error {
	_, _, err := s.directoryUser(ctx, source, directoryPerson{ID: id, Typed: name, Email: email, Role: role}, nil)
	return err
}

// EndDirectorySessions is endDirectorySessions for tests.
func (s *Store) EndDirectorySessions(ctx context.Context, source string) error {
	return s.endDirectorySessions(ctx, source)
}

// M365RightsAfter is m365RightsAfter.
func (s *Server) M365RightsAfter(ctx context.Context, run int64) { s.m365RightsAfter(ctx, run) }

// M365AppRefusal is m365AppRefusal for the payload of a request.
func (s *Server) M365AppRefusal(ctx context.Context, payload string) error {
	return s.m365AppRefusal(ctx, Approval{Payload: []byte(payload)}.JobChange())
}

// SSOSavedMsg and TokenStops are ssoSavedMsg and tokenStopAttention for tests.
func (s *Server) SSOSavedMsg(r *http.Request, since time.Time) string {
	return s.ssoSavedMsg(r, "Saved.", since)
}

func (s *Server) TokenStops(ctx context.Context) (out []string) {
	for _, a := range s.tokenStopAttention(ctx, languages[0], time.Now()) {
		out = append(out, a.Detail)
	}
	return out
}

// NotifyBlock is notifyBlock for tests.
func (s *Server) NotifyBlock(ip string) { s.notifyBlock(ip, time.Now().Add(time.Hour), 1, "test") }

// SaveSSO is saveSSO for tests.
func (s *Store) SaveSSO(ctx context.Context, c SSOSettings) error { return s.saveSSO(ctx, c, "") }
