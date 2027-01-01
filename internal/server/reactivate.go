package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// recoveredPoint is a restore point the console lists as deleted or
// expired whose backup is on the storage again (#185): brought back on a
// hardened repository (backupzit-repo undelete) or from the locked
// versions of an S3 bucket. Find existing backups offers to reactivate it: the same
// run becomes a restore point again, nothing is added.
type recoveredPoint struct {
	RunID    int64
	Dir      string
	Hostname string
	Job      string
	Time     time.Time
	// RetentionRemoves: the job's retention no longer keeps a restore
	// point this old, so the job's next backup removes it again.
	RetentionRemoves bool
}

// recoveredSQL selects the runs in one repository folder that the console
// lists as deleted or expired while their snapshot is on the storage again
// ($3: the snapshot IDs there), one per snapshot, none whose snapshot
// another run there still lists. $4 > 0 keeps only that agent's runs.
const recoveredSQL = `SELECT DISTINCT ON (r.snapshot_id) r.id, r.snapshot_id, r.job_id, COALESCE(j.name, NULLIF(r.job_name,''), ''), ` + agentNameSQL + `, r.part
	FROM runs r JOIN agents a ON a.id=r.agent_id LEFT JOIN jobs j ON j.id=r.job_id
	WHERE r.target_id=$1 AND r.repo_url=$2 AND r.expired AND r.snapshot_id = ANY($3)
	AND r.status IN ('success','warning') AND (r.kind IN ` + backupRunKinds + ` OR r.kind='vm-backup')
	AND ($4::bigint = 0 OR r.agent_id=$4)
	AND NOT EXISTS (SELECT 1 FROM runs o WHERE o.repo_url=r.repo_url AND o.snapshot_id=r.snapshot_id AND NOT o.expired)
	ORDER BY r.snapshot_id, r.id DESC`

// recoveredRun is one row of recoveredSQL.
type recoveredRun struct {
	recoveredPoint
	snapshotID string
	jobID      *int64
	part       string
}

// recoveredRuns are the runs of recoveredSQL for the folder dir on t (in
// base, the location the folder was found in) holding sns.
func recoveredRuns(ctx context.Context, q runQuerier, t Target, base, dir string, sns []*repo.Snapshot, onlyAgent int64) ([]recoveredRun, error) {
	if len(sns) == 0 {
		return nil, nil
	}
	byID := map[string]*repo.Snapshot{}
	ids := make([]string, 0, len(sns))
	for _, sn := range sns {
		byID[sn.ID.String()] = sn
		ids = append(ids, sn.ID.String())
	}
	rows, err := q.Query(ctx, recoveredSQL, t.ID, repoURL(Target{Kind: t.Kind, URL: base}, Agent{RepoDir: dir}), ids, onlyAgent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recoveredRun
	for rows.Next() {
		var x recoveredRun
		if err := rows.Scan(&x.RunID, &x.snapshotID, &x.jobID, &x.Job, &x.Hostname, &x.part); err != nil {
			return nil, err
		}
		x.Dir, x.Time = dir, byID[x.snapshotID].Time
		out = append(out, x)
	}
	return out, rows.Err()
}

// expiredSnapshotIDs are the snapshot IDs of the runs in the folder dir
// on t (in base) that recoveredSQL could find: deleted or expired restore
// points that may be back on the storage.
func (s *Store) expiredSnapshotIDs(ctx context.Context, t Target, base, dir string) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT snapshot_id FROM runs WHERE target_id=$1 AND repo_url=$2 AND expired AND snapshot_id<>''
		AND status IN ('success','warning') AND (kind IN `+backupRunKinds+` OR kind='vm-backup')`,
		t.ID, repoURL(Target{Kind: t.Kind, URL: base}, Agent{RepoDir: dir}))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// mayHaveRecovered tells whether a folder the console knows is read during
// a search (X2): restore points only come back after a delete on immutable
// storage (undelete on a hardened repository, the locked versions of an S3
// bucket), so only there, and only when the snapshot file of a deleted or
// expired restore point of the folder is among the file names of its
// snapshots, listed without reading them. Otherwise every folder with
// expired runs (any job with a retention) would be read in full.
func (s *Store) mayHaveRecovered(ctx context.Context, t Target, be backend.Backend, dir string) bool {
	if !t.Immutable() {
		return false
	}
	ids, err := s.expiredSnapshotIDs(ctx, t, t.URL, dir)
	if err != nil || len(ids) == 0 {
		return false
	}
	names, err := be.List(ctx, dir+"/snapshots")
	if err != nil {
		return false
	}
	for _, n := range names {
		if ids[path.Base(n)] {
			return true
		}
	}
	return false
}

// addRecovered adds the restore points of the folder dir on t (in base,
// holding sns) that are on the storage again to res.Recovered (onlyAgent >
// 0: of that agent only, the agent that searched). It returns the other
// backups of sns.
func (s *Store) addRecovered(ctx context.Context, res *scanResult, t Target, base, dir string, sns []*repo.Snapshot, onlyAgent int64) ([]*repo.Snapshot, error) {
	found, err := recoveredRuns(ctx, s.db, t, base, dir, sns, onlyAgent)
	if err != nil || len(found) == 0 {
		return sns, err
	}
	back := map[string]bool{}
	removes := s.retentionRemoves(ctx, found, sns)
	for _, x := range found {
		back[x.snapshotID] = true
		x.RetentionRemoves = removes[x.snapshotID]
		res.Recovered = append(res.Recovered, x.recoveredPoint)
	}
	slices.SortFunc(res.Recovered, func(a, b recoveredPoint) int {
		if c := strings.Compare(a.Hostname, b.Hostname); c != 0 {
			return c
		}
		return a.Time.Compare(b.Time)
	})
	var rest []*repo.Snapshot
	for _, sn := range sns {
		if !back[sn.ID.String()] {
			rest = append(rest, sn)
		}
	}
	return rest, nil
}

// retentionRemoves tells which of the recovered snapshots the retention of
// their job would remove at its next backup, by the rules the agent
// applies (repo.RetentionPlan) to the job's backups in the folder (sns):
// a reactivated point the job no longer keeps goes again. Points without a
// job, or whose job's retention is off or paused, stay.
func (s *Store) retentionRemoves(ctx context.Context, found []recoveredRun, sns []*repo.Snapshot) map[string]bool {
	out := map[string]bool{}
	jobs := map[int64]*Job{}
	for _, x := range found {
		if x.jobID == nil {
			continue
		}
		j, seen := jobs[*x.jobID]
		if !seen {
			if got, err := s.GetJob(ctx, *x.jobID); err == nil {
				j = &got
			}
			jobs[*x.jobID] = j
		}
		if j == nil || j.Retention.Empty() || j.RetentionHold {
			continue
		}
		tag := fmt.Sprintf("job:%d", j.ID)
		var mine []*repo.Snapshot
		for _, sn := range sns {
			if slices.Contains(sn.Tags, tag) && (x.part == "" || slices.Contains(sn.Tags, x.part)) {
				mine = append(mine, sn)
			}
		}
		remove, _, _ := repo.RetentionPlan(mine, j.Retention, nil)
		for _, sn := range remove {
			if sn.ID.String() == x.snapshotID {
				out[x.snapshotID] = true
			}
		}
	}
	return out
}

// reactivate makes the restore points of the folder dir on t (in base,
// holding sns) whose runs are in want and that are on the storage again
// restore points once more: the same runs, nothing imported twice. The
// runs are checked again in the same transaction. It returns their IDs.
func (s *Store) reactivate(ctx context.Context, t Target, base, dir string, sns []*repo.Snapshot, onlyAgent int64, want map[int64]bool) ([]int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	found, err := recoveredRuns(ctx, tx, t, base, dir, sns, onlyAgent)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, x := range found {
		if want[x.RunID] {
			ids = append(ids, x.RunID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `UPDATE runs SET expired=false, hidden_until=NULL WHERE id = ANY($1) AND expired AND target_id=$2 RETURNING id`, ids, t.ID)
	if err != nil {
		return nil, err
	}
	var done []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		done = append(done, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(done)
	return done, tx.Commit(ctx)
}

// handleTargetReactivate serves POST /targets/{id}/reactivate: the
// restore points a search found on the storage again become restore
// points once more (#185). Like adding found backups it needs the storage
// permission; the folders are read again (or the agent's search is taken
// again), so only points really back on the storage change.
func (s *Server) handleTargetReactivate(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	l := requestLanguage(r)
	back := fmt.Sprintf("/targets/%d/scan", t.ID)
	want := map[int64]bool{}
	for _, v := range r.Form["point"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			want[n] = true
		}
	}
	var dirs []string
	for _, d := range r.Form["dir"] {
		if d != "" && d != "." && d != ".." && d != consoleRepoDir && !strings.ContainsAny(d, `/\`) && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if len(want) == 0 || len(dirs) == 0 {
		redirectErr(w, r, back, errors.New(l.T("Choose the restore points to reactivate.")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), scanTimeout)
	defer cancel()
	base, found, onlyAgent := t.URL, map[string][]*repo.Snapshot(nil), int64(0)
	if agentSearched(t) {
		run, ok := s.store.repoScanRun(ctx, t, r.FormValue("run"))
		if !ok || run.Status != api.StatusSuccess {
			again := "Search the disk again."
			if !localTarget(t) {
				again = "Search the storage again."
			}
			redirectErr(w, r, back, errors.New(l.T(again)))
			return
		}
		scan, sns, err := foundSnapshots(t, run)
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		back += "?run=" + strconv.FormatInt(run.ID, 10)
		// Only the searching agent's own restore points (as for adding
		// backups to an enrolled agent, R73-3).
		base, found, onlyAgent = scan.Base, sns, run.AgentID
	}
	total := 0
	for _, d := range dirs {
		var sns []*repo.Snapshot
		if found != nil {
			sns = found[d]
		} else if sns, err = readRepoSnapshots(ctx, t, d); err != nil {
			redirectErr(w, r, back, fmt.Errorf("%s: %w", d, err))
			return
		}
		ids, err := s.store.reactivate(ctx, t, base, d, sns, onlyAgent, want)
		if err != nil {
			redirectErr(w, r, back, fmt.Errorf("%s: %w", d, err))
			return
		}
		if len(ids) == 0 {
			continue
		}
		total += len(ids)
		s.cache.drop(repoURL(Target{Kind: t.Kind, URL: base}, Agent{RepoDir: d}))
		s.audit(r, "storage.reactivate", "reactivated %d restore points found on the storage again in %s on storage %s (runs %s)", len(ids), d, t.Name, runList(ids))
	}
	if total == 0 {
		redirectErr(w, r, back, errors.New(l.T("No restore points were reactivated: search again.")))
		return
	}
	s.forgetNoJobCache()
	redirectMsg(w, r, "/targets", l.T("%d restore points reactivated: they can be restored again.", total))
}

// runList names run IDs for the audit log, the first 20 of them.
func runList(ids []int64) string {
	var parts []string
	for i, id := range ids {
		if i == 20 {
			parts = append(parts, fmt.Sprintf("and %d more", len(ids)-20))
			break
		}
		parts = append(parts, strconv.FormatInt(id, 10))
	}
	return strings.Join(parts, ", ")
}
