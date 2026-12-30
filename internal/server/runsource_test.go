package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// sourceEnv is a console with a Linux agent and two storages.
type sourceEnv struct {
	*env
	admin         *client
	agent, target int64
	second        int64
}

func newSourceEnv(t *testing.T) *sourceEnv {
	t.Helper()
	x := &sourceEnv{env: setup(t)}
	x.admin = newClient(t, x.env)
	x.admin.login("admin", "admin-pass-123")
	x.agent = x.enroll(t, "srv1", "Debian GNU/Linux 13", "0.80.0")
	var err error
	if x.target, err = x.store.CreateTarget(x.ctx, server.Target{Name: "store", Kind: "sftp", URL: "sftp://bk@192.0.2.1/a", SFTPPassword: "pw-1", SFTPHostKey: "SHA256:" + strings.Repeat("A", 43)}); err != nil {
		t.Fatal(err)
	}
	if x.second, err = x.store.CreateTarget(x.ctx, server.Target{Name: "second", Kind: "sftp", URL: "sftp://bk@192.0.2.1/b", SFTPPassword: "pw-2", SFTPHostKey: "SHA256:" + strings.Repeat("A", 43)}); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *sourceEnv) enroll(t *testing.T, host, os, version string) int64 {
	t.Helper()
	token, _, _ := x.store.CreateEnrollmentToken(x.ctx, time.Hour)
	resp, err := x.store.EnrollAgent(x.ctx, api.EnrollRequest{Token: token, Hostname: host, OS: os, Arch: "amd64", Version: version})
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := x.pool.QueryRow(x.ctx, `SELECT id FROM agents WHERE uuid=$1`, resp.AgentUUID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// done runs a job once and records a backup of it.
func (x *sourceEnv) done(t *testing.T, job int64) int64 {
	t.Helper()
	rid, err := x.store.QueueBackup(x.ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	x.exec(t, `UPDATE runs SET status='success', started_at=now(), finished_at=now(), snapshot_id=$2 WHERE id=$1`, rid, strings.Repeat(fmt.Sprintf("%02x", rid%256), 32))
	return rid
}

func (x *sourceEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := x.pool.Exec(x.ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (x *sourceEnv) job(t *testing.T, j server.Job) int64 {
	t.Helper()
	if j.AgentID == 0 {
		j.AgentID = x.agent
	}
	if j.TargetID == 0 {
		j.TargetID = x.target
	}
	j.Enabled = true
	id, err := x.store.CreateJob(x.ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// C1: a backup of a network share goes back to its original location only
// when the console can hand the agent that share; also from a copy. In every
// other case it is refused, not written to the agent's own disk.
func TestNASOriginalLocation(t *testing.T) {
	x := newSourceEnv(t)
	nas := x.job(t, server.Job{Kind: server.JobNAS, Name: "nas", Options: server.JobOptions{NASURL: "smb://nas01/data/Scans", NASUser: "u", NASPassword: "pw"}})
	cp := x.job(t, server.Job{Kind: server.JobCopy, Name: "nas copy", TargetID: x.second, SourceJobID: &nas})
	backup, copied := x.done(t, nas), x.done(t, cp)
	original := func(run, agent int64) (*api.Run, error) {
		t.Helper()
		rid, err := x.store.QueueRestore(x.ctx, run, agent, "", nil, false)
		if err != nil {
			return nil, err
		}
		return x.srv.APIRun(x.ctx, rid)
	}
	offered := func(run int64) bool {
		t.Helper()
		_, _, page := x.admin.do("GET", fmt.Sprintf("/runs/%d", run), nil)
		if !strings.Contains(page, `value="folder"`) {
			t.Fatalf("run %d: no restore form", run)
		}
		return strings.Contains(page, `value="original"`)
	}
	for _, id := range []int64{backup, copied} {
		ar, err := original(id, x.agent)
		if err != nil || ar.NAS == nil || ar.NAS.URL != "smb://nas01/data/Scans" || ar.NAS.Password != "pw" {
			t.Errorf("run %d: %+v %v", id, ar, err)
		}
		if !offered(id) {
			t.Errorf("run %d: original location not offered", id)
		}
	}
	// An agent on another system connects shares elsewhere.
	win := x.enroll(t, "win1", "Microsoft Windows Server 2025", "0.80.0")
	if _, err := original(backup, win); err == nil || !strings.Contains(err.Error(), "another operating system") {
		t.Errorf("Windows agent: %v", err)
	}
	// Another folder of the same share: the share is what is connected.
	x.exec(t, `UPDATE jobs SET options=jsonb_set(options, '{nas_url}', '"smb://nas01/data"') WHERE id=$1`, nas)
	if _, err := original(copied, x.agent); err != nil {
		t.Errorf("other folder of the share: %v", err)
	}
	// Queued, then the job changes: refused when the agent asks for it.
	rid, err := x.store.QueueRestore(x.ctx, backup, x.agent, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	x.exec(t, `UPDATE jobs SET options=jsonb_set(options, '{nas_url}', '"smb://nas02/data"') WHERE id=$1`, nas)
	if ar, err := x.srv.APIRun(x.ctx, rid); err == nil {
		t.Errorf("queued restore got %+v", ar.NAS)
	}
	for _, id := range []int64{backup, copied} {
		if _, err := original(id, x.agent); err == nil || !strings.Contains(err.Error(), "another network share") {
			t.Errorf("run %d after the job changed: %v", id, err)
		}
		if offered(id) {
			t.Errorf("run %d after the job changed: original location offered", id)
		}
	}
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/runs/%d/restore", copied), url.Values{"agent_id": {fmt.Sprint(x.agent)}, "mode": {"original"}}); !strings.Contains(loc, "err=") {
		t.Errorf("form: %s", loc)
	}
	// The next backup is of the new share; a run from before 0.81 whose
	// share nobody knows needs an agent that checks.
	next := x.done(t, nas)
	if _, err := original(next, x.agent); err != nil {
		t.Errorf("backup of the new share: %v", err)
	}
	x.exec(t, `UPDATE runs SET source_ref='' WHERE id=$1`, next)
	if _, err := original(next, x.agent); err == nil || !strings.Contains(err.Error(), "0.81.0") {
		t.Errorf("unknown share, old agent: %v", err)
	}
	x.exec(t, `UPDATE agents SET version='0.81.0' WHERE id=$1`, x.agent)
	if _, err := original(next, x.agent); err != nil {
		t.Errorf("unknown share, new agent: %v", err)
	}
	// The job is deleted (and its copy job with it).
	if err := x.store.DeleteJob(x.ctx, nas); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{backup, copied, next} {
		if _, err := original(id, x.agent); err == nil || !strings.Contains(err.Error(), "is gone") {
			t.Errorf("run %d of a deleted job: %v", id, err)
		}
		if offered(id) {
			t.Errorf("run %d of a deleted job: original location offered", id)
		}
		if _, err := x.store.QueueRestore(x.ctx, id, x.agent, "/restore", nil, false); err != nil {
			t.Errorf("run %d of a deleted job into a folder: %v", id, err)
		}
	}
}

// K1: the copies of a deleted copy job are restored like before; for one
// from before 0.81 nobody knows what it holds, so the agent looks.
func TestCopiesOfDeletedJobs(t *testing.T) {
	x := newSourceEnv(t)
	files := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	system := x.job(t, server.Job{Kind: server.JobSystem, Name: "sys"})
	disk := 0
	win := x.enroll(t, "win1", "Microsoft Windows Server 2025", "0.80.0")
	image := x.job(t, server.Job{Kind: server.JobImage, Name: "image", AgentID: win, ImageDisk: &disk})
	copies := map[string]int64{}
	var jobs []int64
	for name, src := range map[string]int64{"files": files, "system": system, "image": image} {
		id := x.job(t, server.Job{Kind: server.JobCopy, Name: name + " copy", TargetID: x.second, SourceJobID: &src, AgentID: x.agent})
		x.done(t, src)
		copies[name] = x.done(t, id)
		jobs = append(jobs, id)
	}
	for _, id := range jobs {
		if err := x.store.DeleteJob(x.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	restore := func(name string) (*api.Run, error) {
		t.Helper()
		rid, err := x.store.QueueRestore(x.ctx, copies[name], x.agent, "/restore", nil, false)
		if err != nil {
			return nil, err
		}
		return x.srv.APIRun(x.ctx, rid)
	}
	for _, name := range []string{"files", "system"} {
		if ar, err := restore(name); err != nil || ar.FilesOnly {
			t.Errorf("%s copy: %+v %v", name, ar, err)
		}
		if _, _, p := x.admin.do("GET", fmt.Sprintf("/runs/%d", copies[name]), nil); !strings.Contains(p, `value="folder"`) {
			t.Errorf("%s copy: no restore form", name)
		}
	}
	if _, err := restore("image"); err == nil || !strings.Contains(err.Error(), "copies of disk images") {
		t.Errorf("image copy: %v", err)
	}
	if _, _, p := x.admin.do("GET", "/restore?type=files", nil); !strings.Contains(p, "files copy") || !strings.Contains(p, "system copy") || strings.Contains(p, "image copy") {
		t.Error("the wizard lacks the copies of deleted jobs")
	}
	// Copied before 0.81.
	x.exec(t, `UPDATE runs SET source_kind='' WHERE id=$1`, copies["files"])
	if _, err := restore("files"); err == nil || !strings.Contains(err.Error(), "0.81.0") {
		t.Errorf("unknown copy, old agent: %v", err)
	}
	x.exec(t, `UPDATE agents SET version='0.81.0' WHERE id=$1`, x.agent)
	if ar, err := restore("files"); err != nil || !ar.FilesOnly {
		t.Errorf("unknown copy, new agent: %+v %v", ar, err)
	}
	if _, _, p := x.admin.do("GET", fmt.Sprintf("/runs/%d", copies["files"]), nil); !strings.Contains(p, `value="folder"`) || !strings.Contains(p, "looks into it first") {
		t.Error("unknown copy: no restore form")
	}
}

const (
	tenantA = "0244a840-1973-4553-901c-ead0f5823b22"
	tenantB = "11111111-1973-4553-901c-ead0f5823b22"
	appA    = "6be64ab9-0b80-44b4-a37e-5dd8fb5644db"
	restApp = "7be64ab9-0b80-44b4-a37e-5dd8fb5644db"
)

// C14: Microsoft 365 backups go back into the tenant they were made of, also
// after the job was changed or deleted, and are never offered the original
// location.
func TestM365BackupKeepsItsTenant(t *testing.T) {
	x := newSourceEnv(t)
	x.agent = x.enroll(t, "srv2", "Debian GNU/Linux 13", "0.86.0")
	job := x.job(t, server.Job{Kind: server.JobM365, Name: "office", Options: server.JobOptions{M365Tenant: tenantA, M365Client: appA, M365Secret: "s"}})
	run := x.done(t, job)
	tenant := func(id int64) string {
		t.Helper()
		rid, err := x.store.QueueM365Restore(x.ctx, id, x.agent, api.M365Restore{Client: restApp, Paths: []string{"ana@contoso.test"}})
		if err != nil {
			return err.Error()
		}
		ar, err := x.srv.APIRun(x.ctx, rid)
		if err != nil {
			t.Fatal(err)
		}
		return ar.M365Restore.Tenant
	}
	check := func(when string, id int64) {
		t.Helper()
		if got := tenant(id); got != tenantA {
			t.Errorf("%s: restored into %s", when, got)
		}
		if _, err := x.store.QueueRestore(x.ctx, id, x.agent, "", nil, false); err == nil || !strings.Contains(err.Error(), "restored into a folder") {
			t.Errorf("%s: original location: %v", when, err)
		}
		if _, _, p := x.admin.do("GET", fmt.Sprintf("/runs/%d", id), nil); strings.Contains(p, `value="original"`) {
			t.Errorf("%s: original location offered", when)
		}
	}
	check("unchanged", run)
	queued, err := x.store.QueueBackup(x.ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	x.exec(t, `UPDATE jobs SET options=jsonb_set(options, '{m365_tenant}', to_jsonb($2::text)) WHERE id=$1`, job, tenantB)
	check("job changed", run)
	// A backup queued before the change does not put B's data into A's folder.
	if _, err := x.srv.APIRun(x.ctx, queued); err == nil {
		t.Error("the queued backup reads another tenant into the old one's repository")
	}
	if err := x.store.DeleteJob(x.ctx, job); err != nil {
		t.Fatal(err)
	}
	check("job deleted", run)
	if _, _, p := x.admin.do("GET", "/restore?type=m365", nil); !strings.Contains(p, "office") {
		t.Error("the wizard lacks the backup of the deleted job")
	}
	// A folder that names a domain, not the tenant's ID, and nothing else.
	x.exec(t, `UPDATE runs SET source_ref='', repo_url='sftp://bk@192.0.2.1/a/m365-contoso-com' WHERE id=$1`, run)
	if got := tenant(run); !strings.Contains(got, "does not know from which") {
		t.Errorf("unknown tenant: %s", got)
	}
}

// The runs recorded before 0.81 get their source from the jobs that are
// still there, from the folder of the tenant and from their paths.
func TestRunSourceMigration(t *testing.T) {
	x := newSourceEnv(t)
	files := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	nas := x.job(t, server.Job{Kind: server.JobNAS, Name: "nas", Options: server.JobOptions{NASURL: "smb://nas01/data"}})
	m365 := x.job(t, server.Job{Kind: server.JobM365, Name: "office", Options: server.JobOptions{M365Tenant: "contoso.onmicrosoft.com", M365Client: appA, M365Secret: "s"}})
	moved := x.job(t, server.Job{Kind: server.JobM365, Name: "moved", Options: server.JobOptions{M365Tenant: tenantA, M365Client: appA, M365Secret: "s"}})
	cp := x.job(t, server.Job{Kind: server.JobCopy, Name: "copy", TargetID: x.second, SourceJobID: &m365})
	want := map[int64][2]string{
		x.done(t, files): {"files", ""},
		x.done(t, nas):   {"nas", ""}, // the share may have changed: not known
		x.done(t, m365):  {"m365", "contoso.onmicrosoft.com"},
		x.done(t, moved): {"m365", tenantA},
		x.done(t, cp):    {"m365", "contoso.onmicrosoft.com"},
	}
	x.exec(t, `UPDATE jobs SET options=jsonb_set(options, '{m365_tenant}', to_jsonb($2::text)) WHERE id=$1`, moved, tenantB)
	for _, o := range []struct {
		kind, dir string
		paths     []string
		want      [2]string
	}{
		{"backup", "srv1_0011aabb", []string{"/srv"}, [2]string{}},
		{"backup", "srv1_0011aabb", []string{`C:\Data`, `{users}\Documents`}, [2]string{}},
		{"backup", "srv1_0011aabb", []string{}, [2]string{"nas", ""}},
		{"backup", "srv1_0011aabb", []string{"Projects"}, [2]string{"nas", ""}},
		{"backup", "srv1_0011aabb", []string{"/mnt/backupzit-nas/nas01/data"}, [2]string{"nas", ""}},
		{"backup", "srv1_0011aabb", []string{`\\nas01\data`}, [2]string{"nas", ""}},
		{"backup", "m365-" + tenantA, []string{"/ana@contoso.test"}, [2]string{"m365", tenantA}},
		{"backup", "m365-contoso-com", []string{}, [2]string{"m365", ""}},
		{"backup", "m365-gw_0011aabb", []string{"/srv"}, [2]string{}},
		{"copy", "m365-contoso-com", []string{}, [2]string{"m365", ""}},
		{"copy", "srv1_0011aabb", []string{}, [2]string{}},
	} {
		var id int64
		if err := x.pool.QueryRow(x.ctx, `INSERT INTO runs(agent_id, kind, status, repo_url, target_id, paths, snapshot_id) VALUES($1,$2,'success',$3,$4,$5,'ab') RETURNING id`,
			x.agent, o.kind, "sftp://bk@192.0.2.1/a/"+o.dir+"?x=1", x.target, o.paths).Scan(&id); err != nil {
			t.Fatal(err)
		}
		want[id] = o.want
	}
	x.exec(t, `ALTER TABLE runs DROP COLUMN source_kind, DROP COLUMN source_ref`)
	x.exec(t, `DELETE FROM schema_migrations WHERE name='100_run_source.sql'`)
	if err := server.Migrate(x.ctx, x.pool); err != nil {
		t.Fatal(err)
	}
	for id, w := range want {
		var kind, ref, loc string
		var paths []string
		if err := x.pool.QueryRow(x.ctx, `SELECT source_kind, source_ref, repo_url, paths FROM runs WHERE id=$1`, id).Scan(&kind, &ref, &loc, &paths); err != nil {
			t.Fatal(err)
		}
		if kind != w[0] || ref != w[1] {
			t.Errorf("%s %q: %q %q, want %q", loc, paths, kind, ref, w)
		}
	}
}

// Backups found on storage: what they hold is told by the snapshot. They
// are history, so no notice is due for them (C5).
func TestImportedRunsSource(t *testing.T) {
	x := newSourceEnv(t)
	at := time.Now().Add(-48 * time.Hour)
	sns := []*repo.Snapshot{
		{ID: repo.ID{1}, Time: at, Hostname: "nas-gw", Paths: []string{"/mnt/backupzit-nas/nas01/data"}, Stats: repo.SnapshotStats{Errors: []string{"x"}}},
		{ID: repo.ID{2}, Time: at, Hostname: "m365-contoso.com", Paths: []string{"/ana@contoso.com"}, Tags: []string{"m365"}},
		{ID: repo.ID{3}, Time: at, Hostname: "srv9", Paths: []string{"/srv"}},
	}
	tg, _ := x.store.GetTarget(x.ctx, x.target)
	if _, n, err := x.store.ImportRepo(x.ctx, tg, tg.URL, "found", sns); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	for i, w := range []string{"nas ", "m365 contoso.com", "files "} {
		var got string
		var told bool
		if err := x.pool.QueryRow(x.ctx, `SELECT source_kind || ' ' || source_ref, notified AND chat_notified FROM runs WHERE snapshot_id=$1`, sns[i].ID.String()).Scan(&got, &told); err != nil {
			t.Fatal(err)
		}
		if got != w || !told {
			t.Errorf("%v: %q, notices done %v", sns[i].Paths, got, told)
		}
	}
}
