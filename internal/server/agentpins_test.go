package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.71 X1: an agent that reports another operating system family later
// keeps the jobs of the family it reported first, so it cannot join the
// jobs (and the storage access) of another system's group. The change is
// audited once and shown on the dashboard.
func TestOSFamilyPinnedForGroups(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.71.0")
	if err != nil {
		t.Fatal(err)
	}
	poll := func(osName string) {
		b, _ := json.Marshal(api.PollRequest{Hostname: "files01", OS: osName, Arch: "amd64", Version: "0.71.0"})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("poll: %d", resp.StatusCode)
		}
	}
	poll("Ubuntu 24.04.1 LTS")
	win, err := e.store.CreateJobGroup(ctx, server.JobGroup{Kind: server.JobFiles, Name: "all windows", Scope: server.GroupWindows, TargetID: target, Paths: []string{`C:\Data`}})
	if err != nil {
		t.Fatal(err)
	}
	lin, err := e.store.CreateJobGroup(ctx, server.JobGroup{Kind: server.JobFiles, Name: "all linux", Scope: server.GroupLinux, TargetID: target, Paths: []string{"/data"}})
	if err != nil {
		t.Fatal(err)
	}
	members := func(gid int64) int {
		if err := e.store.SyncGroups(ctx); err != nil {
			t.Fatal(err)
		}
		jobs, _ := e.store.ListJobs(ctx)
		n := 0
		for _, j := range jobs {
			if j.GroupID != nil && *j.GroupID == gid {
				n++
			}
		}
		return n
	}
	notices := func() int {
		list, _ := e.store.ListAudit(ctx, 100)
		n := 0
		for _, x := range list {
			if x.Action == "agent.os_family" {
				n++
			}
		}
		return n
	}
	if members(win) != 0 || members(lin) != 1 || notices() != 0 {
		t.Fatalf("Linux agent: windows %d, linux %d members, %d notices", members(win), members(lin), notices())
	}
	poll("Windows Server 2022")
	poll("Windows Server 2022")
	if members(win) != 0 || members(lin) != 1 {
		t.Fatalf("after claiming Windows: windows %d, linux %d members", members(win), members(lin))
	}
	agents, _ := e.store.ListAgents(ctx)
	if len(agents) != 1 || agents[0].OS != "Windows Server 2022" || agents[0].OSFamily != server.GroupLinux || agents[0].IsWindows() {
		t.Fatalf("agent %+v", agents)
	}
	if notices() != 1 {
		t.Fatalf("%d audit entries for the change, want 1", notices())
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, page := admin.do("GET", "/", nil); !strings.Contains(page, "but reported a Linux system first") {
		t.Fatal("the dashboard does not show the other system")
	}
	poll("Debian GNU/Linux 13") // back to its own family: no new entry, no notice
	if _, _, page := admin.do("GET", "/", nil); strings.Contains(page, "but reported a Linux system first") || notices() != 1 {
		t.Fatal("still shown after the agent reported its own family again")
	}
}

// The update keeps existing agents in their jobs: the OS family they
// report now is pinned, and the Hyper-V cluster they report now trusted.
func TestAgentPinsMigration(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	var ids []int64
	for _, p := range []api.PollRequest{
		{Hostname: "HV1", OS: "Windows Server 2022", Hypervisor: json.RawMessage(`{"platform":"hyperv","node":"HV1","cluster_name":"HVC","guests":[],"storage":[]}`)},
		{Hostname: "mac", OS: "macOS 26.1"},
		{Hostname: "pve", OS: "Debian GNU/Linux 13", Hypervisor: json.RawMessage(`{"node":"pve","guests":[],"storage":[]}`)},
		{Hostname: "new"},
	} {
		cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.70.0")
		if err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		for _, a := range agents {
			if a.UUID == cfg.AgentUUID {
				if err := e.store.TouchAgent(ctx, a.ID, p, ""); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, a.ID)
			}
		}
	}
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET os='' WHERE hostname='new'`); err != nil {
		t.Fatal(err)
	}
	// As before 0.71: without the columns, then the migration.
	if _, err := e.pool.Exec(ctx, `ALTER TABLE agents DROP COLUMN os_family, DROP COLUMN hv_cluster_ok`); err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("migrations/058_agent_pins.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	want := []struct{ family, cluster string }{{server.GroupWindows, "HVC"}, {server.GroupMacOS, ""}, {server.GroupLinux, ""}, {"", ""}}
	for i, id := range ids {
		a, err := e.store.GetAgent(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if a.OSFamily != want[i].family || a.HVClusterOK != want[i].cluster {
			t.Errorf("%s: family %q cluster %q, want %+v", a.Hostname, a.OSFamily, a.HVClusterOK, want[i])
		}
	}
	if a, _ := e.store.GetAgent(ctx, ids[0]); !a.HVClusterTrusted() {
		t.Error("the cluster node is not trusted after the update")
	}
}
