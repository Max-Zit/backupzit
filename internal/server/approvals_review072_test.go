package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// fourEyesPair turns four-eyes on with two administrators and returns
// their clients (the second one decides).
func fourEyesPair(t *testing.T, e *env) (admin, admin2 *client) {
	t.Helper()
	admin = newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create admin2: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	admin2 = newClient(t, e)
	admin2.login("admin2", "correct-horse-9")
	return admin, admin2
}

func newestPending(t *testing.T, e *env, action string) int64 {
	t.Helper()
	var id int64
	_ = e.pool.QueryRow(e.ctx, `SELECT id FROM approvals WHERE status='pending' AND action=$1 ORDER BY id DESC LIMIT 1`, action).Scan(&id)
	return id
}

// 0.72 review R2-4: an approved "Remove storage target" checks again that
// the console backup does not use the target (it may have been chosen for
// it after the request).
func TestApprovedTargetDeleteChecksConsoleBackup(t *testing.T) {
	e := setup(t)
	admin, admin2 := fourEyesPair(t, e)
	tid, err := e.store.CreateTarget(e.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/delete", tid), url.Values{}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	id := newestPending(t, e, "storage.delete")
	if err := e.store.SetSetting(e.ctx, "console_backup", server.ConsoleBackupSettings{Enabled: true, TargetID: tid, Hour: 3, Keep: 2}); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("approved although the console backup uses the target: %s", loc)
	}
	if _, err := e.store.GetTarget(e.ctx, tid); err != nil {
		t.Errorf("target removed: %v", err)
	}
}

func enrollTestAgent(t *testing.T, e *env, host string) int64 {
	t.Helper()
	token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
	cfg, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, host)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := e.pool.QueryRow(e.ctx, `UPDATE agents SET hostname=$2 WHERE uuid=$1 RETURNING id`, cfg.AgentUUID, host).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// 0.72 review R2-1: unticking the system databases of an SQL Server job
// waits for the second user, and the approval carries it out.
func TestFourEyesSQLSystemDatabases(t *testing.T) {
	e := setup(t)
	admin, admin2 := fourEyesPair(t, e)
	aid := enrollTestAgent(t, e, "sql1")
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET os='Windows Server 2022' WHERE id=$1`, aid); err != nil {
		t.Fatal(err)
	}
	tid, _ := e.store.CreateTarget(e.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	jobID, err := e.store.CreateJob(e.ctx, server.Job{Kind: server.JobSQL, AgentID: aid, TargetID: tid, Name: "db", Enabled: true,
		Options: server.JobOptions{SQLSystem: true}})
	if err != nil {
		t.Fatal(err)
	}
	_, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), url.Values{"name": {"db2"}, "sched_kind": {"manual"}})
	if !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	if j, _ := e.store.GetJob(e.ctx, jobID); !j.Options.SQLSystem || j.Name != "db2" {
		t.Fatalf("saved now: system %v, name %q", j.Options.SQLSystem, j.Name)
	}
	id := newestPending(t, e, "job.update")
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	if j, _ := e.store.GetJob(e.ctx, jobID); j.Options.SQLSystem {
		t.Error("approved change not carried out")
	}
}

// 0.72 review R2-2: a recovery agent cannot become the proxy of a VMware
// host, and with four-eyes approval neither can an offline one.
func TestVMwareProxyRefusesIdleAgent(t *testing.T) {
	e := setup(t)
	admin, _ := fourEyesPair(t, e)
	pa, pb := enrollTestAgent(t, e, "proxy-a"), enrollTestAgent(t, e, "proxy-b")
	hostID, err := e.store.CreateVMwareHost(e.ctx, server.VMwareHost{Name: "esx1", Address: "esx1.example", Username: "root", Password: "x",
		ProxyAgentID: &pa, RepoDir: "esxi-esx1_0001", Version: "8.0.3"})
	if err != nil {
		t.Fatal(err)
	}
	set := func() string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/proxy", hostID), url.Values{"proxy_agent_id": {fmt.Sprint(pb)}})
		return loc
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET recovery=true WHERE id=$1`, pb); err != nil {
		t.Fatal(err)
	}
	if loc := set(); !strings.Contains(loc, "err=") {
		t.Errorf("recovery agent accepted: %s", loc)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET recovery=false, last_seen_at=now()-interval '2 days' WHERE id=$1`, pb); err != nil {
		t.Fatal(err)
	}
	if loc := set(); !strings.Contains(loc, "err=") {
		t.Errorf("offline agent accepted with four-eyes: %s", loc)
	}
	if h, _ := e.store.GetVMwareHost(e.ctx, hostID); h.ProxyAgentID == nil || *h.ProxyAgentID != pa {
		t.Errorf("proxy changed: %v", h.ProxyAgentID)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET last_seen_at=now() WHERE id=$1`, pb); err != nil {
		t.Fatal(err)
	}
	if loc := set(); strings.Contains(loc, "err=") && strings.Contains(loc, "online") {
		t.Errorf("online agent refused: %s", loc)
	}
}
