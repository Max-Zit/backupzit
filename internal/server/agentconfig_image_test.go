package server_test

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// X2: disk-image and VM backups keep the agent's agent.json (a whole
// machine comes back enrolled), but the console never hands it out file
// by file: a ticked agent.json (any case, a stream of it, set-aside
// enrollments, pending-enrollment.json) is refused by the image and VM
// downloads and file restores before anything is read. (Links, short
// names and folders are covered by the vmfs and imaging tests.)
func TestImageAndVMBrowseRefuseAgentConfig(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "windows", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	repoURL := filepath.Join(t.TempDir(), "pc1")
	var imgRun, vmRun int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, started_at, finished_at)
		VALUES ($1, 'image-backup', 'manual', 'success', $2, $3, 'abcd', now(), now()) RETURNING id`, a.ID, repoURL, tid).Scan(&imgRun); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
		VALUES ($1, 'vm-backup', 'manual', 'success', $2, $3, 'abcd', '{"guests":[{"vmid":100,"type":"qemu","name":"web"}]}', now(), now()) RETURNING id`, a.ID, repoURL, tid).Scan(&vmRun); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	refused := func(what, loc string) {
		t.Helper()
		if !strings.Contains(unflash(loc), "configuration of a BackupZit agent") {
			t.Errorf("%s: not refused: %s", what, loc)
		}
	}
	imagePaths := []string{`\ProgramData\backupzit\agent.json`, `\PROGRAMDATA\BackupZit\Agent.json:secret`, `/ProgramData/backupzit/agent.json.replaced-20261201-120000`, `\ProgramData\backupzit\pending-enrollment.json`, `\Users\u\.config\backupzit\agent.json`}
	for _, p := range imagePaths {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/image-download", imgRun), url.Values{"part": {"1"}, "path": {`\`}, "sel": {`\Windows\win.ini`, p}})
		refused("image download "+p, loc)
		_, loc, _ = admin.do("POST", fmt.Sprintf("/runs/%d/files-restore", imgRun), url.Values{"reauth_password": {"admin-pass-123"}, "part": {"1"}, "path": {`\`}, "sel": {p}, "agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {`D:\r`}})
		refused("image file restore "+p, loc)
		if _, err := e.store.QueueImageFileRestore(ctx, imgRun, a.ID, 1, []string{`\Users`, p}, `D:\r`); err == nil {
			t.Errorf("QueueImageFileRestore %s: queued", p)
		}
	}
	if _, err := e.store.QueueImageFileRestore(ctx, imgRun, a.ID, 1, []string{`\ProgramData\backupzit\agent.log`, `\Users\bob\agent.json`}, `D:\r`); err != nil {
		t.Errorf("other files: %v", err)
	}

	vmPaths := []string{"/etc/backupzit/agent.json", "/ETC/backupzit/pending-enrollment.json", `/ProgramData/backupzit/agent.json`, "/Library/Application Support/BackupZit/agent.json", "/home/u/.config/backupzit/agent.json"}
	for _, p := range vmPaths {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/vmdownload", vmRun), url.Values{"vmid": {"100"}, "path": {"/"}, "sel": {"/etc/hosts", p}})
		refused("VM download "+p, loc)
		if _, err := e.store.QueueVMFileRestore(ctx, vmRun, a.ID, api.VMFileRestore{VMID: 100, Paths: []string{"/etc", p}, Target: "/tmp/r"}); err == nil {
			t.Errorf("QueueVMFileRestore %s: queued", p)
		}
	}
	if _, err := e.store.QueueVMFileRestore(ctx, vmRun, a.ID, api.VMFileRestore{VMID: 100, Paths: []string{"/etc/backupzit/server.env", "/home/bob/agent.json", "/home/u/.config/other/agent.json"}, Target: "/tmp/r"}); err != nil {
		t.Errorf("other files: %v", err)
	}
}
