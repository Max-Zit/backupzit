package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
)

// scanTimeout bounds a search for backups on a storage target (tests
// shorten it).
var scanTimeout = 10 * time.Minute

// openTargetBackend connects to a location on a storage target with the
// target's credentials.
func openTargetBackend(ctx context.Context, t Target, url string) (backend.Backend, func(), error) {
	opts := backend.Options{
		SFTPPassword: t.SFTPPassword, SFTPHostKey: t.SFTPHostKey,
		S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
		SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
		HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
		AzureKey: t.AzureKey, AzureSAS: t.AzureSAS, Uploads: t.Uploads,
	}
	cleanup := func() {}
	if t.SFTPKey != "" {
		f, err := os.CreateTemp("", "bz-key-*")
		if err != nil {
			return nil, nil, err
		}
		_, _ = f.WriteString(t.SFTPKey)
		_ = f.Close()
		opts.SFTPKeyFile = f.Name()
		cleanup = func() { _ = os.Remove(f.Name()) }
	}
	be, err := backend.Open(ctx, url, opts)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return be, func() { _ = be.Close(); cleanup() }, nil
}

// foundRepo is a repository on a storage target that the console does not
// know (no agent, VMware connection or run uses it).
type foundRepo struct {
	Dir     string
	Error   string // it could not be read
	Hosts   []string
	Jobs    []string
	Backups int
	Oldest  time.Time
	Newest  time.Time
}

// enrolledRepo is the folder of an enrolled agent on a storage target
// holding backups that no run lists (#154), e.g. after its jobs and the
// storage were deleted and the folder was added again as another storage.
// Backups is the number of those backups; they can be added to the agent.
type enrolledRepo struct {
	foundRepo
	AgentID int64
	Agent   string
	// CopyOf names the storage whose backups these are too: the folder is a
	// copy made without a copy job, or the same folder reached another way
	// (#230). Only the user knows which, so adding them has to be confirmed.
	CopyOf string
}

// scanResult is what a search found on a storage target.
type scanResult struct {
	Unknown  []foundRepo
	Enrolled []enrolledRepo
	// Unreadable are folders of enrolled agents that could not be read, e.g.
	// since the storage was added with another recovery key (#230).
	Unreadable []enrolledRepo
	Known      int // repositories the console already has
	// Recovered are restore points deleted or expired in the console that
	// are on the storage again (#185): they can be reactivated.
	Recovered []recoveredPoint
}

// errScanLocal: local disks are only reachable by their agent.
var errScanLocal = errors.New("a local or USB disk is only reachable by its agent; connect the disk to a network storage or restore with the command line agent")

// scanTarget searches a storage target for repositories the console does
// not know and reads their backups.
func (s *Server) scanTarget(ctx context.Context, t Target) (scanResult, error) {
	var res scanResult
	if t.Kind == "local" || t.Kind == "usb" {
		return res, errScanLocal
	}
	if t.AgentsOnly { // searched by an agent (handleTargetScan)
		return res, errAgentsOnly
	}
	be, done, err := openTargetBackend(ctx, t, t.URL)
	if err != nil {
		return res, fmt.Errorf("connect: %w", err)
	}
	defer done() // listed again for known folders (mayHaveRecovered)
	dirs, err := backend.RepositoryDirs(ctx, be)
	if err != nil {
		return res, fmt.Errorf("list: %w", err)
	}
	known, err := s.store.knownRepoDirs(ctx, t)
	if err != nil {
		return res, err
	}
	owners, err := s.store.enrolledRepoDirs(ctx)
	if err != nil {
		return res, err
	}
	for _, d := range dirs {
		if d == consoleRepoDir {
			continue
		}
		if a, ok := owners[d]; ok {
			sns, err := readRepoSnapshots(ctx, t, d)
			if err != nil {
				res.addUnreadable(d, a, err.Error())
				continue
			}
			if err := s.store.addEnrolled(ctx, &res, t, t.URL, d, a, sns); err != nil {
				return res, err
			}
			if _, err := s.store.addRecovered(ctx, &res, t, t.URL, d, sns, 0); err != nil {
				return res, err
			}
			continue
		}
		if known(d) {
			res.Known++
			// Read only when it has restore points that may be back (#185, X2).
			if s.store.mayHaveRecovered(ctx, t, be, d) {
				if sns, err := readRepoSnapshots(ctx, t, d); err == nil {
					if _, err := s.store.addRecovered(ctx, &res, t, t.URL, d, sns, 0); err != nil {
						return res, err
					}
				}
			}
			continue
		}
		f := foundRepo{Dir: d}
		sns, err := readRepoSnapshots(ctx, t, d)
		if err != nil {
			f.Error = err.Error()
		} else {
			// Restore points the console lists as deleted are reactivated,
			// not added again (#185).
			rest, err := s.store.addRecovered(ctx, &res, t, t.URL, d, sns, 0)
			if err != nil {
				return res, err
			}
			if len(rest) == 0 && len(sns) > 0 {
				continue
			}
			f.summarize(rest)
		}
		res.Unknown = append(res.Unknown, f)
	}
	return res, nil
}

// consoleRepoDir holds the console backups (restored with --restore-console).
const consoleRepoDir = "backupzit-console"

func (f *foundRepo) summarize(sns []*repo.Snapshot) {
	hosts, jobs := map[string]bool{}, map[string]bool{}
	for _, g := range groupSnapshots(sns) {
		jobs[g.name] = true
	}
	for _, sn := range sns {
		if sn.Hostname != "" {
			hosts[sn.Hostname] = true
		}
		if f.Oldest.IsZero() || sn.Time.Before(f.Oldest) {
			f.Oldest = sn.Time
		}
		if sn.Time.After(f.Newest) {
			f.Newest = sn.Time
		}
	}
	f.Backups = len(sns)
	f.Hosts, f.Jobs = sortedKeys(hosts), sortedKeys(jobs)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// readRepoSnapshots lists the backups of a repository on a target.
func readRepoSnapshots(ctx context.Context, t Target, dir string) ([]*repo.Snapshot, error) {
	r, closeRepo, err := openRepository(ctx, targetRepository(t, repoURL(t, Agent{RepoDir: dir})), false)
	if errors.Is(err, repo.ErrWrongPassword) || errors.Is(err, repo.ErrPasswordRequired) {
		return nil, errors.New("encrypted with another recovery key")
	}
	if err != nil {
		return nil, err
	}
	defer closeRepo()
	return r.ListSnapshots(ctx)
}

// knownRepoDirs reports whether a repository folder on t belongs to a
// current agent or a VMware connection or is used by a run on t (a removed
// agent's folder on another storage can still be added). bases are other
// locations of t's folders (the disk found for rotating USB disks).
func (s *Store) knownRepoDirs(ctx context.Context, t Target, bases ...string) (func(string) bool, error) {
	dirs, urls := map[string]bool{}, map[string]bool{}
	// Runs count while they still hold a restore point (#126): a removed
	// agent's folder whose backups were all deleted can be found again.
	rows, err := s.db.Query(ctx, `SELECT repo_dir FROM agents WHERE removed_at IS NULL UNION SELECT repo_dir FROM vmware_hosts
		UNION SELECT DISTINCT repo_url FROM runs WHERE target_id=$1 AND repo_url<>''
			AND NOT expired AND status IN ('success','warning','running','queued') AND (kind IN `+backupRunKinds+` OR kind='vm-backup')`, t.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		dirs[v], urls[v] = true, true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return func(d string) bool {
		if dirs[d] || urls[repoURL(t, Agent{RepoDir: d})] {
			return true
		}
		for _, b := range bases {
			if urls[repoURL(Target{Kind: t.Kind, URL: b}, Agent{RepoDir: d})] {
				return true
			}
		}
		return false
	}, nil
}

// enrolledRepoDirs maps the repository folders of the enrolled agents (not
// recovery systems) to their agents.
func (s *Store) enrolledRepoDirs(ctx context.Context) (map[string]Agent, error) {
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]Agent{}
	for _, a := range agents {
		if !a.Recovery && a.RepoDir != "" {
			out[a.RepoDir] = a
		}
	}
	return out, nil
}

// addUnreadable names a folder of an enrolled agent that could not be read.
func (res *scanResult) addUnreadable(dir string, a Agent, why string) {
	res.Unreadable = append(res.Unreadable, enrolledRepo{foundRepo: foundRepo{Dir: dir, Error: why}, AgentID: a.ID, Agent: a.Label()})
}

// addEnrolled adds the folder dir of the enrolled agent a, found in base
// on t, to res: to Enrolled with the backups no run lists and with those of
// another storage that were copied here, or counted as known when the console
// lists them all.
func (s *Store) addEnrolled(ctx context.Context, res *scanResult, t Target, base, dir string, a Agent, sns []*repo.Snapshot) error {
	u, err := unlistedSnapshots(ctx, s.db, t.ID, repoURL(Target{Kind: t.Kind, URL: base}, Agent{RepoDir: dir}), sns)
	if err != nil {
		return err
	}
	if len(u.missing) == 0 && len(u.copied) == 0 {
		res.Known++
		return nil
	}
	if len(u.missing) > 0 {
		f := enrolledRepo{foundRepo: foundRepo{Dir: dir}, AgentID: a.ID, Agent: a.Label()}
		f.summarize(u.missing)
		res.Enrolled = append(res.Enrolled, f)
	}
	if len(u.copied) > 0 {
		f := enrolledRepo{foundRepo: foundRepo{Dir: dir}, AgentID: a.ID, Agent: a.Label(), CopyOf: strings.Join(u.copyOf, ", ")}
		f.summarize(u.copied)
		res.Enrolled = append(res.Enrolled, f)
	}
	return nil
}

// unlisted are the backups of a folder that no run lists for it.
type unlisted struct {
	missing []*repo.Snapshot // on no storage of the console
	// copied are listed for another storage of the console, copyOf: a folder
	// copied by hand keeps the snapshot IDs (#230).
	copied []*repo.Snapshot
	copyOf []string
}

// runQuerier is a pool or a transaction.
type runQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// unlistedSnapshots are the backups of sns that no backup run lists: none
// in the folder at url, and none on a storage the console still has. Backups
// whose runs point at a deleted storage only are unlisted (#154). A copy job
// lists only the newest copy of each run: the others are its own too, and its
// retention deals with them.
//
// Those another storage lists are copied, unless a copy job made them: a copy
// keeps the snapshot ID of the backup it copied, so the older copies are not
// offered. Copies have a tag; in a folder a copy job writes to, those of old
// agents may not.
func unlistedSnapshots(ctx context.Context, q runQuerier, targetID int64, url string, sns []*repo.Snapshot) (u unlisted, err error) {
	if len(sns) == 0 {
		return u, nil
	}
	ids := make([]string, 0, len(sns))
	for _, sn := range sns {
		ids = append(ids, sn.ID.String())
	}
	// Listed on the same storage under another address (a USB disk with a new
	// label) is no copy either.
	rows, err := q.Query(ctx, `SELECT r.snapshot_id, r.repo_url=$2 OR COALESCE(r.target_id=$3, false), r.kind='copy' AND r.repo_url=$2, COALESCE(t.name, '') FROM runs r
		LEFT JOIN storage_targets t ON t.id=r.target_id WHERE r.snapshot_id = ANY($1)
		AND (r.repo_url=$2 OR (r.target_id IS NOT NULL AND (r.kind IN `+backupRunKinds+` OR r.kind='vm-backup')))`, ids, url, targetID)
	if err != nil {
		return u, err
	}
	here, elsewhere, copyJob := map[string]bool{}, map[string]string{}, false
	for rows.Next() {
		var id, target string
		var own, byCopyJob bool
		if err := rows.Scan(&id, &own, &byCopyJob, &target); err != nil {
			rows.Close()
			return u, err
		}
		copyJob = copyJob || byCopyJob
		if own {
			here[id] = true
		} else {
			elsewhere[id] = target
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return u, err
	}
	var out []*repo.Snapshot
	var runs []int64
	from := map[string]bool{}
	for _, sn := range sns {
		id := sn.ID.String()
		if target, ok := elsewhere[id]; ok && !here[id] {
			if !copyJob && !isCopy(sn) {
				u.copied = append(u.copied, sn)
				from[target] = true
			}
			continue
		}
		if !here[id] {
			out = append(out, sn)
			if run, _ := copyTags(sn); run != 0 {
				runs = append(runs, run)
			}
		}
	}
	u.missing, u.copyOf = out, sortedKeys(from)
	if len(runs) == 0 {
		return u, nil
	}
	// Those of a run that failed are offered: nothing else shows them.
	if rows, err = q.Query(ctx, `SELECT r.id, r.job_id FROM runs r JOIN jobs j ON j.id=r.job_id AND j.kind='copy'
		WHERE r.id = ANY($1) AND r.kind='copy' AND r.repo_url=$2 AND r.status IN ('success','warning')`, runs, url); err != nil {
		return u, err
	}
	jobOf := map[int64]int64{}
	for rows.Next() {
		var run, job int64
		if err := rows.Scan(&run, &job); err != nil {
			rows.Close()
			return u, err
		}
		jobOf[run] = job
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return u, err
	}
	u.missing = slices.DeleteFunc(out, func(sn *repo.Snapshot) bool {
		run, job := copyTags(sn)
		return run != 0 && jobOf[run] == job
	})
	return u, nil
}

// isCopy tells whether a copy job made the backup.
func isCopy(sn *repo.Snapshot) bool {
	return slices.ContainsFunc(sn.Tags, func(t string) bool { return strings.HasPrefix(t, repo.CopyOfTag) })
}

// copyTags are the run and the job that made a copy, by its tags (0, 0 for
// other backups).
func copyTags(sn *repo.Snapshot) (run, job int64) {
	copied := false
	for _, t := range sn.Tags {
		copied = copied || strings.HasPrefix(t, repo.CopyOfTag)
		if v, ok := strings.CutPrefix(t, "run:"); ok {
			run, _ = strconv.ParseInt(v, 10, 64)
		}
		if v, ok := strings.CutPrefix(t, "job:"); ok {
			job, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	if !copied || run <= 0 || job <= 0 {
		return 0, 0
	}
	return run, job
}

// snapshotGroup are the backups of one job in a repository.
type snapshotGroup struct {
	name string
	sns  []*repo.Snapshot
}

// groupSnapshots groups backups by their job (tag job:N) and names each
// group after what it backs up.
func groupSnapshots(sns []*repo.Snapshot) []snapshotGroup {
	byTag := map[string]*snapshotGroup{}
	var order []string
	for _, sn := range sns {
		tag := ""
		for _, t := range sn.Tags {
			if strings.HasPrefix(t, "job:") {
				tag = t
			}
		}
		g := byTag[tag]
		if g == nil {
			g = &snapshotGroup{}
			byTag[tag] = g
			order = append(order, tag)
		}
		g.sns = append(g.sns, sn)
	}
	names := map[string]int{}
	for _, tag := range order {
		g := byTag[tag]
		g.name = describeSnapshot(g.sns[len(g.sns)-1])
		names[g.name]++
	}
	out := make([]snapshotGroup, 0, len(order))
	for _, tag := range order {
		g := byTag[tag]
		if names[g.name] > 1 && tag != "" {
			g.name += " (" + strings.TrimPrefix(tag, "job:") + ")"
		}
		out = append(out, *g)
	}
	return out
}

// describeSnapshot names a backup after its content, as the job name of
// backups found on storage.
func describeSnapshot(sn *repo.Snapshot) string {
	list := func(items []string) string {
		if len(items) > 3 {
			return strings.Join(items[:3], ", ") + fmt.Sprintf(" +%d", len(items)-3)
		}
		return strings.Join(items, ", ")
	}
	switch {
	case sn.SQL != nil:
		engine := map[string]string{"postgres": "PostgreSQL", "mysql": "MySQL"}[sn.SQL.Engine]
		if engine == "" {
			engine = "SQL Server"
		}
		var dbs []string
		for _, d := range sn.SQL.Databases {
			dbs = append(dbs, d.Name)
		}
		return strings.TrimSpace(engine + " " + list(dbs))
	case sn.System != nil:
		return "Linux system " + sn.System.OS
	case len(sn.Guests) > 0:
		var names []string
		for _, g := range sn.Guests {
			n := g.Name
			if n == "" {
				n = fmt.Sprint(g.VMID)
			}
			names = append(names, n)
		}
		return "VMs " + list(names)
	case len(sn.Images) > 0:
		return "Disk image"
	case strings.HasPrefix(sn.Hostname, "m365-"):
		return "Microsoft 365 " + strings.TrimPrefix(sn.Hostname, "m365-")
	}
	return "Files " + list(sn.Paths)
}

// importedRun is the run recorded for a backup found on storage.
func importedRun(sn *repo.Snapshot) (kind string, details json.RawMessage, message string) {
	switch {
	case sn.SQL != nil:
		kind = api.KindSQLBackup
		if sn.SQL.Kind == "log" {
			kind = api.KindSQLLog
		}
		details = runinfo.SQL(sn)
	case sn.System != nil:
		kind, details = api.KindSystemBackup, runinfo.System(sn)
		message = fmt.Sprintf("%s: %d file systems, %d files", sn.System.OS, len(sn.System.FileSystems), sn.Stats.Files)
	case len(sn.Guests) > 0:
		kind, details = api.KindVMBackup, runinfo.Guests(sn)
	case len(sn.Images) > 0:
		kind, details = api.KindImageBackup, runinfo.Image(sn)
	default:
		kind = api.KindBackup
	}
	return kind, details, message
}

// importRepo records the backups of a repository found on t as the history
// of a removed agent named after the backed up computer: they appear in
// Activity and the restore wizard, and can be connected to the agent of
// that computer. Backups already recorded are skipped. base is the
// location the folder is in (t.URL, or the disk found for USB disks).
func (s *Store) importRepo(ctx context.Context, t Target, base, dir string, sns []*repo.Snapshot) (agentID int64, added int, err error) {
	hosts := map[string]int{}
	host := ""
	for _, sn := range sns {
		hosts[sn.Hostname]++
		if sn.Hostname != "" && hosts[sn.Hostname] > hosts[host] {
			host = sn.Hostname
		}
	}
	if host == "" {
		host = dir
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)
	var removed bool
	err = tx.QueryRow(ctx, `SELECT id, removed_at IS NOT NULL FROM agents WHERE repo_dir=$1`, dir).Scan(&agentID, &removed)
	switch {
	case err == nil && !removed:
		return 0, 0, fmt.Errorf("%s belongs to the agent %d", dir, agentID)
	case errors.Is(err, pgx.ErrNoRows):
		err = tx.QueryRow(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, removed_at) VALUES($1,$2,$3,$4,now()) RETURNING id`,
			newUUID(), hashToken(randomToken(32)), clip(host, 255), dir).Scan(&agentID)
	}
	if err != nil {
		return 0, 0, err
	}
	url := repoURL(Target{Kind: t.Kind, URL: base}, Agent{RepoDir: dir})
	have := map[string]bool{}
	rows, err := tx.Query(ctx, `SELECT snapshot_id FROM runs WHERE repo_url=$1 AND snapshot_id<>''`, url)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		have[id] = true
	}
	rows.Close()
	if added, err = insertImportedRuns(ctx, tx, agentID, t.ID, url, sns, func(sn *repo.Snapshot) bool { return !have[sn.ID.String()] }); err != nil {
		return 0, 0, err
	}
	return agentID, added, tx.Commit(ctx)
}

// insertImportedRuns records the backups found on storage that add says
// to add as runs of agentID (trigger imported) in the folder at url on
// target targetID. Job names come from all of sns. The runs are history: no
// notice goes out for them (C5).
func insertImportedRuns(ctx context.Context, tx pgx.Tx, agentID, targetID int64, url string, sns []*repo.Snapshot, add func(*repo.Snapshot) bool) (added int, err error) {
	if err := passJobTags(ctx, tx, sns); err != nil {
		return 0, err
	}
	for _, g := range groupSnapshots(sns) {
		for _, sn := range g.sns {
			if !add(sn) {
				continue
			}
			kind, details, msg := importedRun(sn)
			srcKind, srcRef := importedSource(sn)
			stats, _ := json.Marshal(sn.Stats)
			status := api.StatusSuccess
			if len(sn.Stats.Errors) > 0 {
				status = api.StatusWarning
			}
			var det any
			if len(details) > 0 {
				det = details
			}
			errs := sn.Stats.Errors
			if errs == nil {
				errs = []string{}
			}
			paths := sn.Paths
			if paths == nil {
				paths = []string{}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO runs(agent_id, job_name, kind, status, trigger, repo_url, target_id, paths, snapshot_id,
					queued_at, started_at, finished_at, stats, errors, message, details, source_kind, source_ref, job_ref, notified, chat_notified)
				VALUES($1,$2,$3,$4,'imported',$5,$6,$7,$8,$9,$9,$10,$11,$12,$13,$14,$15,$16,$17,true,true)`,
				agentID, g.name, kind, status, url, targetID, paths, sn.ID.String(), sn.Time, sn.Time.Add(sn.Stats.Duration), stats, errs, msg, det, srcKind, srcRef, highestJobTag([]*repo.Snapshot{sn})); err != nil {
				return 0, err
			}
			added++
		}
	}
	return added, nil
}

// maxJobTag bounds the job tags passJobTags follows: a tag no console
// reaches (a damaged or crafted snapshot) must not use up the job IDs.
const maxJobTag = 1<<31 - 1

// highestJobTag is the highest N of the tags job:N in sns (0: none).
func highestJobTag(sns []*repo.Snapshot) int64 {
	var top int64
	for _, sn := range sns {
		for _, t := range sn.Tags {
			n, err := strconv.ParseInt(strings.TrimPrefix(t, "job:"), 10, 64)
			if strings.HasPrefix(t, "job:") && err == nil && n > top && n <= maxJobTag {
				top = n
			}
		}
	}
	return top
}

// passJobTags moves the job ID sequence past the highest tag job:N of
// backups found on storage (G3): they may come from another console, and a
// job created here later must not get an ID whose tag they carry. The
// sequence never goes back.
func passJobTags(ctx context.Context, tx pgx.Tx, sns []*repo.Snapshot) error {
	top := highestJobTag(sns)
	if top == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT setval('jobs_id_seq', $1) FROM jobs_id_seq
		WHERE last_value < $1 OR (last_value = $1 AND NOT is_called)`, top)
	return err
}

// maxForeignSnapshots bounds the imported backups a run names to its agent
// (api.Run.ForeignSnapshots; about 70 bytes each).
var maxForeignSnapshots = 10000 // a variable for the tests

// importedSnapshots are the snapshot IDs of the runs recorded as imported
// (found on storage) in the repository at url on target targetID, newest
// first, deleted ones too: one brought back on the storage carries its old
// job tag as well. On a rotating USB disk the folder may be on any disk of
// the target, so the folder name counts there.
func (s *Store) importedSnapshots(ctx context.Context, targetID int64, loc string, limit int) ([]string, error) {
	if loc == "" || limit <= 0 {
		return nil, nil
	}
	folder := "/" + path.Base(strings.TrimRight(loc, "/"))
	if u, err := url.Parse(loc); err == nil && u.Path != "" {
		folder = "/" + path.Base(u.Path)
	}
	rows, err := s.db.Query(ctx, `SELECT r.snapshot_id FROM runs r
		WHERE r.trigger='imported' AND r.snapshot_id<>'' AND r.target_id=$1
		AND (r.repo_url=$2 OR (EXISTS (SELECT 1 FROM storage_targets t WHERE t.id=$1 AND t.kind='usb') AND right(r.repo_url, length($3))=$3))
		ORDER BY r.id DESC LIMIT $4`, targetID, loc, folder, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// addForeign names the imported backups in the run's repository (and, for
// a copy, in its source) to the agent: never the job's own (G3). With an
// error some are not named: retention could take them for the job's own.
func (s *Server) addForeign(ctx context.Context, run *Run, ar *api.Run) (failed error) {
	type place struct {
		target *int64
		url    string
	}
	places := []place{{run.TargetID, run.RepoURL}}
	if run.Kind == api.KindCopy {
		places = append(places, place{run.SourceTargetID, run.SourceRepoURL})
	}
	seen := map[string]bool{}
	for _, p := range places {
		if p.target == nil {
			continue
		}
		limit := maxForeignSnapshots - len(ar.ForeignSnapshots)
		// One more than fits tells that some are left out (X7).
		ids, err := s.store.importedSnapshots(ctx, *p.target, p.url, limit+1)
		if err != nil {
			s.log.Warn("list imported backups", "run", run.ID, "err", err)
			failed = err
			continue
		}
		if len(ids) > limit {
			ids = ids[:limit]
			if !ar.ForeignCapped {
				s.log.Warn("more imported backups in the repository than a run names to its agent; older ones may count as the job's own if their job tag matches",
					"run", run.ID, "repository", p.url, "named", maxForeignSnapshots)
			}
			ar.ForeignCapped = true
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				ar.ForeignSnapshots = append(ar.ForeignSnapshots, id)
			}
		}
	}
	return failed
}

// errImportRunning: a backup into the folder is running; the backup it
// writes would be listed twice (by its run and by the added one).
var errImportRunning = errors.New("a backup into this folder is running; add the backups after it ends")

// importAgentRepo adds the backups in the folder dir of the enrolled agent
// agentID on t (found in base) that no run lists, as runs of that agent
// (#154), or with copied those another storage of the console lists too
// (#230): never a new agent, never a change to existing runs. The agent's
// row is locked, so two clicks at once add them once.
func (s *Store) importAgentRepo(ctx context.Context, t Target, base, dir string, agentID int64, sns []*repo.Snapshot, copied bool) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM agents WHERE id=$1 AND repo_dir=$2 AND removed_at IS NULL AND NOT recovery FOR UPDATE`, agentID, dir).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errors.New("the folder no longer belongs to this agent; search again")
	}
	if err != nil {
		return 0, err
	}
	url := repoURL(Target{Kind: t.Kind, URL: base}, Agent{RepoDir: dir})
	var running bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE repo_url=$1 AND status='running')`, url).Scan(&running); err != nil {
		return 0, err
	}
	if running {
		return 0, errImportRunning
	}
	u, err := unlistedSnapshots(ctx, tx, t.ID, url, sns)
	if err != nil {
		return 0, err
	}
	which := u.missing
	if copied {
		which = u.copied
	}
	add := map[string]bool{}
	for _, sn := range which {
		add[sn.ID.String()] = true
	}
	added, err := insertImportedRuns(ctx, tx, agentID, t.ID, url, sns, func(sn *repo.Snapshot) bool { return add[sn.ID.String()] })
	if err != nil {
		return 0, err
	}
	return added, tx.Commit(ctx)
}

func (s *Server) handleTargetScan(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), scanTimeout)
	defer cancel()
	data := map[string]any{"Target": t, "Error": ""}
	var res scanResult
	if agentSearched(t) {
		// Searched by an agent: choose it, wait for its run, then the result.
		// "Local" is the agent's search, "Network" words it for storage
		// reachable by agents only.
		data["Local"], data["Network"] = true, !localTarget(t)
		run, ok := s.store.repoScanRun(ctx, t, r.URL.Query().Get("run"))
		switch {
		case !ok:
			agents, err := s.store.scanAgents(ctx, t)
			if err != nil {
				s.serverError(w, err)
				return
			}
			data["Agents"] = agents
		case run.Status == "queued" || run.Status == "running":
			data["Run"] = run
		case run.Status != api.StatusSuccess:
			data["Run"] = run
			err = errors.New(run.Message)
		default:
			data["Run"] = run
			res, err = s.scanFromRun(ctx, t, run)
			data["Result"] = res
		}
	} else {
		res, err = s.scanTarget(ctx, t)
		data["Result"] = res
	}
	if err != nil {
		data["Error"] = requestLanguage(r).T(err.Error())
	}
	s.render(w, r, "target_scan", pageData{Title: "Find existing backups", Nav: "targets", User: user, Data: data})
}

func (s *Server) handleTargetImport(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	l := requestLanguage(r)
	back := fmt.Sprintf("/targets/%d/scan", t.ID)
	dirs := r.Form["dir"]
	agentDir := r.FormValue("agent_dir")
	if len(dirs) == 0 && agentDir == "" {
		redirectErr(w, r, back, errors.New(l.T("Choose the backups to add.")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), scanTimeout)
	defer cancel()
	// Local and USB disks, storage reachable by agents only: the backups
	// the agent's search found.
	base, found := t.URL, map[string][]*repo.Snapshot(nil)
	var run Run
	if agentSearched(t) {
		var ok bool
		run, ok = s.store.repoScanRun(ctx, t, r.FormValue("run"))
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
		base, found = scan.Base, sns
	}
	if agentDir != "" {
		s.importEnrolled(ctx, w, r, t, back, base, agentDir, found, run)
		return
	}
	known, err := s.store.knownRepoDirs(ctx, t, base)
	if err != nil {
		s.serverError(w, err)
		return
	}
	computers, backups := 0, 0
	for _, d := range dirs {
		if d == "" || d == consoleRepoDir || strings.ContainsAny(d, `/\`) || d == "." || d == ".." || known(d) {
			continue
		}
		var sns []*repo.Snapshot
		var err error
		if found != nil {
			sns = found[d]
		} else {
			sns, err = readRepoSnapshots(ctx, t, d)
		}
		if err == nil && len(sns) == 0 {
			continue
		}
		var n int
		if err == nil {
			_, n, err = s.store.importRepo(ctx, t, base, d, sns)
		}
		if err != nil {
			redirectErr(w, r, back, fmt.Errorf("%s: %w", d, err))
			return
		}
		computers++
		backups += n
		s.audit(r, "storage.import", "added %d backups found in %s on storage %s", n, d, t.Name)
	}
	if backups == 0 {
		redirectErr(w, r, back, errors.New(l.T("No backups were added: the console already has them.")))
		return
	}
	redirectMsg(w, r, "/agents", l.T("Backups added: %d, of computers: %d. They are listed under removed agents and in Activity, and can be restored or connected to an agent.", backups, computers))
}

// importEnrolled adds the backups in the folder dir of an enrolled agent
// that no run lists to that agent (#154). found are the backups an agent's
// search found (nil: the console reads the folder).
func (s *Server) importEnrolled(ctx context.Context, w http.ResponseWriter, r *http.Request, t Target, back, base, dir string, found map[string][]*repo.Snapshot, run Run) {
	l := requestLanguage(r)
	agentID, _ := strconv.ParseInt(r.FormValue("agent_id"), 10, 64)
	owners, err := s.store.enrolledRepoDirs(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	a, ok := owners[dir]
	if !ok || a.ID != agentID || (found != nil && !enrolledScanAgent(t, run, a)) {
		redirectErr(w, r, back, errors.New(l.T("the folder no longer belongs to this agent; search again")))
		return
	}
	copied := r.FormValue("copied") == "1"
	if copied && r.FormValue("is_copy") != "1" {
		redirectErr(w, r, back, errors.New(l.T("Confirm that the folder is a copy of its own.")))
		return
	}
	var sns []*repo.Snapshot
	if found != nil {
		sns = found[dir]
	} else if sns, err = readRepoSnapshots(ctx, t, dir); err != nil {
		redirectErr(w, r, back, fmt.Errorf("%s: %w", dir, err))
		return
	}
	n, err := s.store.importAgentRepo(ctx, t, base, dir, a.ID, sns, copied)
	if err != nil {
		redirectErr(w, r, back, fmt.Errorf("%s: %s", dir, l.T(err.Error())))
		return
	}
	if n == 0 {
		redirectErr(w, r, back, errors.New(l.T("No backups were added: the console already has them.")))
		return
	}
	what := ""
	if copied {
		what = " (confirmed: a copy of backups another storage lists too)"
	}
	s.audit(r, "storage.import", "added %d backups found in %s on storage %s to agent %d%s", n, dir, t.Name, a.ID, what)
	redirectMsg(w, r, fmt.Sprintf("/agents/%d", a.ID), l.T("%d restore points added to %s. They are listed in Activity and under Restore like the agent's other backups.", n, a.Label()))
}

// joblessPoints counts the restore points like those of job j, of the same
// computer on the same storage, that belong to no job: their job was deleted,
// or they were added with Find existing backups. The page of the job says so, or one
// who moved to another storage looks for them in vain (#230).
func (s *Store) joblessPoints(ctx context.Context, j Job) (n int, err error) {
	var kinds []string
	var source string
	switch j.Kind {
	case JobImage:
		kinds = []string{api.KindImageBackup}
	case JobSystem:
		kinds = []string{api.KindSystemBackup}
	case JobSQL:
		kinds = []string{api.KindSQLBackup, api.KindSQLLog}
	case JobVM:
		kinds = []string{api.KindVMBackup}
	case JobCopy:
		return 0, nil
	default: // files, network shares, Microsoft 365
		kinds, source = []string{api.KindBackup}, j.Kind
	}
	err = s.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE agent_id=$1 AND target_id=$2 AND job_id IS NULL AND NOT expired
		AND snapshot_id<>'' AND status IN ('success','warning') AND kind = ANY($3) AND ($4='' OR source_kind=$4)
		AND ($5::bigint IS NULL OR vmware_host_id=$5)`, j.AgentID, j.TargetID, kinds, source, j.VMwareHostID).Scan(&n)
	return n, err
}
