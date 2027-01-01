package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
)

const settingRestoreTests = "restore_tests"

// RestoreTestSettings control automatic restore tests: periodically each
// job's newest backup is partly restored and verified by its agent.
type RestoreTestSettings struct {
	Enabled bool   `json:"enabled"`
	Every   string `json:"every"`  // "weekly" | "monthly"
	Files   int    `json:"files"`  // random files per test
	MaxMB   int    `json:"max_mb"` // size limit of the sample
	Blocks  int    `json:"blocks"` // random blocks for disk images
	// BootVMs starts the Proxmox VMs of VM backups isolated from the network
	// and waits up to BootMinutes for their guest agent.
	BootVMs     bool `json:"boot_vms"`
	BootMinutes int  `json:"boot_minutes"`
	// CheckEvery reads all stored data of every repository: "off",
	// "monthly" or "quarterly"; CheckCloud includes S3 and Azure targets
	// (downloading everything costs there).
	CheckEvery string `json:"check_every"`
	CheckCloud bool   `json:"check_cloud"`
	// CheckWindow: scheduled checks start only on CheckDays (0=Sunday) from
	// CheckFrom to CheckTo o'clock, one per storage at a time (#224).
	CheckWindow bool  `json:"check_window,omitempty"`
	CheckDays   []int `json:"check_days,omitempty"`
	CheckFrom   int   `json:"check_from,omitempty"`
	CheckTo     int   `json:"check_to,omitempty"`
	// CheckSince is when checks were turned on or made more frequent: no
	// check is overdue before it had its time from then on.
	CheckSince time.Time `json:"check_since,omitzero"`
}

var defaultRestoreTests = RestoreTestSettings{Enabled: true, Every: "weekly", Files: 10, MaxMB: 100, Blocks: 100, BootMinutes: 5, CheckEvery: "monthly"}

func (x RestoreTestSettings) Validate() error {
	if x.Every != "weekly" && x.Every != "monthly" {
		return errors.New("choose weekly or monthly")
	}
	if x.Files < 1 || x.Files > 1000 || x.MaxMB < 1 || x.MaxMB > 100000 || x.Blocks < 1 || x.Blocks > 100000 {
		return errors.New("sample sizes are out of range")
	}
	if x.CheckEvery != "off" && x.CheckEvery != "monthly" && x.CheckEvery != "quarterly" {
		return errors.New("choose how often the stored data is checked")
	}
	if err := x.validateCheckWindow(); err != nil {
		return err
	}
	if x.BootMinutes < 1 || x.BootMinutes > 60 {
		return errors.New("the boot test waits between 1 and 60 minutes")
	}
	return nil
}

// weakerThan tells whether x tests or checks less than cur in any way: less
// often, a smaller sample, no boot tests, no cloud storage, or fewer hours of
// the week in which a check may start.
func (x RestoreTestSettings) weakerThan(cur RestoreTestSettings) bool {
	if cur.Enabled && (!x.Enabled || x.interval() > cur.interval() ||
		x.Files < cur.Files || x.MaxMB < cur.MaxMB || x.Blocks < cur.Blocks || cur.BootVMs && !x.BootVMs) {
		return true
	}
	rank := map[string]int{"off": 0, "quarterly": 1, "monthly": 2}
	if rank[cur.CheckEvery] == 0 { // no checks that could become fewer
		return false
	}
	return rank[x.CheckEvery] < rank[cur.CheckEvery] || cur.CheckCloud && !x.CheckCloud || x.losesCheckHours(cur)
}

func (x RestoreTestSettings) interval() time.Duration {
	if x.Every == "monthly" {
		return 30 * 24 * time.Hour
	}
	return 7 * 24 * time.Hour
}

func (s *Store) restoreTestSettings(ctx context.Context) RestoreTestSettings {
	x := defaultRestoreTests
	err := s.GetSetting(ctx, settingRestoreTests, &x)
	if x.BootMinutes == 0 {
		x.BootMinutes = defaultRestoreTests.BootMinutes // saved before boot tests existed
	}
	if err != nil || x.Validate() != nil {
		return defaultRestoreTests
	}
	return x
}

// QueueRestoreTest creates a restore test of the newest usable backup of
// a job (for copy jobs: of the newest copy).
func (s *Store) QueueRestoreTest(ctx context.Context, jobID int64, trigger string) (int64, error) {
	var b struct {
		agentID, targetID          int64
		jobKind, repoURL, snapshot string
	}
	// On the job's agent (M-N4): the newest run may be a part of a further
	// VMware proxy that is offline or removed now; the test reads the backup
	// from the repository, which every proxy of the connection can.
	err := s.db.QueryRow(ctx, newestTestable, jobID, 0).Scan(&b.agentID, &b.jobKind, &b.targetID, &b.repoURL, &b.snapshot)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errors.New("the job has no backup to test yet")
	}
	if err != nil {
		return 0, err
	}
	// An agent in user mode no longer runs the job's kind (one that needs
	// root): no restore test either, which would fail every week (0.77 F3);
	// the scheduled tests skip the job.
	if a, err := s.GetAgent(ctx, b.agentID); err == nil {
		if err := userModeJobErr(a, b.jobKind); err != nil {
			return 0, err
		}
	}
	id, err := s.insertRunOnce(ctx, fmt.Sprintf("verify:%d", jobID), `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id)
		SELECT $1,$2,'verify',$3,$4,$5,$6
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE job_id=$2 AND kind='verify' AND status IN ('queued','running'))
		RETURNING id`, b.agentID, jobID, trigger, b.repoURL, b.targetID, b.snapshot)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrRunActive
	}
	return id, err
}

// cancelledByConsoleSQL is an SQL condition on a run (alias $A): the
// console cancelled it itself, without a user (before 0.63 the backup
// window cancelled restore tests and checks). Such a run does not count as
// a test or check done (MED 9); one a user cancelled does for a day, or it
// would be queued again a moment later. Not longer: whoever may start backups
// could keep storage unchecked for months (0.88, cancelattention.go).
const cancelledByConsoleSQL = `($A.status='cancelled' AND ($A.cancel_by IS NULL OR $A.cancel_at < now() - interval '1 day'))`

func cancelledByConsole(alias string) string {
	return strings.ReplaceAll(cancelledByConsoleSQL, "$A", alias)
}

// An interrupted restore test or data check (the computer was switched off in
// the middle) says nothing about the backups: it is repeated after a day, a few
// times in an interval.
const (
	interruptedWait  = 24 * time.Hour
	interruptedTries = 4 // in one interval, the first one included
)

// interrupted is an SQL condition on a run (alias): it ended with its agent,
// without a result.
func interrupted(alias string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	return "(" + alias + ".status='failed' AND (" + alias + ".stale_failed OR " + alias + ".message IN (" +
		quote(api.AgentStoppedMessage) + ", " + quote(orphanMessage) + ", " + quote(staleMessage) + ")))"
}

// triesSQL is a query of the tests or checks (runs of kind) by key, a list of
// columns: last is when one was queued last, held that none is to be queued now.
// One queued since parameter $since holds; those the console cancelled itself
// do not, and interrupted ones only since parameter $retry or once there are
// interruptedTries of them. Read once for all keys: asked for each run of a
// long history it took minutes.
func triesSQL(kind, key string, since, retry int) string {
	recent := fmt.Sprintf("c.queued_at > $%d", since)
	return fmt.Sprintf(`SELECT %s, max(c.queued_at) AS last,
			bool_or(%s AND NOT %s AND NOT %s) OR bool_or(%s AND COALESCE(c.finished_at, c.queued_at) > $%d)
				OR count(*) FILTER (WHERE %s AND %s) >= %d AS held
		FROM runs c WHERE c.kind='%s' GROUP BY %s`,
		key, recent, cancelledByConsole("c"), interrupted("c"), interrupted("c"), retry,
		recent, interrupted("c"), interruptedTries, kind, key)
}

// queueDueRestoreTests queues tests for jobs not tested within the interval,
// while the job's backup window (if it has one) is open (MED 9).
func (s *Store) queueDueRestoreTests(ctx context.Context, now time.Time) ([]int64, error) {
	x := s.restoreTestSettings(ctx)
	if !x.Enabled {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `WITH tries AS MATERIALIZED (`+triesSQL(api.KindVerify, "c.job_id", 1, 3)+`)
		SELECT j.id FROM jobs j LEFT JOIN tries t ON t.job_id=j.id WHERE j.enabled AND NOT COALESCE(t.held, false) AND NOT `+jobWindowClosed(2)+`
		AND EXISTS (SELECT 1 FROM runs b WHERE b.job_id=j.id AND b.kind IN `+testedKinds+`
			AND b.status IN ('success','warning') AND b.snapshot_id<>'' AND NOT b.expired)`,
		now.Add(-x.interval()), now.Hour(), now.Add(-interruptedWait))
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	var queued []int64
	for _, id := range ids {
		rid, err := s.QueueRestoreTest(ctx, id, "schedule")
		if err != nil {
			continue
		}
		queued = append(queued, rid)
	}
	return queued, nil
}

func (s *Server) handleJobTest(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/jobs/%d", id)
	rid, err := s.store.QueueRestoreTest(r.Context(), id, "manual")
	if errors.Is(err, ErrRunActive) {
		redirectErr(w, r, back, errors.New("a restore test of this job is already queued"))
		return
	}
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "job.test", "job %d, run %d", id, rid) // as the API does (L-7)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Restore test queued.")
}

func (s *Server) handleSettingsRestoreTests(w http.ResponseWriter, r *http.Request, _ string) {
	atoi := func(k string) int { n, _ := strconv.Atoi(r.FormValue(k)); return n }
	x := RestoreTestSettings{Enabled: r.FormValue("enabled") == "on", Every: r.FormValue("every"),
		Files: atoi("files"), MaxMB: atoi("max_mb"), Blocks: atoi("blocks"),
		BootVMs: r.FormValue("boot_vms") == "on", BootMinutes: atoi("boot_minutes"),
		CheckEvery: r.FormValue("check_every"), CheckCloud: r.FormValue("check_cloud") == "on"}
	cur := s.store.restoreTestSettings(r.Context())
	x.checkWindowForm(r, cur)
	if r.FormValue("check_every") == "" { // a form without the data check keeps it
		x.CheckEvery, x.CheckCloud = cur.CheckEvery, cur.CheckCloud
	}
	x.CheckSince = cur.CheckSince
	if x.CheckEvery != cur.CheckEvery || x.CheckCloud && !cur.CheckCloud {
		x.CheckSince = s.clock()
	}
	if err := x.Validate(); err != nil {
		redirectErr(w, r, "/settings/tests", err)
		return
	}
	if x.weakerThan(cur) { // nobody would notice that backups went bad
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, "/settings/tests", err)
			return
		}
	}
	if err := s.store.SetSetting(r.Context(), settingRestoreTests, x); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "settings.restore_tests", "enabled=%v every=%s files=%d check=%s window=%v days=%v hours=%d-%d", x.Enabled, x.Every, x.Files, x.CheckEvery, x.CheckWindow, x.CheckDays, x.CheckFrom, x.CheckTo)
	redirectMsg(w, r, "/settings/tests", "Restore test settings saved.")
}

// agentInUserMode tells whether the agent with this ID runs in user mode.
func (s *Store) agentInUserMode(ctx context.Context, agentID int64) bool {
	a, err := s.GetAgent(ctx, agentID)
	return err == nil && a.UserMode
}

// addVerifyParams sets the sample size of a restore test run.
func (s *Server) addVerifyParams(ctx context.Context, run Run, ar *api.Run) {
	x := s.store.restoreTestSettings(ctx)
	ar.VerifyFiles, ar.VerifyMaxBytes, ar.VerifyBlocks = x.Files, uint64(x.MaxMB)<<20, x.Blocks // #nosec G115 -- sizes and counts for display and statistics, not negative
	// A boot test needs root: never on an agent in user mode (0.77 F3).
	if !x.BootVMs || s.store.agentInUserMode(ctx, run.AgentID) {
		return
	}
	ar.VerifyBootSeconds = x.BootMinutes * 60
	if run.JobID == nil {
		return
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.Kind != JobVM {
		return
	}
	// The job's checks inside the booted VMs and the oldest kept backup
	// (0.61; older agents ignore both).
	checks, _ := pve.ParseChecks(j.Options.BootChecks)
	for _, c := range checks {
		ar.VerifyBootChecks = append(ar.VerifyBootChecks, api.BootCheck{VMID: c.VMID, Kind: c.Kind, Value: c.Value})
	}
	if j.Options.BootOldest {
		ar.VerifyBootAlso = s.store.oldestKeptBackup(ctx, j.ID, run.RepoURL, run.SnapshotID)
	}
}

// oldestKeptBackup is the oldest backup of a job in repository repoURL that
// retention still keeps, other than except ("" when there is none).
func (s *Store) oldestKeptBackup(ctx context.Context, jobID int64, repoURL, except string) string {
	var id string
	_ = s.db.QueryRow(ctx, `SELECT snapshot_id FROM runs WHERE job_id=$1 AND kind='vm-backup' AND status IN ('success','warning')
		AND snapshot_id<>'' AND snapshot_id<>$3 AND NOT expired AND repo_url=$2 ORDER BY finished_at ASC LIMIT 1`, jobID, repoURL, except).Scan(&id)
	return id
}

// bootVerified tells when a boot test last showed that backup snapshot
// booted and passed its checks (zero: never).
func (s *Store) bootVerified(ctx context.Context, snapshot string) time.Time {
	var at *time.Time
	if snapshot == "" {
		return time.Time{}
	}
	b, _ := json.Marshal([]map[string]any{{"snapshot": snapshot, "passed": true}})
	_ = s.db.QueryRow(ctx, `SELECT max(finished_at) FROM runs WHERE kind='verify' AND details->'boot' @> $1::jsonb`, string(b)).Scan(&at)
	if at == nil {
		return time.Time{}
	}
	return *at
}

// bootTests are the VM boot results of a restore test run.
func bootTests(run Run) []pve.BootResult {
	if run.Kind != api.KindVerify || len(run.Details) == 0 {
		return nil
	}
	var d struct {
		Boot []pve.BootResult `json:"boot"`
	}
	_ = json.Unmarshal(run.Details, &d)
	return d.Boot
}

// refreshVerify gives a restore test that waited the job's newest backup when
// the one it was queued for is gone meanwhile (a job that keeps one backup and
// ran again before the test): the test would only fail with "not found".
func (s *Store) refreshVerify(ctx context.Context, run *Run) error {
	if run.JobID == nil {
		return nil
	}
	var gone bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE job_id=$1 AND snapshot_id=$2 AND kind<>'verify' AND expired)
		AND NOT EXISTS (SELECT 1 FROM runs WHERE job_id=$1 AND snapshot_id=$2 AND kind<>'verify' AND NOT expired)`, *run.JobID, run.SnapshotID).Scan(&gone); err != nil || !gone {
		return err
	}
	var agent, target int64
	var kind, url, snapshot string
	err := s.db.QueryRow(ctx, newestTestable, *run.JobID, run.ID).Scan(&agent, &kind, &target, &url, &snapshot)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("the backup this test was meant for was removed by the job's retention, and there is no newer one yet")
	}
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE runs SET target_id=$2, repo_url=$3, snapshot_id=$4 WHERE id=$1`, run.ID, target, url, snapshot); err != nil {
		return err
	}
	run.TargetID, run.RepoURL, run.SnapshotID = &target, url, snapshot
	return nil
}

// testedKinds are the runs whose backups restore tests read. Not the log
// backups of databases: they come every few minutes, so the full backup would
// never be tested.
const testedKinds = `('backup','image-backup','vm-backup','system-backup','copy','sql-backup')`

// newestTestable is the newest backup of job $1 that a restore test can read,
// with the job's agent and kind. Of a start split over several proxies the
// part whose last test is the longest ago: they hold different VMs. $2 is the
// test that asks (0: a new one).
const newestTestable = `WITH good AS (SELECT r.id, r.batch, r.part, r.target_id, r.repo_url, r.snapshot_id, r.finished_at FROM runs r
		WHERE r.job_id=$1 AND r.kind IN ` + testedKinds + ` AND r.status IN ('success','warning')
		AND r.snapshot_id<>'' AND NOT r.expired AND r.target_id IS NOT NULL),
	newest AS (SELECT id, batch FROM good ORDER BY finished_at DESC LIMIT 1)
	SELECT j.agent_id, j.kind, g.target_id, g.repo_url, g.snapshot_id FROM good g JOIN newest n ON g.id=n.id OR g.batch=n.batch JOIN jobs j ON j.id=$1
	ORDER BY CASE WHEN g.part<>'' THEN (SELECT max(v.queued_at) FROM runs v WHERE v.job_id=$1 AND v.kind='verify' AND v.id<>$2
		AND EXISTS (SELECT 1 FROM runs b WHERE b.job_id=$1 AND b.kind<>'verify' AND b.part=g.part AND b.snapshot_id=v.snapshot_id)) END NULLS FIRST,
		g.finished_at DESC LIMIT 1`
