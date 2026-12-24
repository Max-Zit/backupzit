package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// flag records a suspicious backup of job.
func (x *sourceEnv) flag(t *testing.T, job int64) int64 {
	t.Helper()
	id := x.done(t, job)
	x.exec(t, `UPDATE runs SET anomaly='many files changed' WHERE id=$1`, id)
	x.exec(t, `UPDATE jobs SET retention_hold=true WHERE id=$1`, job)
	return id
}

var reviewedField = regexp.MustCompile(`name="reviewed" value="([^"]*)"`)

// C2: resuming retention covers the suspicious backups somebody has seen,
// not one that was flagged later, also when a second user approves it.
func TestReleaseHoldOnlyWhatWasReviewed(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	x.flag(t, job)
	path := fmt.Sprintf("/jobs/%d", job)
	release := func(c *client, reviewed string) string {
		t.Helper()
		_, loc, _ := c.do("POST", path+"/release-hold", url.Values{"reviewed": {reviewed}, "reauth_password": {"admin-pass-123"}})
		return unflash(loc)
	}
	seen := func() string {
		t.Helper()
		_, _, p := x.admin.do("GET", path, nil)
		m := reviewedField.FindStringSubmatch(p)
		if m == nil {
			t.Fatal("no form")
		}
		return m[1]
	}
	held := func() bool {
		j, _ := x.store.GetJob(x.ctx, job)
		return j.RetentionHold
	}
	first := seen()
	newer := x.flag(t, job)
	if loc := release(x.admin, first); !strings.Contains(loc, "another backup of this job was flagged") || !held() {
		t.Fatalf("released with a newer suspicious backup: %s", loc)
	}
	admin, admin2 := fourEyesPair(t, x.env)
	if loc := release(admin, seen()); !strings.Contains(loc, "Waiting for approval") {
		t.Fatalf("request: %s", loc)
	}
	third := x.flag(t, job)
	approve := func() string {
		t.Helper()
		_, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, x.env, "job.release_hold")), url.Values{})
		return unflash(loc)
	}
	if loc := approve(); !strings.Contains(loc, "another backup of this job was flagged") || !held() {
		t.Fatalf("an old approval released a newer suspicious backup: %s", loc)
	}
	var open int
	_ = x.pool.QueryRow(x.ctx, `SELECT count(*) FROM runs WHERE job_id=$1 AND anomaly<>'' AND NOT anomaly_ack`, job).Scan(&open)
	if open != 3 {
		t.Errorf("%d suspicious backups left to review, want 3 (%d and %d too)", open, newer, third)
	}
	release(admin, seen())
	if loc := approve(); !strings.Contains(loc, "Approved and carried out") || held() {
		t.Errorf("approved: %s", loc)
	}
	// A request from before 0.81 names no backups.
	x.flag(t, job)
	x.exec(t, `INSERT INTO approvals(action, object_id, object_name, payload, requested_by, change_key) VALUES('job.release_hold',$1,'docs','{}','admin','')`, job)
	if loc := approve(); !strings.Contains(loc, "resume retention again") || !held() {
		t.Errorf("request without backups: %s", loc)
	}
}

// C4: a restore or a restore test is no backup.
func TestLastGoodBackupIgnoresRestores(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	x.exec(t, `UPDATE runs SET finished_at=now() - interval '3 days' WHERE id=$1`, x.done(t, job))
	for _, kind := range []string{"verify", "restore", "repo-check"} {
		x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, status, repo_url, finished_at) VALUES($1,$2,$3,'success','',now())`, x.agent, job, kind)
	}
	sched, _, metric, _, err := x.store.LastGoodForTest(x.ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]time.Time{"schedule check": sched, "metric": metric} {
		if time.Since(at) < 48*time.Hour {
			t.Errorf("%s: last good backup %v, a restore counted", name, at)
		}
	}
}

// C6: a change of a job for several agents that no member can take is
// refused; one that some agents cannot take says so.
func TestGroupChangeRefusedByMembers(t *testing.T) {
	x := newSourceEnv(t)
	x.enroll(t, "old1", "Debian GNU/Linux 13", "0.5.0")
	_, loc, _ := x.admin.do("POST", "/jobs", url.Values{"name": {"all"}, "agent_id": {"group:all"}, "target_id": {fmt.Sprint(x.target)},
		"kind": {"files"}, "paths": {"/srv"}, "keep_last": {"7"}, "sched_kind": {"manual"}})
	groups, _ := x.store.ListJobGroups(x.ctx)
	if len(groups) != 1 {
		t.Fatalf("create: %s", unflash(loc))
	}
	page := fmt.Sprintf("/job-groups/%d", groups[0].ID)
	edit := func(v url.Values) string {
		t.Helper()
		f := url.Values{"name": {"all"}, "scope": {"all"}, "paths": {"/srv"}, "keep_last": {"7"}, "sched_kind": {"manual"}}
		for k, s := range v {
			f[k] = s
		}
		_, loc, _ := x.admin.do("POST", page+"/edit", f)
		return unflash(loc)
	}
	if loc := edit(url.Values{"sched_kind": {"daily"}, "sched_time": {"12:30"}, "sched_days": {"0", "1", "2", "3", "4", "5", "6"},
		"window": {"on"}, "window_from": {"20"}, "window_to": {"22"}}); !strings.Contains(loc, "outside the backup window") {
		t.Errorf("a start outside the window: %s", loc)
	}
	if g, _ := x.store.GetJobGroup(x.ctx, groups[0].ID); g.Schedule != "" {
		t.Errorf("schedule saved: %s", g.Schedule)
	}
	if loc := edit(url.Values{"paths": {"{users}/docs"}}); !strings.Contains(loc, "cannot take the change") || !strings.Contains(loc, "old1: ") || strings.Contains(loc, "srv1: ") {
		t.Errorf("a change one agent cannot take: %s", loc)
	}
	if _, _, p := x.admin.do("GET", page, nil); strings.Count(p, "keeps its old settings:") != 1 {
		t.Error("the group page does not name the agent with the old settings")
	}
	if loc := edit(url.Values{"paths": {"/srv/www"}}); !strings.Contains(loc, "Job saved.") {
		t.Errorf("a change all can take: %s", loc)
	}
	if _, _, p := x.admin.do("GET", page, nil); strings.Contains(p, "keeps its old settings:") {
		t.Error("the group page still names an agent")
	}
}

// C7: Connect after a reinstall leaves one member job per group.
func TestConnectKeepsOneGroupMember(t *testing.T) {
	for _, ran := range []bool{false, true} {
		t.Run(fmt.Sprintf("the new job ran %v", ran), func(t *testing.T) {
			x := newSourceEnv(t)
			tick := func() { server.NewScheduler(x.store, quietLog()).Tick(x.ctx, time.Now()) }
			x.admin.do("POST", "/jobs", url.Values{"name": {"all"}, "agent_id": {"group:all"}, "target_id": {fmt.Sprint(x.target)},
				"kind": {"files"}, "paths": {"/srv"}, "keep_last": {"7"}, "sched_kind": {"manual"}})
			members := func() []server.Job {
				jobs, _ := x.store.ListJobs(x.ctx)
				return jobs
			}
			if len(members()) != 1 {
				t.Fatal("no member job")
			}
			old := members()[0].ID
			x.done(t, old)
			if err := x.store.SoftRemoveAgent(x.ctx, x.agent); err != nil {
				t.Fatal(err)
			}
			again := x.enroll(t, "srv1", "Debian GNU/Linux 13", "0.80.0")
			tick()
			if m := members(); len(m) != 1 || m[0].ID == old {
				t.Fatalf("the reinstalled agent has no new member: %+v", m)
			}
			fresh := members()[0].ID
			if ran {
				x.done(t, fresh)
			}
			_, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/adopt", again), url.Values{"removed": {fmt.Sprint(x.agent)}})
			want := old
			if ran {
				want = fresh
				if !strings.Contains(unflash(loc), "already has the same job") {
					t.Errorf("message: %s", unflash(loc))
				}
			}
			for range 2 {
				if m := members(); len(m) != 1 || m[0].ID != want {
					t.Fatalf("members after connect: %+v, want job %d", m, want)
				}
				tick()
			}
			// One left over by an older console, that never ran, goes.
			x.exec(t, `INSERT INTO jobs(agent_id, target_id, name, paths, schedule, enabled, kind, group_id) SELECT agent_id, target_id, name, paths, schedule, enabled, kind, group_id FROM jobs`)
			tick()
			if m := members(); len(m) != 1 || m[0].ID != want {
				t.Errorf("the extra member stayed: %+v", m)
			}
			// With backups of its own it stays.
			x.exec(t, `INSERT INTO jobs(agent_id, target_id, name, paths, schedule, enabled, kind, group_id) SELECT agent_id, target_id, name, paths, schedule, enabled, kind, group_id FROM jobs`)
			x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, status, repo_url) SELECT agent_id, id, 'backup', 'success', '' FROM jobs`)
			tick()
			if m := members(); len(m) != 2 {
				t.Errorf("a member with backups was deleted: %+v", m)
			}
		})
	}
}

func (x *sourceEnv) smtp(t *testing.T, e server.EmailSettings) *testutil.SMTPServer {
	t.Helper()
	s, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	host, port, _ := net.SplitHostPort(s.Addr)
	e.Enabled, e.Host, e.Security, e.From = true, host, "none", "backup@example.com"
	e.Port, _ = strconv.Atoi(port)
	if err := x.store.SetSetting(x.ctx, "email", e); err != nil {
		t.Fatal(err)
	}
	return s
}

// C8: one recipient the mail server refuses does not stop the mail to the
// others; the settings page names it.
func TestMailGoesToAcceptedRecipients(t *testing.T) {
	x := newSourceEnv(t)
	s := x.smtp(t, server.EmailSettings{To: []string{"gone@example.com", "it@example.com", "Bcc: x@example.com\r\nX: y"}, OnFailure: true})
	s.Refuse("gone@example.com")
	fail := func() {
		x.exec(t, `INSERT INTO runs(agent_id, kind, status, repo_url, finished_at) VALUES($1,'backup','failed','',now())`, x.agent)
	}
	n := server.NewNotifier(x.store, quietLog(), func() string { return "" })
	now := time.Date(2026, 12, 1, 3, 0, 0, 0, time.Local)
	fail()
	n.Pass(x.ctx, now)
	n.Pass(x.ctx, now)
	m := s.Messages()
	if len(m) != 1 || fmt.Sprint(m[0].To) != "[it@example.com]" || !strings.Contains(m[0].Data, "To: it@example.com\r\n") || strings.Contains(m[0].Data, "X: y") {
		t.Fatalf("messages: %+v", m)
	}
	if _, _, p := x.admin.do("GET", "/settings/email", nil); !strings.Contains(p, "<b>gone@example.com</b>") || !strings.Contains(p, "no such mailbox") {
		t.Error("the settings do not name the refused recipient")
	}
	// Nobody accepted: not sent, tried again.
	s.Refuse("gone@example.com", "it@example.com")
	fail()
	n.Pass(x.ctx, now)
	s.Refuse()
	n.Pass(x.ctx, now)
	if m = s.Messages(); len(m) != 2 || len(m[1].To) != 2 {
		t.Fatalf("after all were refused once: %+v", m)
	}
	if _, _, p := x.admin.do("GET", "/settings/email", nil); strings.Contains(p, "<b>gone@example.com</b>") {
		t.Error("the settings still name a recipient that is accepted again")
	}
	// A new user's address is checked like an edited one's.
	for _, bad := range []string{"no address", "Ana <ana@example.com>", "a@example.com\r\nBcc: b@example.com"} {
		_, loc, _ := x.admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"ana"}, "role": {"viewer"},
			"email": {bad}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
		if !strings.Contains(unflash(loc), "invalid email address") {
			t.Errorf("%q: %s", bad, unflash(loc))
		}
	}
}

// C9: a run counts when it finished, once: a long backup that fails is in
// the figures, and consecutive reports leave none out.
func TestRunsCountWhenTheyFinish(t *testing.T) {
	x := newSourceEnv(t)
	run := func(status, queued, finished string) {
		t.Helper()
		x.exec(t, `INSERT INTO runs(agent_id, kind, status, repo_url, queued_at, started_at, finished_at, notified) VALUES($1,'backup',$2,'',$3::timestamptz,$3::timestamptz,$4::timestamptz,true)`, x.agent, status, queued, nil)
		if finished != "" {
			x.exec(t, `UPDATE runs SET finished_at=$1::timestamptz WHERE id=(SELECT max(id) FROM runs)`, finished)
		}
	}
	ago := func(d time.Duration) string { return time.Now().Add(-d).Format(time.RFC3339Nano) }
	run("failed", ago(30*time.Hour), ago(time.Hour))
	run("success", ago(50*time.Hour), ago(26*time.Hour))
	run("running", ago(time.Hour), "")
	if s, err := x.store.Summary(x.ctx); err != nil || s.Failed24h != 1 || s.Runs24h != 1 {
		t.Errorf("last 24 hours: %+v %v", s, err)
	}

	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.Local)
	at := func(h, m int) string {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute).Format(time.RFC3339Nano)
	}
	run("failed", at(20, 0), at(30, 0)) // ran past midnight
	for i, want := range []int{0, 1, 0} {
		rep, err := x.store.BuildReport(x.ctx, server.Period{From: day.AddDate(0, 0, i), To: day.AddDate(0, 0, i+1)}, server.ReportFilter{})
		if err != nil || rep.Failed != want || rep.Days[0].Failed != want {
			t.Errorf("report of day %d: %d failed (%+v), want %d %v", i, rep.Failed, rep.Days, want, err)
		}
	}

	// Daily mails: the second goes on where the first ended, also when they
	// are not exactly a day apart.
	s := x.smtp(t, server.EmailSettings{To: []string{"it@example.com"}, DailyReport: true, DailyHour: 8})
	n := server.NewNotifier(x.store, quietLog(), func() string { return "" })
	x.exec(t, `DELETE FROM runs`)
	run("failed", at(7, 0), at(7, 50))   // in the first
	run("success", at(8, 0), at(8, 5))   // between the two times of day: in the second
	run("warning", at(8, 0), at(32, 19)) // in the second
	run("failed", at(32, 0), at(32, 21)) // after the second
	n.Pass(x.ctx, day.Add(8*time.Hour+4*time.Minute))
	n.Pass(x.ctx, day.Add(32*time.Hour+20*time.Minute+30*time.Second))
	n.Pass(x.ctx, day.Add(5*24*time.Hour+8*time.Hour))
	m := s.Messages()
	if len(m) != 3 {
		t.Fatalf("%d mails", len(m))
	}
	for i, want := range []string{"Last 24 hours: 0 successful, 0 with warnings, 1 failed, 0 queued", "Last 24 hours: 1 successful, 1 with warnings, 0 failed, 0 queued",
		"Since the last report (2026-11-11 08:19): 0 successful, 0 with warnings, 1 failed, 0 queued"} {
		if !strings.Contains(m[i].Data, want) {
			t.Errorf("mail %d lacks %q: %s", i+1, want, m[i].Data)
		}
	}
}

// C10: the log backups of a full database backup are found without its job,
// never those of another one.
func TestSQLLogsWithoutTheJob(t *testing.T) {
	x := newSourceEnv(t)
	sql := func(job *int64, name, kind, first, last string, at int) int64 {
		t.Helper()
		run := map[string]string{"full": "sql-backup", "log": "sql-log"}[kind]
		var id int64
		if err := x.pool.QueryRow(x.ctx, `INSERT INTO runs(agent_id, job_id, job_name, kind, status, repo_url, target_id, snapshot_id, queued_at, details)
			VALUES($1,$2,$3,$4,'success','sftp://x/a/srv1',$5,'ab',now() - interval '1 day' + make_interval(mins => $6),$7) RETURNING id`, x.agent, job, name, run, x.target, at,
			fmt.Sprintf(`{"sql":{"instance":"","kind":%q,"databases":[{"name":"shop","first_lsn":%q,"last_lsn":%q,"start":"2026-12-01T00:00:00Z","finish":"2026-12-01T00:%02d:00Z"}]}}`, kind, first, last, at)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	until := func(full int64) int {
		t.Helper()
		r, err := x.store.GetRun(x.ctx, full)
		if err != nil {
			t.Fatal(err)
		}
		p := x.store.SQLRestorePoints(x.ctx, r)
		if len(p) != 1 {
			t.Fatalf("points: %+v", p)
		}
		if p[0].LogUntil.IsZero() {
			return 0
		}
		return p[0].LogUntil.Minute()
	}
	win := x.enroll(t, "win1", "Microsoft Windows Server 2025", "0.80.0")
	x.agent = win
	a := x.job(t, server.Job{Kind: server.JobSQL, Name: "db"})
	full := sql(&a, "", "full", "1", "10", 1)
	sql(&a, "", "log", "10", "20", 5)
	b := x.job(t, server.Job{Kind: server.JobSQL, Name: "db"}) // same name, same databases
	other := sql(&b, "", "full", "1", "10", 2)
	sql(&b, "", "log", "10", "30", 9)
	if got := until(full); got != 5 {
		t.Fatalf("with the job: logs until minute %d", got)
	}
	for _, id := range []int64{a, b} {
		if err := x.store.DeleteJob(x.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := until(full); got != 5 {
		t.Errorf("deleted job: logs until minute %d, want 5", got)
	}
	if got := until(other); got != 9 {
		t.Errorf("the other deleted job: logs until minute %d, want 9", got)
	}
	// Orphans from before 0.81 have the name only.
	older := sql(nil, "crm", "full", "1", "10", 1)
	sql(nil, "crm", "log", "10", "20", 6)
	sql(nil, "erp", "log", "10", "40", 8)
	if got := until(older); got != 6 {
		t.Errorf("by name: logs until minute %d, want 6", got)
	}
	// Found on storage.
	tg, _ := x.store.GetTarget(x.ctx, x.target)
	at := time.Now().Add(-48 * time.Hour)
	db := func(kind, first, last string, m int) *repo.SQLBackup {
		return &repo.SQLBackup{Kind: kind, Databases: []repo.SQLDatabase{{Name: "shop", FirstLSN: first, LastLSN: last, Finish: at.Truncate(time.Hour).Add(time.Duration(m) * time.Minute)}}}
	}
	if _, _, err := x.store.ImportRepo(x.ctx, tg, tg.URL, "found", []*repo.Snapshot{
		{ID: repo.ID{1}, Time: at, Hostname: "win9", Tags: []string{"job:7"}, SQL: db("full", "1", "10", 1)},
		{ID: repo.ID{2}, Time: at.Add(time.Minute), Hostname: "win9", Tags: []string{"job:8"}, SQL: db("log", "10", "50", 9)},
		{ID: repo.ID{3}, Time: at.Add(2 * time.Minute), Hostname: "win9", Tags: []string{"job:7"}, SQL: db("log", "10", "20", 5)},
	}); err != nil {
		t.Fatal(err)
	}
	var imported int64
	_ = x.pool.QueryRow(x.ctx, `SELECT id FROM runs WHERE snapshot_id=$1`, repo.ID{1}.String()).Scan(&imported)
	if got := until(imported); got != 5 {
		t.Errorf("imported: logs until minute %d, want 5", got)
	}
}

// C11: an interval that goes on while the backup window is closed starts
// when it opens; nothing is queued, cancelled or reported as missed.
func TestIntervalWaitsForWindow(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}, Schedule: `{"kind":"interval","every_minutes":60}`,
		Options: server.JobOptions{Window: true, WindowFrom: 20, WindowTo: 22}})
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.Local)
	x.exec(t, `UPDATE jobs SET last_scheduled_at=$2 WHERE id=$1`, job, day)
	runs := func() (n int) {
		_ = x.pool.QueryRow(x.ctx, `SELECT count(*) FROM runs WHERE job_id=$1`, job).Scan(&n)
		return n
	}
	s := server.NewScheduler(x.store, quietLog())
	for h := 1; h < 20; h++ {
		s.Tick(x.ctx, day.Add(time.Duration(h)*time.Hour+time.Second))
	}
	if n := runs(); n != 0 {
		t.Errorf("%d backups queued while the window was closed", n)
	}
	var misses map[string]any
	_ = x.store.GetSetting(x.ctx, "schedule_misses", &misses)
	if len(misses) != 0 {
		t.Errorf("reported as missed: %v", misses)
	}
	s.Tick(x.ctx, day.Add(20*time.Hour+time.Second))
	if n := runs(); n != 1 {
		t.Errorf("%d backups queued when the window opened, want 1", n)
	}
}

// C13: a chain may not come back through a copy job that runs after each
// backup of its source.
func TestChainCircleThroughCopy(t *testing.T) {
	x := newSourceEnv(t)
	src := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	cp := x.job(t, server.Job{Kind: server.JobCopy, Name: "copy", TargetID: x.second, SourceJobID: &src, Schedule: `{"kind":"after"}`})
	set := func(id int64, sched string) error {
		t.Helper()
		j, err := x.store.GetJob(x.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		j.Schedule = sched
		return x.store.UpdateJob(x.ctx, j)
	}
	afterCopy := fmt.Sprintf(`{"kind":"chain","after_job":%d}`, cp)
	if err := set(src, afterCopy); err == nil || !strings.Contains(err.Error(), "circle") {
		t.Errorf("source after its own copy: %v", err)
	}
	// The other way round: the copy job's schedule closes the circle.
	if err := set(cp, ""); err != nil {
		t.Fatal(err)
	}
	if err := set(src, afterCopy); err != nil {
		t.Fatalf("a copy job with no schedule: %v", err)
	}
	if err := set(cp, `{"kind":"after"}`); err == nil || !strings.Contains(err.Error(), "circle") {
		t.Errorf("copy after its source: %v", err)
	}
	if err := set(cp, `{"kind":"daily","times":["22:00"]}`); err != nil {
		t.Errorf("a copy at a fixed time: %v", err)
	}
}

// K2: with four-eyes approval a Microsoft 365 job moves to another tenant
// with another app: the app is checked before the request is made, its secret
// waits sealed in the request and is shown nowhere.
func TestM365TenantChangeApproved(t *testing.T) {
	fakeTenant(t, "User.Read.All", "Mail.Read", "Files.Read.All")
	x := newSourceEnv(t)
	form := func(tenant, client, secret string) url.Values {
		return url.Values{"name": {"office"}, "kind": {"m365"}, "agent_id": {fmt.Sprint(x.agent)}, "target_id": {fmt.Sprint(x.target)},
			"m365_form": {"1"}, "m365_tenant": {tenant}, "m365_client": {client}, "m365_secret": {secret},
			"m365_mail": {"on"}, "m365_onedrive": {"on"}, "sched_kind": {"manual"}, "keep_last": {"5"}}
	}
	job := x.job(t, server.Job{Kind: server.JobM365, Name: "office", Retention: repo.RetentionPolicy{KeepLast: 5},
		Options: server.JobOptions{M365Tenant: tenantA, M365Client: appA, M365Secret: "expired-secret"}})
	admin, admin2 := fourEyesPair(t, x.env)
	edit := func(secret string) string {
		t.Helper()
		_, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", job), form(tenantB, restApp, secret))
		return unflash(loc)
	}
	pending := func() (n int) {
		_ = x.pool.QueryRow(x.ctx, `SELECT count(*) FROM approvals WHERE status='pending'`).Scan(&n)
		return n
	}
	for _, bad := range []string{"", "wrong"} {
		if loc := edit(bad); !strings.Contains(loc, "client secret") || pending() != 0 {
			t.Errorf("secret %q: %s", bad, loc)
		}
	}
	if loc := edit("app-secret-value"); !strings.Contains(loc, "Waiting for approval") || pending() != 1 {
		t.Fatalf("request: %s", loc)
	}
	if j, _ := x.store.GetJob(x.ctx, job); j.Options.M365Tenant != tenantA || j.Options.M365Client != appA {
		t.Fatalf("changed without the approval: %+v", j.Options)
	}
	var payload string
	id := newestPending(t, x.env, "job.update")
	_ = x.pool.QueryRow(x.ctx, `SELECT payload::text FROM approvals WHERE id=$1`, id).Scan(&payload)
	if !strings.Contains(payload, "m365_secret") || strings.Contains(payload, "app-secret-value") {
		t.Errorf("the request keeps the secret as %s", payload)
	}
	for _, p := range []string{"/approvals", "/audit", fmt.Sprintf("/jobs/%d", job)} {
		if _, _, body := admin2.do("GET", p, nil); strings.Contains(body, "app-secret-value") || strings.Contains(body, "m365_secret&#34;") || strings.Contains(body, "has to be entered in the job") {
			t.Errorf("%s shows the secret or asks for it", p)
		}
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", unflash(loc))
	}
	rid, err := x.store.QueueBackup(x.ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if ar, err := x.srv.APIRun(x.ctx, rid); err != nil || ar.M365.Tenant != tenantB || ar.M365.Client != restApp || ar.M365.Secret != "app-secret-value" {
		t.Errorf("after the approval: %+v %v", ar, err)
	}
	_ = x.pool.QueryRow(x.ctx, `SELECT payload::text FROM approvals WHERE id=$1`, id).Scan(&payload)
	if strings.Contains(payload, "m365_secret") {
		t.Error("the decided request still holds the secret")
	}
	// A request from 0.80 has none.
	x.exec(t, `UPDATE jobs SET options=jsonb_set(jsonb_set(options, '{m365_tenant}', to_jsonb($2::text)), '{m365_client}', to_jsonb($3::text)) WHERE id=$1`, job, tenantA, appA)
	x.exec(t, `INSERT INTO approvals(action, object_id, object_name, payload, requested_by, change_key) SELECT action, object_id, object_name, payload, requested_by, '' FROM approvals WHERE id=$1`, id)
	_, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, x.env, "job.update")), url.Values{})
	if !strings.Contains(unflash(loc), "request the change again") {
		t.Errorf("request without a secret: %s", unflash(loc))
	}
	if j, _ := x.store.GetJob(x.ctx, job); j.Options.M365Tenant != tenantA {
		t.Error("the request without a secret changed the job")
	}
}

// C15: the audit log says that the commands of a job changed, not what they
// are: they may hold a password.
func TestAuditHidesCommands(t *testing.T) {
	x := newSourceEnv(t)
	form := url.Values{"name": {"docs"}, "kind": {"files"}, "agent_id": {fmt.Sprint(x.agent)}, "target_id": {fmt.Sprint(x.target)}, "paths": {"/srv"},
		"sched_kind": {"manual"}, "keep_last": {"5"}, "pre_command": {"dump --password=geheim-1"}, "reauth_password": {"admin-pass-123"}}
	_, loc, _ := x.admin.do("POST", "/jobs", form)
	jobs, _ := x.store.ListJobs(x.ctx)
	if len(jobs) != 1 || jobs[0].Options.PreCommand == "" {
		t.Fatalf("create: %s", unflash(loc))
	}
	form.Set("post_command", "notify --token geheim-2")
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobs[0].ID), form); !strings.Contains(loc, "msg=") {
		t.Fatalf("edit: %s", unflash(loc))
	}
	var log string
	_ = x.pool.QueryRow(x.ctx, `SELECT string_agg(detail, E'\n' ORDER BY id) FROM audit_log`).Scan(&log)
	if strings.Contains(log, "geheim") || strings.Contains(log, "dump") {
		t.Errorf("the audit log holds the commands: %s", log)
	}
	if !regexp.MustCompile(`commands changed: before sha256:[0-9a-f]{8}, after none`).MatchString(log) || !regexp.MustCompile(`before sha256:[0-9a-f]{8}, after sha256:[0-9a-f]{8}`).MatchString(log) {
		t.Errorf("the audit log does not tell that they changed: %s", log)
	}
	if _, _, p := x.admin.do("GET", fmt.Sprintf("/jobs/%d", jobs[0].ID), nil); !strings.Contains(p, "geheim-1") {
		t.Error("the job page lacks the command")
	}
}

// The calendar shows the runs on the day they started, also those at work.
func TestCalendarShowsRunningBackup(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "long one", Paths: []string{"/srv"}})
	x.exec(t, `INSERT INTO runs(agent_id, job_id, kind, status, repo_url, queued_at, started_at) VALUES($1,$2,'backup','running','',now() - interval '1 minute',now())`, x.agent, job)
	if _, _, p := x.admin.do("GET", "/calendar", nil); !strings.Contains(p, "long one") {
		t.Error("the calendar lacks the running backup")
	}
}
