package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #124: a tape target moves to another agent (a new computer, or the same
// one enrolled again) with its copy jobs; it needs the password, and a job
// whose source only the old agent reaches stays and stops the move.
func TestTapeTargetMovesToAnotherAgent(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	const debian = "Debian GNU/Linux 13 (trixie)"
	old := enrollTapeAgent(t, e, "tapeold", debian, "amd64")
	neu := enrollTapeAgent(t, e, "tapenew", debian, "amd64")
	win := enrollTapeAgent(t, e, "winbox", "Windows Server 2025", "amd64")
	nas, err := e.store.CreateTarget(ctx, server.Target{Name: "net", Kind: "sftp", URL: "sftp://u@192.0.2.1/b", SFTPPassword: "x", SFTPHostKey: "SHA256:GZOluQp7ySvSWpb0rIObH+JVhyjCqp282yujoUhAvY0"})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := e.store.CreateTarget(ctx, server.Target{Name: "disk", Kind: "local", URL: "/srv/b"})
	if err != nil {
		t.Fatal(err)
	}
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: old.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3", TapeDriveIndex: 2}})
	if err != nil {
		t.Fatal(err)
	}
	job := func(j server.Job) int64 {
		t.Helper()
		j.Schedule, j.Enabled = `{"kind":"manual"}`, true
		id, err := e.store.CreateJob(ctx, j)
		if err != nil {
			t.Fatalf("%s: %v", j.Name, err)
		}
		return id
	}
	src := job(server.Job{Name: "files", Kind: server.JobFiles, AgentID: old.id, TargetID: nas, Paths: []string{"/etc"}})
	cp := job(server.Job{Name: "to tape", Kind: server.JobCopy, AgentID: old.id, TargetID: tid, SourceJobID: &src})
	dsrc := job(server.Job{Name: "local files", Kind: server.JobFiles, AgentID: old.id, TargetID: disk, Paths: []string{"/etc"}})
	dcp := job(server.Job{Name: "local to tape", Kind: server.JobCopy, AgentID: old.id, TargetID: tid, SourceJobID: &dsrc})

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	move := func(agent int64, pw string) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/devices", tid), url.Values{"agent": {fmt.Sprint(agent)}, "drive": {"/dev/nst0"},
			"changer": {"/dev/sg3"}, "drive_index": {"2"}, "reauth_password": {pw}})
		return loc
	}
	agentOf := func() int64 {
		x, err := e.store.GetTarget(ctx, tid)
		if err != nil {
			t.Fatal(err)
		}
		return x.TapeAgentID
	}
	if loc := move(neu.id, ""); !strings.Contains(loc, "err=") || agentOf() != old.id {
		t.Fatalf("moved without the password: %s", loc)
	}
	if loc := move(win.id, "admin-pass-123"); !strings.Contains(loc, "err=") || agentOf() != old.id {
		t.Fatalf("moved to a Windows computer: %s", loc)
	}
	if loc := move(neu.id, "admin-pass-123"); !strings.Contains(loc, "err=") || !strings.Contains(loc, "local+to+tape") || agentOf() != old.id {
		t.Fatalf("moved although a job cannot follow: %s", loc)
	}
	if err := e.store.DeleteJob(ctx, dcp); err != nil {
		t.Fatal(err)
	}
	if loc := move(neu.id, "admin-pass-123"); !strings.Contains(loc, "msg=") || agentOf() != neu.id {
		t.Fatalf("move: %s", loc)
	}
	j, err := e.store.GetJob(ctx, cp)
	if err != nil || j.AgentID != neu.id || j.Options.CopyAgentID != neu.id {
		t.Fatalf("copy job after the move: agent %d, option %d, %v", j.AgentID, j.Options.CopyAgentID, err)
	}
	// The inventory after the move is the new agent's, with the drive number.
	if run := old.poll(t, e); run != nil && run["kind"] == api.RunTapeInventory {
		t.Fatal("the old agent got the inventory")
	}
	run := neu.poll(t, e)
	repo, _ := run["repository"].(map[string]any)
	if run["kind"] != api.RunTapeInventory || repo["tape_drive_index"] != float64(2) {
		t.Fatalf("inventory of the new agent: %v", run)
	}
	neu.finish(t, e, runID(t, run), api.RunResult{Status: api.StatusSuccess, Message: "ok"})
	// Its copy job runs there and may be saved again.
	if err := e.store.UpdateJob(ctx, j); err != nil {
		t.Fatalf("save the moved job: %v", err)
	}
	// Back to the source job's agent: the job follows its source again.
	if loc := move(old.id, "admin-pass-123"); !strings.Contains(loc, "msg=") {
		t.Fatalf("back: %s", loc)
	}
	if j, err = e.store.GetJob(ctx, cp); err != nil || j.AgentID != old.id || j.Options.CopyAgentID != 0 {
		t.Fatalf("copy job after the way back: agent %d, option %d, %v", j.AgentID, j.Options.CopyAgentID, err)
	}
}

// #124: the copies of a deleted job stay restorable from their tape set,
// unless the agent reported guests (a copy of VM backups).
func TestTapeCopyOfDeletedJobRestores(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	// An agent before 0.81.0 is refused (runsource.go); a test build of the
	// branch counts as its release.
	if err := e.store.TouchAgent(ctx, lin.id, api.PollRequest{Hostname: "tapehost", OS: "Debian GNU/Linux 13 (trixie)", Arch: "amd64", Version: "0.81.1+lto.1"}, ""); err != nil {
		t.Fatal(err)
	}
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0"}})
	if err != nil {
		t.Fatal(err)
	}
	copyRun := func(snapshot, details string) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, snapshot_id, details, started_at, finished_at)
			VALUES($1,'copy','manual','tape:///dev/nst0',$2,'success',$3,$4::jsonb,now(),now()) RETURNING id`, lin.id, tid, snapshot, details).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	restore := func(id int64) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/restore", id), url.Values{"agent_id": {fmt.Sprint(lin.id)}, "mode": {"folder"}, "target": {"/root/r"}, "includes": {"/etc/hosts"}})
		return loc
	}
	files := copyRun(strings.Repeat("a", 64), `{}`)
	if _, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", files), nil); !strings.Contains(body, fmt.Sprintf(`action="/runs/%d/restore"`, files)) {
		t.Fatal("no restore form on the copy of a deleted job")
	}
	if loc := restore(files); !strings.Contains(loc, "/runs/") || strings.Contains(loc, "err=") {
		t.Fatalf("restore: %s", loc)
	}
	vms := copyRun(strings.Repeat("b", 64), `{"guests":[{"vmid":100,"type":"vm","name":"vm1","disks":1,"platform":"vmware"}]}`)
	if loc := restore(vms); !strings.Contains(loc, "err=") {
		t.Fatalf("a copy of VM backups restored as files: %s", loc)
	}
}
