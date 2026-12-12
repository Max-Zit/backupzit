package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/runinfo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// #167: a copy of a Linux system backup is browsed and restored like the
// original, from the copy's storage: the file browser (downloads need the
// same confirmation as from the original, only for users who may restore),
// file restores to an agent and the whole system restore. A copy made by an
// agent before 0.75 (no layout in its details) shows the layout of the
// source job's backup it holds. Copies of disk images still are not.
func TestSystemBackupCopyRestore(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	primary, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/primary?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.store.CreateTarget(ctx, server.Target{Name: "s3 copy", Kind: "s3", URL: "s3://" + s3.Host + "/backups/second?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "srv1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	lin := agents[0]
	sysJob, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobSystem, AgentID: lin.ID, TargetID: primary, Name: "srv1 system", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	copyJob, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: lin.ID, TargetID: second, Name: "srv1 copy", SourceJobID: &sysJob, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	layout := &repo.SystemLayout{OS: "Debian GNU/Linux 13 (trixie)", UEFI: true,
		Disks:       []repo.SystemDisk{{Name: "sda", Size: 32 << 30, Table: "gpt"}},
		FileSystems: []repo.SystemFS{{Device: "/dev/sda2", Type: "ext4", MountPoint: "/"}}}

	// The system backup (no data needed here: the copy is what is read).
	sysRun, _ := e.store.QueueBackup(ctx, sysJob, "manual")
	if r, err := e.store.ClaimRun(ctx, lin.ID); err != nil || r == nil || r.ID != sysRun {
		t.Fatalf("claim backup: %+v %v", r, err)
	}
	if err := e.store.FinishRun(ctx, lin.ID, sysRun, api.RunResult{Status: api.StatusSuccess, SnapshotID: strings.Repeat("ab", 32),
		Details: runinfo.System(&repo.Snapshot{System: layout})}); err != nil {
		t.Fatal(err)
	}

	// The copy, as an agent before 0.75 reports it: no details.
	copyRun, err := e.store.QueueBackup(ctx, copyJob, "manual")
	if err != nil {
		t.Fatal(err)
	}
	cr, err := e.store.ClaimRun(ctx, lin.ID)
	if err != nil || cr == nil || cr.ID != copyRun {
		t.Fatalf("claim copy: %+v %v", cr, err)
	}
	if !strings.Contains(cr.RepoURL, "/second/") {
		t.Fatalf("copy run repository: %s", cr.RepoURL)
	}
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "etc"), 0o755)
	os.WriteFile(filepath.Join(src, "etc", "hostname"), []byte("srv1\n"), 0o644)
	be, err := backend.Open(ctx, cr.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	c := *sn
	c.ID, c.System = repo.ID{}, layout
	snapID, err := r.SaveSnapshot(ctx, &c)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := e.store.FinishRun(ctx, lin.ID, copyRun, api.RunResult{Status: api.StatusSuccess, SnapshotID: snapID.String()}); err != nil {
		t.Fatal(err)
	}

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, page := admin.do("GET", fmt.Sprintf("/runs/%d", copyRun), nil)
	for _, want := range []string{fmt.Sprintf(`href="/runs/%d/files"`, copyRun), "Restore files from this backup", "Restore the whole system",
		"Debian GNU/Linux 13 (trixie)", `name="kind" value="system"`} {
		if !strings.Contains(page, want) {
			t.Errorf("copy run page lacks %q", want)
		}
	}

	comps, _ := fsutil.ParseSnapshotPath(src)
	etc := strings.Join(append(append([]string{}, comps...), "etc"), "/")
	_, _, page = admin.do("GET", fmt.Sprintf("/runs/%d/files?path=%s", copyRun, url.QueryEscape(etc)), nil)
	if !strings.Contains(page, `value="`+etc+`/hostname"`) {
		t.Errorf("file browser of the copy lacks the file: %s", page)
	}
	if !strings.Contains(page, `name="reauth_password"`) {
		t.Error("file browser of the copy does not ask for the download confirmation")
	}

	// Downloads ask for the confirmation, like from the original.
	dl := fmt.Sprintf("/runs/%d/files-download", copyRun)
	form := url.Values{"path": {etc}, "sel": {etc + "/hostname"}}
	if _, loc, _ := admin.do("POST", dl, form); !strings.Contains(unflash(loc), "to confirm") {
		t.Errorf("download from the copy without confirmation: %s", unflash(loc))
	}
	form.Set("reauth_password", "admin-pass-123")
	if code, loc, body := admin.do("POST", dl, form); code != 200 || body != "srv1\n" {
		t.Errorf("download from the copy with the password: %d %s %q", code, unflash(loc), body)
	}

	// Only users who may restore browse it.
	if _, err := e.store.CreateUser(ctx, server.User{Username: "vera", DisplayName: "Vera", Role: "viewer"}, "vera-password-1"); err != nil {
		t.Fatal(err)
	}
	vera := newClient(t, e)
	vera.login("vera", "vera-password-1")
	if code, _, _ := vera.do("GET", fmt.Sprintf("/runs/%d/files?path=%s", copyRun, url.QueryEscape(etc)), nil); code != 403 {
		t.Errorf("viewer browses the copy: %d", code)
	}
	if code, _, _ := vera.do("POST", fmt.Sprintf("/runs/%d/restore", copyRun), url.Values{"kind": {"system"}, "mode": {"disk"}, "disk_agent_id": {fmt.Sprint(lin.ID)},
		"device": {"/dev/sdb"}, "confirm_erase": {"on"}}); code != 403 {
		t.Errorf("viewer restores the copy: %d", code)
	}

	// Restores read the copy's storage and snapshot.
	restored := func(kind string) (repoURL string, target int64, snapshot string, paths []string) {
		t.Helper()
		if err := e.pool.QueryRow(ctx, `SELECT repo_url, target_id, snapshot_id, COALESCE(paths, '{}') FROM runs WHERE kind=$1 ORDER BY id DESC LIMIT 1`, kind).
			Scan(&repoURL, &target, &snapshot, &paths); err != nil {
			t.Fatalf("%s run: %v", kind, err)
		}
		return
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/files-pick-restore", copyRun), url.Values{"path": {etc}, "sel": {etc + "/hostname"},
		"mode": {"folder"}, "target": {"/restore"}, "agent_id": {fmt.Sprint(lin.ID)}, "verify": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("file restore from the copy: %s", unflash(loc))
	}
	if u, tid, snap, paths := restored("restore"); u != cr.RepoURL || tid != second || snap != snapID.String() || len(paths) != 1 || !strings.HasPrefix(paths[0], "/") {
		t.Errorf("file restore from the copy: %s %d %s %v", u, tid, snap, paths)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/restore", copyRun), url.Values{"kind": {"system"}, "mode": {"disk"}, "disk_agent_id": {fmt.Sprint(lin.ID)},
		"device": {"/dev/sdb"}, "confirm_erase": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("system restore from the copy: %s", unflash(loc))
	}
	if u, tid, snap, _ := restored("system-restore"); u != cr.RepoURL || tid != second || snap != snapID.String() {
		t.Errorf("system restore from the copy: %s %d %s", u, tid, snap)
	}

	// The restore wizard lists the copy as a system restore point of the
	// source job.
	_, _, page = admin.do("GET", fmt.Sprintf("/restore?type=system&src=job:%d", sysJob), nil)
	if !strings.Contains(page, fmt.Sprintf("run=%d", copyRun)) {
		t.Error("restore wizard lacks the copy of the system backup")
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/restore?type=system&src=job:%d&run=%d", sysJob, copyRun), nil)
	if !strings.Contains(page, fmt.Sprintf(`action="/runs/%d/restore"`, copyRun)) || !strings.Contains(page, `value="system"`) {
		t.Error("restore wizard has no system restore form for the copy")
	}

	// Copies of disk images are not restored in the console.
	disk0 := 0
	imgJob, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobImage, AgentID: lin.ID, TargetID: primary, Name: "srv1 image", ImageDisk: &disk0, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	imgCopy, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: lin.ID, TargetID: second, Name: "image copy", SourceJobID: &imgJob, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Its agent claims a system layout: the source job's kind decides.
	forged := `{"system":{"os":"Forged Linux","disks":[{"name":"sda","size":1073741824,"table":"gpt","partitions":1}]}}`
	var imgCopyRun int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
		VALUES ($1, $2, 'copy', 'manual', 'success', $3, $4, $5, $6, now(), now()) RETURNING id`, lin.ID, imgCopy, cr.RepoURL, second, snapID.String(), forged).Scan(&imgCopyRun); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.QueueSystemRestore(ctx, imgCopyRun, lin.ID, api.SystemRestore{Mode: "disk", Device: "/dev/sdb"}); err == nil {
		t.Error("system restore from a copy of a disk image")
	}
	if _, err := e.store.QueueRestore(ctx, imgCopyRun, lin.ID, "/restore", nil, false); err == nil {
		t.Error("file restore from a copy of a disk image")
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/runs/%d", imgCopyRun), nil)
	if strings.Contains(page, fmt.Sprintf(`href="/runs/%d/files"`, imgCopyRun)) || strings.Contains(page, "Restore the whole system") {
		t.Error("copy of a disk image offers the file browser or a system restore")
	}
	if strings.Contains(page, "Forged Linux") {
		t.Error("copy of a disk image shows the layout its agent claims")
	}
	// A VM copy whose jobs are gone lists guests: a layout next to them is
	// not believed either.
	var vmCopyRun int64
	vmForged := `{"guests":[{"vmid":101,"type":"qemu","name":"web","disks":1}],"system":{"os":"Forged Linux","disks":[{"name":"sda","size":1073741824,"table":"gpt","partitions":1}]}}`
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, job_name, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
		VALUES ($1, NULL, 'vm copy', 'copy', 'manual', 'success', $2, $3, $4, $5, now(), now()) RETURNING id`, lin.ID, cr.RepoURL, second, snapID.String(), vmForged).Scan(&vmCopyRun); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.QueueSystemRestore(ctx, vmCopyRun, lin.ID, api.SystemRestore{Mode: "disk", Device: "/dev/sdb"}); err == nil {
		t.Error("system restore from a VM copy that claims a layout")
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/runs/%d", vmCopyRun), nil)
	if strings.Contains(page, "Restore the whole system") || strings.Contains(page, "Forged Linux") {
		t.Error("VM copy that claims a layout offers a system restore")
	}
}

// #167: the agent reports the disk layout of a copied Linux system backup,
// so its copy run shows it and offers the system restore even when the
// source job is gone.
func TestSystemBackupCopyReportsLayout(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	ag.VSS = false
	agents, _ := e.store.ListAgents(ctx)
	primary, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(t.TempDir(), "nas")})
	second, _ := e.store.CreateTarget(ctx, server.Target{Name: "usb", Kind: "local", URL: filepath.Join(t.TempDir(), "usb")})
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644)
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: primary, Name: "srv1", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	backup, _ := e.store.QueueBackup(ctx, jobID, "manual")
	runAgent(t, ag)
	b, err := e.store.GetRun(ctx, backup)
	if err != nil || b.SnapshotID == "" {
		t.Fatalf("backup: %+v %v", b, err)
	}
	// The newest backup of the job is a system backup (the test machine
	// cannot make one: it is added to the repository).
	be, err := backend.Open(ctx, b.RepoURL, backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	sn, err := r.LoadSnapshot(ctx, b.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	c := *sn
	c.ID, c.Parent, c.Time = repo.ID{}, nil, sn.Time.Add(time.Minute)
	c.System = &repo.SystemLayout{OS: "Rocky Linux 10.1", Disks: []repo.SystemDisk{{Name: "vda", Size: 20 << 30, Table: "gpt"}}}
	if _, err := r.SaveSnapshot(ctx, &c); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET kind='system' WHERE id=$1`, jobID); err != nil {
		t.Fatal(err)
	}
	copyJob, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: agents[0].ID, TargetID: second, Name: "srv1 copy", SourceJobID: &jobID, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	copyRun, _ := e.store.QueueBackup(ctx, copyJob, "manual")
	runAgent(t, ag)
	cr, err := e.store.GetRun(ctx, copyRun)
	if err != nil || cr.Status != api.StatusSuccess || !strings.Contains(string(cr.Details), "Rocky Linux 10.1") {
		t.Fatalf("copy run: %s %s %s", cr.Status, cr.Message, cr.Details)
	}
	// The jobs are gone: the copy is still a system backup to restore.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET job_id=NULL, job_name='srv1 copy' WHERE id=$1`, copyRun); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, page := admin.do("GET", fmt.Sprintf("/runs/%d", copyRun), nil)
	for _, want := range []string{"Rocky Linux 10.1", "Restore the whole system"} {
		if !strings.Contains(page, want) {
			t.Errorf("copy run page lacks %q", want)
		}
	}
	// Refused only because this agent is no Proxmox VE node.
	if _, err := e.store.QueueSystemRestore(ctx, copyRun, agents[0].ID, api.SystemRestore{Mode: "pve-vm", Storage: "local-lvm"}); err == nil || strings.Contains(err.Error(), "no system backup") {
		t.Errorf("system restore from the copy: %v", err)
	}
}
