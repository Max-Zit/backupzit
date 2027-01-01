package server

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// JobCoverage summarises what a job protects, from its newest successful
// backup, for the job list, the job page and the dashboard.
type JobCoverage struct {
	Unit   string   // "VM", "database" or "" (files, images, systems)
	Items  []string // names of the VMs or databases
	LastOK *time.Time
	// LastScheduled is LastOK without the log backups between two full
	// backups of a database: what the job's schedule starts.
	LastScheduled *time.Time
	// Copy: a copy job; CopiedAt is then when it last brought over a new
	// backup of the job it copies (nil: none).
	Copy     bool
	CopiedAt *time.Time
	Points   int    // restore points (backups not removed by retention)
	Size     uint64 // data in the newest backup
}

// Count is the number of protected VMs or databases.
func (c JobCoverage) Count() int { return len(c.Items) }

// Summary is e.g. "3 VMs: web, db, mail" (at most five names).
func (c JobCoverage) Summary() string { return c.SummaryIn(languages[0]) }

// SummaryIn is Summary in a console language.
func (c JobCoverage) SummaryIn(l *language) string {
	if c.Unit == "" || len(c.Items) == 0 {
		return ""
	}
	format := "%d " + c.Unit + ": %s"
	if len(c.Items) != 1 {
		format = "%d " + c.Unit + "s: %s"
	}
	names := c.Items
	list := strings.Join(names, ", ")
	if len(names) > 5 {
		list = l.T("%s and %d more", strings.Join(names[:5], ", "), len(c.Items)-5)
	}
	return l.T(format, len(c.Items), list)
}

// jobCoverage returns the coverage of every job. One request asks for it in
// three places (dashboard: attention, protection, RPO), so a request may
// carry a cache and the history is read once.
func (s *Store) jobCoverage(ctx context.Context) (map[int64]*JobCoverage, error) {
	if c, ok := ctx.Value(coverageKey{}).(*coverageResult); ok {
		c.once.Do(func() { c.m, c.err = s.loadCoverage(ctx) })
		return c.m, c.err
	}
	return s.loadCoverage(ctx)
}

type coverageKey struct{}

type coverageResult struct {
	once sync.Once
	m    map[int64]*JobCoverage
	err  error
}

// withCoverageCache makes one request compute the jobs' coverage once.
func withCoverageCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, coverageKey{}, &coverageResult{})
}

// lastCoverage is one row of the newest good backup of a job (or its split
// VMware parts).
type lastCoverage struct {
	jobID      int64
	kind       string
	finishedAt time.Time
	details    []byte
	stats      []byte
}

// recoverInto turns a panic in a helper goroutine of a request into an error:
// such a goroutine has no net/http recovery, so a panic there would stop the
// whole console instead of failing one page. Defer it directly.
func recoverInto(fail func(error)) {
	if p := recover(); p != nil {
		fail(fmt.Errorf("panic: %v\n%s", p, debug.Stack()))
	}
}

func (s *Store) loadCoverage(ctx context.Context) (map[int64]*JobCoverage, error) {
	if s.coverageErr != nil {
		return nil, s.coverageErr
	}
	// The three questions are independent, and each reads the whole history:
	// asked at the same time, the dashboard waits for the slowest instead of
	// for the sum (124, 150 and 50 ms at 200 000 runs).
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		points   map[int64]int
		lasts    []lastCoverage
		sqlByJob map[int64][]byte
	)
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer recoverInto(fail)
		m, err := s.coveragePoints(ctx)
		if err != nil {
			fail(err)
			return
		}
		points = m
	}()
	go func() {
		defer wg.Done()
		defer recoverInto(fail)
		l, err := s.coverageLast(ctx)
		if err != nil {
			fail(err)
			return
		}
		lasts = l
	}()
	go func() {
		defer wg.Done()
		defer recoverInto(fail)
		m, err := s.coverageSQL(ctx)
		if err != nil {
			fail(err)
			return
		}
		sqlByJob = m
	}()
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	copied, err := s.newestCopied(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64]*JobCoverage{}
	get := func(id int64) *JobCoverage {
		c := out[id]
		if c == nil {
			c = &JobCoverage{}
			out[id] = c
		}
		return c
	}
	for id, n := range points {
		get(id).Points = n
	}
	// The newest good backup; of a split VMware backup all its parts (sizes
	// and VMs add up), and only once every part succeeded.
	for _, l := range lasts {
		c := get(l.jobID)
		if c.LastOK == nil || l.finishedAt.After(*c.LastOK) {
			c.LastOK = &l.finishedAt
		}
		if l.kind == api.KindSQLLog {
			continue
		}
		c.LastScheduled = &l.finishedAt
		var st struct {
			Bytes     uint64 `json:"bytes"`
			BytesRead uint64 `json:"bytes_read"`
		}
		_ = json.Unmarshal(l.stats, &st)
		c.Size += max(st.Bytes, st.BytesRead)
		var d struct {
			Guests []struct {
				Name string `json:"name"`
			} `json:"guests"`
		}
		_ = json.Unmarshal(l.details, &d)
		for _, g := range d.Guests {
			c.Unit, c.Items = "VM", append(c.Items, g.Name)
		}
	}
	for id, at := range copied {
		if c := out[id]; c != nil {
			c.Copy, c.CopiedAt = true, at
		}
	}
	// SQL Server: the databases of the newest full backup.
	for id, b := range sqlByJob {
		if d := sqlDetails(Run{Kind: api.KindSQLBackup, Details: b}); d != nil {
			c := get(id)
			c.Unit, c.Items = "database", nil
			for _, db := range d.Databases {
				if !strings.HasPrefix(db.Name, "(") { // (cluster), (globals)
					c.Items = append(c.Items, db.Name)
				}
			}
		}
	}
	return out, nil
}

// goodRun is an SQL condition on the runs row t: a finished backup or copy
// that counts as a good one. A log backup without a restore point counts
// only where it means that nothing changed: SQL Server also answers so when
// no database allows log backups (simple recovery model).
func goodRun(t string) string {
	return "(" + t + ".status IN ('success','warning') AND " + t + ".trigger<>'recovered' AND " + t + ".finished_at < now() + interval '10 minutes'" +
		" AND (" + t + ".kind<>'sql-log' OR coalesce(" + t + ".snapshot_id,'')<>'' OR " + t + ".status='success' AND EXISTS (SELECT 1 FROM jobs gj WHERE gj.id=" + t + ".job_id AND gj.options->>'sql_engine' IN ('postgres','mysql')))" +
		" AND " + batchOK(t) + ")"
}

// newestCopied tells for each copy job with a good run when it last brought
// over a new backup: the end of its first good run that began after the
// newest backup of the source job its last good run could see. While the
// source job fails, the copies find nothing new and that time stays.
func (s *Store) newestCopied(ctx context.Context) (map[int64]*time.Time, error) {
	rows, err := s.db.Query(ctx, `SELECT j.id, (SELECT min(f.finished_at) FROM runs f WHERE f.job_id=j.id AND f.kind='copy' AND `+goodRun("f")+` AND coalesce(f.started_at, f.queued_at) >= src.at)
		FROM jobs j
		CROSS JOIN LATERAL (SELECT coalesce(c.started_at, c.queued_at) AS at FROM runs c WHERE c.job_id=j.id AND c.kind='copy' AND `+goodRun("c")+` ORDER BY c.finished_at DESC LIMIT 1) last
		LEFT JOIN LATERAL (SELECT max(b.finished_at) AS at FROM runs b WHERE b.job_id=j.source_job_id AND b.kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log')
			AND b.finished_at <= last.at AND `+goodRun("b")+`) src ON true
		WHERE j.kind='copy' AND j.source_job_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	out := map[int64]*time.Time{}
	var id int64
	var at *time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &at}, func() error {
		out[id] = nil
		if at != nil {
			t := *at
			out[id] = &t
		}
		return nil
	})
	return out, err
}

func (s *Store) coveragePoints(ctx context.Context) (map[int64]int, error) {
	rows, err := s.db.Query(ctx, `SELECT job_id, count(DISTINCT coalesce(batch, id)) FROM runs
		WHERE job_id IS NOT NULL AND kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup')
		AND status IN ('success','warning') AND coalesce(snapshot_id,'') <> '' AND NOT expired GROUP BY job_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (s *Store) coverageLast(ctx context.Context) ([]lastCoverage, error) {
	rows, err := s.db.Query(ctx, `WITH last AS (SELECT DISTINCT ON (job_id, kind='sql-log') job_id, id, batch, finished_at FROM runs
		WHERE job_id IS NOT NULL AND kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log')
		AND `+goodRun("runs")+` ORDER BY job_id, kind='sql-log', finished_at DESC)
		SELECT l.job_id, r.kind, l.finished_at, r.details, r.stats FROM last l JOIN runs r ON r.id=l.id OR (l.batch IS NOT NULL AND r.batch=l.batch)
		ORDER BY l.job_id, r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lastCoverage
	for rows.Next() {
		var l lastCoverage
		if err := rows.Scan(&l.jobID, &l.kind, &l.finishedAt, &l.details, &l.stats); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) coverageSQL(ctx context.Context) (map[int64][]byte, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT ON (job_id) job_id, details FROM runs
		WHERE job_id IS NOT NULL AND kind='sql-backup' AND status IN ('success','warning') AND details IS NOT NULL ORDER BY job_id, finished_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]byte{}
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		out[id] = b
	}
	return out, rows.Err()
}

// Attention is something on the dashboard that needs a look.
type Attention struct {
	Severity string // failed | warning
	Title    string
	Detail   string
	Link     string
	// Action is a form (POST) that deals with it, e.g. Remove now for a
	// leftover snapshot; "" when there is none.
	Action string
	// ActionLabel and ActionTitle name the button (default: Remove now);
	// ActionPerm is the permission it needs (default: agents).
	ActionLabel, ActionTitle, ActionPerm string
	// ViewPerm is the permission to see the entry ("": everyone).
	ViewPerm Perm
}

// visibleAttention leaves out the entries u may not see.
func visibleAttention(att []Attention, u *User) []Attention {
	return slices.DeleteFunc(slices.Clone(att), func(a Attention) bool {
		return a.ViewPerm != "" && (u == nil || !u.Can(string(a.ViewPerm)))
	})
}

// attentionFailed counts the entries of severity failed (the health
// banner of the dashboard is red with one, else yellow: #174).
func attentionFailed(att []Attention) int {
	n := 0
	for _, a := range att {
		if a.Severity == "failed" {
			n++
		}
	}
	return n
}

// attention lists failing jobs, offline agents and jobs without a recent
// successful backup.
func (s *Server) attention(ctx context.Context, now time.Time, l *language) []Attention {
	var out []Attention
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		return nil
	}
	// Without the jobs' newest backups nothing can be said about RPOs or
	// overdue jobs: log it instead of reporting every job as never backed
	// up (#109).
	cov, covErr := s.store.jobCoverage(ctx)
	if covErr != nil {
		s.log.Error("dashboard: read the jobs' newest backups", "err", covErr)
	}
	exists := map[int64]bool{}
	for _, j := range jobs {
		exists[j.ID] = true
	}
	for _, j := range jobs {
		if !j.Enabled {
			continue
		}
		link := fmt.Sprintf("/jobs/%d", j.ID)
		// A chain after a deleted job never starts again (LOW 2).
		if sc, err := ParseSchedule(j.Schedule); err == nil && sc.Kind == SchedChain && !exists[sc.AfterJob] {
			out = append(out, Attention{"warning", j.Name, l.T("runs after a job that was deleted, so it never starts: choose another job or a schedule"), link, "", "", "", "", ""})
			continue
		}
		if st := rpoState(j, cov[j.ID], now); covErr == nil && st.Missed {
			out = append(out, Attention{"failed", j.Name, l.T("RPO missed: %s", rpoText(l, st)), link, "", "", "", "", ""})
			continue
		}
		if j.LastStatus != nil && *j.LastStatus == api.StatusFailed {
			out = append(out, Attention{"failed", j.Name, l.T("the last run failed"), link, "", "", "", "", ""})
			continue
		}
		if covErr != nil {
			continue
		}
		sc, err := ParseSchedule(j.Schedule)
		if err != nil || sc.IsManual() || sc.Kind == SchedAfter || sc.Kind == SchedChain {
			continue
		}
		// Overdue: no success since the scheduled run before the last one
		// (so one run may still be in progress or just have failed).
		prev, ok := previousRun(sc, now, 2)
		if !ok {
			continue
		}
		c := cov[j.ID]
		switch {
		case c == nil || c.LastScheduled == nil:
			if j.CreatedAt.Before(prev) {
				out = append(out, Attention{"warning", j.Name, l.T("no successful backup yet"), link, "", "", "", "", ""})
			}
		case c.LastScheduled.Before(prev.Add(-time.Hour)):
			out = append(out, Attention{"warning", j.Name, l.T("last successful backup %s ago; scheduled runs since then did not succeed", humanAge(l, now.Sub(*c.LastScheduled))), link, "", "", "", "", ""})
		}
	}
	if refused := s.store.localRefusals(ctx); len(refused) > 0 {
		for _, j := range jobs {
			if at, ok := refused[j.ID]; ok {
				out = append(out, Attention{"warning", j.Name, l.T("%d backups in a row were started on %s itself; further ones are refused since %s. If nobody there did that, check the computer", repo.LocalKept, j.Hostname, at.Local().Format("2006-01-02 15:04")), fmt.Sprintf("/jobs/%d", j.ID), "", "", "", "", ""})
			}
		}
	}
	out = append(out, s.suspiciousAttention(ctx, l)...)
	if s.InitialPasswordInUse() {
		out = append(out, Attention{"warning", "admin", l.T("still has the generated initial password — change it under Account"), "/account", "", "", "", "", ""})
	}
	agents, _ := s.store.ListAgents(ctx)
	out = append(out, s.missingBackupAttention(ctx, l)...)
	cancelled, cancelledRepos := s.cancelledCheckAttention(ctx, l, now)
	out = append(out, s.overdueCheckAttention(ctx, l, now, cancelledRepos)...)
	out = append(out, s.missingGuestAttention(ctx, l)...)
	out = append(out, s.clusterVMAttention(ctx, l, agents, now)...)
	out = append(out, s.clusterWaitAttention(ctx, l, agents)...)
	out = append(out, osFamilyAttention(l, agents)...)
	out = append(out, s.noJobAttention(ctx, l, now)...)
	if bare := unprotectedAgents(agents, jobs, now); len(bare) > 0 {
		var names []string
		for _, a := range bare {
			names = append(names, a.Name())
		}
		shown := names
		if len(shown) > 5 {
			shown = append(shown[:5:5], "…")
		}
		out = append(out, Attention{"warning", l.T("Agents without backup"),
			l.T("%d agents are in no enabled backup job: %s", len(names), strings.Join(shown, ", ")), "/jobs", "", "", "", "", ""})
	}
	dups := s.dups.current(s.clock())
	skew := s.clocks.skewed(now)
	for _, a := range agents {
		if a.Recovery {
			continue
		}
		if d, ok := dups[a.ID]; ok {
			out = append(out, Attention{"failed", a.Name(), l.T("two machines use this agent (%s); its backups and restores are held — stop the copy or enroll it as a new machine", strings.Join(d.Machines, ", ")), "/agents", "", "", "", "", ""})
		}
		if d, ok := skew[a.ID]; ok {
			sev := "warning"
			if d >= 10*time.Minute || d <= -10*time.Minute {
				sev = "failed"
			}
			out = append(out, Attention{sev, a.Name(), skewText(l, d), "/agents", "", "", "", "", ""})
		}
		if a.Missing(now) { // the agent's own threshold, 15 minutes by default (#84)
			seen := l.T("agent never connected")
			if a.LastSeen != nil {
				seen = l.T("agent offline for %s", humanAge(l, now.Sub(*a.LastSeen)))
			}
			out = append(out, Attention{"warning", a.Name(), seen, fmt.Sprintf("/agents/%d#missing", a.ID), "", "", "", "", ""}) // where its threshold is set
		}
	}
	if usage, err := s.store.storageUsage(ctx, now); err == nil && len(usage) > 0 {
		targets, _ := s.store.ListTargets(ctx)
		for _, t := range targets {
			u := usage[t.ID]
			if u.OverWarnSize() {
				out = append(out, Attention{"warning", t.Name, sizeWarningText(l, t, u), "/targets#usage", "", "", "", "", ""})
			}
			if u == nil || u.Total == 0 {
				continue
			}
			switch soon := u.FullInDays >= 0 && u.FullInDays <= 30; {
			case u.UsedPercent() >= 90 || soon && u.FullInDays <= 7:
				out = append(out, Attention{"failed", t.Name, storageWarning(l, u), "/targets#usage", "", "", "", "", ""})
			case soon:
				out = append(out, Attention{"warning", t.Name, storageWarning(l, u), "/targets#usage", "", "", "", "", ""})
			}
		}
	}
	out = append(out, s.leftoverAttention(ctx, now, l, agents)...)
	out = append(out, s.tokenStopAttention(ctx, l, now)...)
	out = append(out, s.lockAttention(ctx, l, now)...)
	out = append(out, s.goneAttention(ctx, l, now)...)
	out = append(out, s.m365RightsAttention(ctx, l)...)
	out = append(out, s.reportAttention(ctx, l, now)...)
	out = append(out, cancelled...)
	if n := s.store.PendingApprovals(ctx); n > 0 {
		out = append(out, Attention{"warning", l.T("Approvals"), l.T("%d changes wait for a second user's approval", n), "/approvals", "", "", "", "", ""})
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].Severity == "failed" && out[k].Severity != "failed" })
	return out
}

func humanAge(l *language, d time.Duration) string {
	switch {
	case d < time.Hour:
		return l.T("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return l.T("%d h", int(d.Hours()))
	}
	return l.T("%d days", int(d.Hours()/24))
}

// Protection counts what the backups protect, for the dashboard.
type Protection struct {
	Machines, VMs, Databases, Shares int
}

func (s *Server) protection(ctx context.Context) Protection {
	var p Protection
	cov, err := s.store.jobCoverage(ctx)
	if err != nil {
		return p
	}
	jobs, _ := s.store.ListJobs(ctx)
	machines := map[int64]bool{}
	vms, dbs, shares := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, j := range jobs {
		c := cov[j.ID]
		if c == nil || c.LastOK == nil || j.Kind == JobCopy {
			continue
		}
		switch c.Unit {
		case "VM":
			for _, n := range c.Items {
				vms[fmt.Sprint(j.AgentID, j.VMwareHostID != nil, n)] = true
			}
		case "database":
			for _, n := range c.Items {
				dbs[fmt.Sprint(j.AgentID, n)] = true
			}
		default:
			if j.Kind == JobNAS {
				shares[j.Options.NASURL] = true
				continue
			}
			if j.Kind == JobM365 {
				continue // the agent only downloads
			}
			machines[j.AgentID] = true
		}
	}
	p.Machines, p.VMs, p.Databases, p.Shares = len(machines), len(vms), len(dbs), len(shares)
	return p
}

func jobKindTitle(k string) string {
	return map[string]string{JobFiles: "Files", JobImage: "Disk image", JobVM: "Virtual machines", JobSystem: "Linux system", JobCopy: "Backup copy", JobSQL: "Databases", JobNAS: "NAS shares", JobM365: "Microsoft 365"}[k]
}

// jobKindCount is a filter chip of the job list.
type jobKindCount struct {
	Kind, Title string
	Count       int
}

func jobKindCounts(jobs []Job) []jobKindCount {
	var out []jobKindCount
	for _, k := range []string{JobFiles, JobNAS, JobM365, JobImage, JobVM, JobSQL, JobSystem, JobCopy} {
		n := 0
		for _, j := range jobs {
			if j.Kind == k {
				n++
			}
		}
		if n > 0 {
			out = append(out, jobKindCount{k, jobKindTitle(k), n})
		}
	}
	return out
}

func failedJobs(jobs []Job) int {
	n := 0
	for _, j := range jobs {
		if j.LastStatus != nil && *j.LastStatus == api.StatusFailed {
			n++
		}
	}
	return n
}

// coverageMap is jobCoverage for templates (empty on errors).
func (s *Server) coverageMap(ctx context.Context) map[int64]*JobCoverage {
	m, err := s.store.jobCoverage(ctx)
	if err != nil {
		return map[int64]*JobCoverage{}
	}
	return m
}

// newestBackup is the newest successful full backup run of a job that
// lists what it protects (VM or SQL Server backups), or nil.
func (s *Store) newestBackup(ctx context.Context, jobID int64) (*Run, error) {
	rows, err := s.db.Query(ctx, `SELECT `+runCols+runFrom+` WHERE r.job_id=$1 AND r.kind IN ('vm-backup','sql-backup')
		AND r.status IN ('success','warning') AND r.details IS NOT NULL ORDER BY r.id DESC LIMIT 1`, jobID)
	if err != nil {
		return nil, err
	}
	runs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Run, error) { return scanRun(r) })
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

// previousRun returns the n-th latest scheduled time before now (n=1: the
// last one), looking back at most 40 days.
func previousRun(sc Schedule, now time.Time, n int) (time.Time, bool) {
	var times []time.Time
	t := now.Add(-40 * 24 * time.Hour)
	for i := 0; i < 20000; i++ {
		t = sc.Next(t)
		if t.IsZero() || t.After(now) {
			break
		}
		times = append(times, t)
	}
	if len(times) < n {
		return time.Time{}, false
	}
	return times[len(times)-n], true
}

// unprotectedAgents lists the agents that no enabled job backs up (as the
// agent of the job or as the proxy of a VMware job). Recovery agents and
// agents enrolled in the last hour (a job for several agents adds them
// within a minute) are left out.
func unprotectedAgents(agents []Agent, jobs []Job, now time.Time) []Agent {
	covered := map[int64]bool{}
	for _, j := range jobs {
		// A copy job backs up nothing of the agent that copies (#82).
		if j.Enabled && j.Kind != JobCopy {
			covered[j.AgentID] = true
		}
	}
	var out []Agent
	for _, a := range agents {
		if a.Recovery || covered[a.ID] || now.Sub(a.EnrolledAt) < time.Hour {
			continue
		}
		out = append(out, a)
	}
	return out
}
