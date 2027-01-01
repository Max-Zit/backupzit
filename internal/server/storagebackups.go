package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// Backups per storage target other than VM backups (#89): files, disk
// images, Linux systems, databases, NAS shares and Microsoft 365, with
// copies of them, grouped by computer and job. Like the VM backups page
// (#73) it lists what the console knows about the target, also backups of
// jobs that were deleted ("no job"), and deletes restore points with the
// same safety rules: password or two-factor code, four-eyes approval,
// refused while retention is paused after a suspicious backup or a VM runs
// from a backup in the same repository, and only on storage the console
// reaches itself. Each such restore point holds one job's backup, so
// deleting it touches no other job's history. Database backups are kept
// as a chain (a log backup needs the full backup before it): while their
// job exists only its retention removes them.

// backupPoint is one restore point of a job on a target.
type backupPoint struct {
	RunID      int64
	Time       time.Time
	SnapshotID string
	Repo       string
	Status     string
	Copy       bool
	Log        bool   // a database log backup
	Size       uint64 // data the backup protects
	New        uint64 // new data it uploaded
	Chain      bool   // a database backup: part of a chain
	JobGone    bool
	Held       bool // retention of its job is paused after a suspicious backup
}

// CanDelete reports whether the point can be deleted from the page.
func (p backupPoint) CanDelete() bool { return !p.Chain || p.JobGone }

// storedBackup is the restore points of one job (or of a deleted job) of
// one computer in one repository of a target.
type storedBackup struct {
	Hostname string
	Job      string
	JobID    int64 // 0: the job was deleted
	Type     string
	Repo     string
	Points   []backupPoint
}

// NoJob reports backups whose job was deleted: no retention removes them.
func (b storedBackup) NoJob() bool { return b.JobID == 0 }

// Deletable is the number of restore points that can be deleted here.
func (b storedBackup) Deletable() int {
	n := 0
	for _, p := range b.Points {
		if p.CanDelete() {
			n++
		}
	}
	return n
}

// Chain reports database backups kept as a chain by the job's retention.
func (b storedBackup) Chain() bool {
	return len(b.Points) > 0 && b.Points[0].Chain && !b.NoJob()
}

func (b storedBackup) Newest() time.Time { return b.Points[0].Time }
func (b storedBackup) Oldest() time.Time { return b.Points[len(b.Points)-1].Time }

// backupRunKinds are the runs whose restore points the page lists (copies
// of VM backups are on the VM backups page).
const backupRunKinds = `('backup','image-backup','system-backup','sql-backup','sql-log','copy')`

// runKindTitle names the type of a backup whose job is gone.
func runKindTitle(kind string) string {
	switch kind {
	case api.KindImageBackup:
		return jobKindTitle(JobImage)
	case api.KindSystemBackup:
		return jobKindTitle(JobSystem)
	case api.KindSQLBackup, api.KindSQLLog:
		return jobKindTitle(JobSQL)
	case api.KindCopy:
		return jobKindTitle(JobCopy)
	}
	return jobKindTitle(JobFiles)
}

// storageBackups lists the backups other than VM backups on a target:
// jobs without a job first, then by computer and job; newest restore
// points first.
func (s *Store) storageBackups(ctx context.Context, targetID int64) ([]storedBackup, error) {
	rows, err := s.db.Query(ctx, `SELECT r.id, r.kind, r.status, r.repo_url, r.snapshot_id, COALESCE(r.finished_at, r.started_at, r.queued_at),
			r.details, r.stats, COALESCE(j.name, NULLIF(r.job_name,''), ''), COALESCE(j.id, 0), COALESCE(sel.kind, ''), `+agentNameSQL+`,
			COALESCE(j.retention_hold, false) OR COALESCE(sel.retention_hold, false)
		FROM runs r JOIN agents a ON a.id=r.agent_id LEFT JOIN jobs j ON j.id=r.job_id
			LEFT JOIN jobs sel ON sel.id = CASE WHEN r.kind='copy' THEN j.source_job_id ELSE j.id END
		WHERE r.target_id=$1 AND r.status IN ('success','warning') AND r.snapshot_id<>'' AND NOT r.expired
			AND r.kind IN `+backupRunKinds+`
		ORDER BY 6 DESC, r.id DESC`, targetID)
	if err != nil {
		return nil, err
	}
	type row struct {
		id                          int64
		kind, status, repoURL, snap string
		at                          time.Time
		details, stats              []byte
		job                         string
		jobID                       int64
		selKind, host               string
		held                        bool
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.id, &x.kind, &x.status, &x.repoURL, &x.snap, &x.at, &x.details, &x.stats, &x.job, &x.jobID, &x.selKind, &x.host, &x.held)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	byKey := map[string]*storedBackup{}
	var order []string
	for _, x := range list {
		var d vmBackupDetails
		if x.selKind == JobVM || (len(x.details) > 0 && json.Unmarshal(x.details, &d) == nil && len(d.Guests) > 0) {
			continue // a copy of a VM backup: on the VM backups page
		}
		jobKey := x.job
		if x.jobID != 0 {
			jobKey = strconv.FormatInt(x.jobID, 10)
		}
		key := x.repoURL + "\x00" + x.host + "\x00" + jobKey
		b := byKey[key]
		if b == nil {
			title := runKindTitle(x.kind)
			if x.selKind != "" {
				title = jobKindTitle(x.selKind)
			}
			b = &storedBackup{Hostname: x.host, Job: x.job, JobID: x.jobID, Type: title, Repo: x.repoURL}
			byKey[key] = b
			order = append(order, key)
		}
		var st struct {
			Bytes       uint64 `json:"bytes"`
			BytesStored uint64 `json:"bytes_stored"`
		}
		_ = json.Unmarshal(x.stats, &st)
		chain := x.kind == api.KindSQLBackup || x.kind == api.KindSQLLog || x.selKind == JobSQL
		b.Points = append(b.Points, backupPoint{RunID: x.id, Time: x.at, SnapshotID: x.snap, Repo: x.repoURL, Status: x.status,
			Copy: x.kind == api.KindCopy, Log: x.kind == api.KindSQLLog, Size: st.Bytes, New: st.BytesStored,
			Chain: chain, JobGone: x.jobID == 0, Held: x.held})
	}
	out := make([]storedBackup, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.NoJob() != b.NoJob() {
			return a.NoJob()
		}
		if ha, hb := strings.ToLower(a.Hostname), strings.ToLower(b.Hostname); ha != hb {
			return ha < hb
		}
		return strings.ToLower(a.Job) < strings.ToLower(b.Job)
	})
	return out, nil
}

func (s *Server) handleTargetBackups(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	list, err := s.store.storageBackups(r.Context(), id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	noJob := 0
	for _, b := range list {
		if b.NoJob() {
			noJob++
		}
	}
	empty, err := s.store.emptyRepos(r.Context(), id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "target_backups", pageData{Title: "Backups", Nav: "targets", User: user, Data: map[string]any{
		"Target": t, "Backups": list, "NoJob": noJob, "Deletable": vmDeleteRefusal(t) == "", "Empty": empty}})
}

// backupDelete is the request to delete restore points of a job (also the
// payload of a four-eyes request). Job names the jobs, from the points.
type backupDelete struct {
	Runs []int64 `json:"runs"`
	Job  string  `json:"job"`
}

func (s *Server) handleTargetBackupsDelete(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id, _ := pathID(r)
	back := fmt.Sprintf("/targets/%d/backups", id)
	l := requestLanguage(r)
	t, err := s.store.GetTarget(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if why := vmDeleteRefusal(t); why != "" {
		redirectErr(w, r, back, errors.New(l.T("The console cannot delete backups here: %s.", l.T(why))))
		return
	}
	_ = r.ParseForm()
	var d backupDelete
	for _, v := range r.Form["run"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && !slices.Contains(d.Runs, n) {
			d.Runs = append(d.Runs, n)
		}
	}
	if len(d.Runs) == 0 {
		redirectErr(w, r, back, errors.New(l.T("Tick the restore points to delete.")))
		return
	}
	_, names, err := s.store.backupDeletePoints(ctx, id, d)
	if err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	d.Job = names
	if err := s.confirmIdentity(r); err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	if s.needsApproval(w, r, back, "storage.backup_delete", id, fmt.Sprintf("%s: %s (%d)", t.Name, d.Job, len(d.Runs)), d) {
		return
	}
	if err := s.startBackupDelete(ctx, t, d, user, s.guard.ClientIP(r)); err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	redirectMsg(w, r, back, l.T("The restore points are being deleted on the storage; the audit log shows the result."))
}

// errDeleteChain: database backups of an existing job are removed by its
// retention only, so the log chain stays restorable. English catalog key.
var errDeleteChain = errors.New("a restore point is no longer there, or it is a database backup of an existing job: the job's retention removes it, so the log chain stays restorable")

// backupDeletePoints checks a deletion: every run is a backup listed on the
// page (not a VM backup), still kept, deletable (database backups only when
// their job is gone) and neither held nor in a repository an instant VM
// uses. It returns the snapshots per repository and the names of the jobs
// (computer: job) whose backups go. It runs again when an approval is
// carried out.
func (s *Store) backupDeletePoints(ctx context.Context, targetID int64, d backupDelete) (map[string][]string, string, error) {
	list, err := s.storageBackups(ctx, targetID)
	if err != nil {
		return nil, "", err
	}
	type point struct {
		backupPoint
		name string
	}
	ok := map[int64]point{}
	for _, b := range list {
		name := b.Hostname + ": " + b.Job
		if b.Job == "" {
			name = b.Hostname
		}
		for _, p := range b.Points {
			if p.CanDelete() {
				ok[p.RunID] = point{p, name}
			}
		}
	}
	out := map[string][]string{}
	var names []string
	for _, id := range d.Runs {
		p, found := ok[id]
		if !found {
			return nil, "", errDeleteChain
		}
		if p.Held {
			return nil, "", errDeleteHold
		}
		if _, checked := out[p.Repo]; !checked {
			if err := s.deleteBlocked(ctx, targetID, p.Repo); err != nil {
				return nil, "", err
			}
		}
		if err := s.lockedIn(ctx, targetID, p.Repo, []string{p.SnapshotID}); err != nil {
			return nil, "", err
		}
		out[p.Repo] = append(out[p.Repo], p.SnapshotID)
		if !slices.Contains(names, p.name) {
			names = append(names, p.name)
		}
	}
	return out, strings.Join(names, ", "), nil
}

// startBackupDelete removes the snapshots in the background and records
// the result in the audit log.
func (s *Server) startBackupDelete(ctx context.Context, t Target, d backupDelete, by, remote string) error {
	repos, names, err := s.store.backupDeletePoints(ctx, t.ID, d)
	if err != nil {
		return err
	}
	d.Job = names
	_, _ = s.store.AppendAudit(ctx, by, "storage.backup_delete", fmt.Sprintf("%s on %s: %d restore points", d.Job, t.Name, len(d.Runs)), remote)
	s.deleteInBackground(t, repos, d.Job, by, remote, "storage.backups", "backups")
	return nil
}

// executeBackupDelete carries out an approved deletion.
func (s *Server) executeBackupDelete(ctx context.Context, ap Approval) error {
	t, err := s.store.GetTarget(ctx, ap.ObjectID)
	if err != nil {
		return err
	}
	var d backupDelete
	if err := json.Unmarshal(ap.Payload, &d); err != nil {
		return err
	}
	if why := vmDeleteRefusal(t); why != "" {
		return errors.New(why)
	}
	return s.startBackupDelete(ctx, t, d, ap.RequestedBy, "")
}

// emptyRepo is a repository on a target that once held backups but has no
// restore point left (#126): neither listed with its backups nor offered by
// Find existing backups while it is known.
type emptyRepo struct {
	RepoURL   string
	Hostname  string
	AgentGone bool // the agent was removed (Find existing backups can add the folder again)
	Last      time.Time
	// RecoverUntil: a files backup in it that failed or was cancelled can
	// still be recovered until then (#151; zero: none). The repository is
	// not deleted before (0.75 review S3).
	RecoverUntil time.Time
}

// emptyRepos lists the repositories on targetID whose backups are all
// deleted or expired. An interrupted backup whose agent reported that its
// recover note names no finished folder (noted_folders 0) has nothing to
// recover (its run page offers nothing either) and does not keep the
// repository; one without that report (older agents, runs the console
// ended) still does. The deletion itself checks the notes on the storage.
func (s *Store) emptyRepos(ctx context.Context, targetID int64) ([]emptyRepo, error) {
	rows, err := s.db.Query(ctx, `SELECT r.repo_url, `+agentNameSQL+`, a.removed_at IS NOT NULL, max(COALESCE(r.finished_at, r.started_at, r.queued_at)),
			max(r.finished_at) FILTER (WHERE r.kind='backup' AND r.status IN ('failed','cancelled') AND r.snapshot_id=''
				AND r.recover_state='' AND r.finished_at > $2 AND COALESCE(r.details->'noted_folders', 'null'::jsonb) <> '0'::jsonb)
		FROM runs r JOIN agents a ON a.id=r.agent_id
		WHERE r.target_id=$1 AND r.repo_url<>'' AND (r.kind IN `+backupRunKinds+` OR r.kind='vm-backup')
		GROUP BY r.repo_url, 2, 3
		HAVING bool_or(r.kind<>'vm-backup') AND bool_and(r.expired OR r.status NOT IN ('success','warning') OR r.snapshot_id='')
			AND NOT EXISTS (SELECT 1 FROM repo_deletions d WHERE d.target_id=$1 AND d.repo_url=r.repo_url
				AND d.deleted_at >= max(COALESCE(r.finished_at, r.started_at, r.queued_at)))
		ORDER BY 2, 1`, targetID, time.Now().Add(-repo.RecoverGrace))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []emptyRepo
	for rows.Next() {
		var e emptyRepo
		var last, failed *time.Time
		if err := rows.Scan(&e.RepoURL, &e.Hostname, &e.AgentGone, &last, &failed); err != nil {
			return nil, err
		}
		if last != nil {
			e.Last = *last
		}
		if failed != nil {
			e.RecoverUntil = failed.Add(repo.RecoverGrace)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// handleTargetStored serves GET /targets/{id}/stored, the Backups button of the
// storage list: the tab with the VMs when there is nothing on the other one.
func (s *Server) handleTargetStored(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	if _, err := s.store.GetTarget(r.Context(), id); err != nil {
		http.NotFound(w, r)
		return
	}
	list, err := s.store.storageBackups(r.Context(), id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	tab := "backups"
	if len(list) == 0 {
		vms, err := s.store.storageVMs(r.Context(), id)
		if err != nil {
			s.serverError(w, err)
			return
		}
		if len(vms) > 0 {
			tab = "vms"
		}
	}
	http.Redirect(w, r, fmt.Sprintf("/targets/%d/%s", id, tab), http.StatusSeeOther)
}
