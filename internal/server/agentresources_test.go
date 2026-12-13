package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #163: agents report their disks and memory; the console stores them
// (checked), shows them on the Agents page, the agent's page and next to
// the agent choice of the restore forms. Older agents show nothing.
func TestAgentResources(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)

	// A real agent reports what this computer has.
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "agent.json")
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	cfg, _ = agent.LoadConfig(cfgPath)
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	ag.VSS = false
	runAgent(t, ag)
	agents, _ := e.store.ListAgents(ctx)
	if len(agents) != 1 || agents[0].Resources == nil || agents[0].Resources.MemTotal == 0 || agents[0].ResourcesAt == nil {
		t.Fatalf("the agent's resources were not stored: %+v", agents[0].Resources)
	}
	real := agents[0]

	// An agent that sends a forged report, and an old one that sends none.
	enroll := func(host string, res *api.AgentResources) int64 {
		t.Helper()
		creds, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: host, OS: "Windows 11 Pro", Arch: "amd64", Version: "0.76.0"})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(api.PollRequest{Hostname: host, OS: "Windows 11 Pro", Arch: "amd64", Version: "0.76.0", Resources: res})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+creds.AgentUUID+":"+creds.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("poll: %d", resp.StatusCode)
		}
		for _, a := range mustAgents(t, e) {
			if a.Hostname == host {
				return a.ID
			}
		}
		t.Fatal("agent not found")
		return 0
	}
	res := &api.AgentResources{MemTotal: 16 << 30, MemAvailable: 6 << 30}
	res.Disks = append(res.Disks, api.DiskSpace{Mount: `C:\`, Total: 237 << 30, Free: 12 << 30}, api.DiskSpace{Mount: `<b>X:\`, Total: 100 << 30, Free: 200 << 30})
	for i := range 40 {
		res.Disks = append(res.Disks, api.DiskSpace{Mount: fmt.Sprintf(`M%d:\`, i), Total: 1 << 30, Free: 1 << 29})
	}
	pc := enroll("pc-res", res)
	old := enroll("pc-old", nil)
	a, _ := e.store.GetAgent(ctx, pc)
	if a.Resources == nil || len(a.Resources.Disks) != api.MaxAgentDisks || a.Resources.Disks[1].Free != 100<<30 {
		t.Fatalf("stored %+v", a.Resources)
	}
	if o, _ := e.store.GetAgent(ctx, old); o.Resources != nil {
		t.Fatal("resources for an agent that sent none")
	}

	_, _, raw := admin.do("GET", "/agents", nil)
	list := html.UnescapeString(raw)
	if !strings.Contains(list, `RAM 16.0 GiB, 6.0 GiB free`) || !strings.Contains(list, `<span class="mono">C:\</span> 12.0 GiB free of 237.0 GiB`) ||
		!strings.Contains(list, fmt.Sprintf(`href="/agents/%d#resources">+%d more disks`, pc, api.MaxAgentDisks-3)) {
		i := strings.Index(list, "pc-res")
		t.Errorf("Agents page lacks the disks and memory: %.3000s", list[max(i, 0):])
	}
	if strings.Contains(raw, "<b>X:") || !strings.Contains(raw, "&lt;b&gt;X:") {
		t.Error("a reported name is not escaped")
	}
	_, _, page := admin.do("GET", fmt.Sprint("/agents/", pc), nil)
	if !strings.Contains(page, `id="resources"`) || !strings.Contains(page, "M39:") && !strings.Contains(page, "M29:") || !strings.Contains(page, "94 %") {
		i := strings.Index(page, "resources")
		t.Errorf("agent page lacks the disks: %.3000s", page[max(i, 0):])
	}
	_, _, page = admin.do("GET", fmt.Sprint("/agents/", old), nil)
	if !strings.Contains(page, "Not reported yet") {
		t.Error("old agent's page")
	}

	// The restore form shows the free space next to each agent.
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "data")
	writeTree(t, src)
	jid, err := e.store.CreateJob(ctx, server.Job{AgentID: real.ID, TargetID: tid, Name: "docs", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := e.store.QueueBackup(ctx, jid, "manual")
	runAgent(t, ag)
	_, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", rid), nil)
	body = html.UnescapeString(body)
	if !strings.Contains(body, `pc-res — free: C:\ 12.0 GiB, <b>X:\ 100.0 GiB, M0:\ 512.0 MiB, M1:\ 512.0 MiB, …`) {
		t.Errorf("restore form lacks the free space")
	}
}

func mustAgents(t *testing.T, e *env) []server.Agent {
	t.Helper()
	a, err := e.store.ListAgents(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
