package server_test

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/simulator"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/server"
)

// The password of an ESXi host changes on its own page: checked before it is
// saved, confirmed, never shown, and the host keeps its jobs and repository.
func TestVMwareCredentialsChange(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	model := simulator.ESX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	model.Service.Listen = &url.URL{User: url.UserPassword("root", "right-pass")} // otherwise any password signs in
	sim := model.Service.NewServer()
	defer sim.Close()
	user := sim.URL.User.Username()
	pass, _ := sim.URL.User.Password()
	id, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "esx1", Address: sim.URL.Host, Username: user, Password: "expired", RepoDir: "esxi-esx1"})
	if err != nil {
		t.Fatal(err)
	}
	get := func() server.VMwareHost { h, _ := e.store.GetVMwareHost(ctx, id); return h }
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	page := fmt.Sprintf("/vmware/%d/access", id)
	if _, _, body := admin.do("GET", page, nil); !strings.Contains(body, `name="password"`) || !strings.Contains(body, `name="reauth_password"`) || strings.Contains(body, "expired") {
		t.Error("the page lacks a field or shows the saved password")
	}
	if _, _, body := admin.do("GET", "/agents", nil); !strings.Contains(body, page) {
		t.Error("the host's row has no link to change the credentials")
	}
	post := func(v url.Values) string { _, loc, _ := admin.do("POST", page, v); return unflash(loc) }
	if m := post(url.Values{"password": {pass}}); !strings.Contains(m, "password to confirm") || get().Password != "expired" {
		t.Fatalf("saved without a confirmation: %s", m)
	}
	if m := post(url.Values{"reauth_password": {"admin-pass-123"}}); !strings.Contains(m, "Nothing changed") {
		t.Fatalf("empty form: %s", m)
	}
	if m := post(url.Values{"password": {"wrong"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(m, "Not saved: the host cannot be reached") || get().Password != "expired" {
		t.Fatalf("wrong password: %s, saved %q", m, get().Password)
	}
	if m := post(url.Values{"password": {pass}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(m, "Credentials of esx1 saved") {
		t.Fatalf("change: %s", m)
	}
	if h := get(); h.Password != pass || h.Username != user || h.RepoDir != "esxi-esx1" || h.LastError != "" {
		t.Fatalf("after the change: user %q, folder %q, error %q", h.Username, h.RepoDir, h.LastError)
	}
	var log string
	if err := e.pool.QueryRow(ctx, `SELECT string_agg(detail, '|') FROM audit_log WHERE action='vmware.access'`).Scan(&log); err != nil || log != "esx1: changed password" {
		t.Errorf("audit log: %q %v", log, err)
	}
}

// Through the proxy agent only the proxy can check: a password the host refuses
// is taken back.
func TestVMwareCredentialsThroughProxy(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.89.0")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	const fp = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	id, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "site", Address: "10.9.9.9", Username: "root", Password: "old", Thumbprint: fp, ProxyAgentID: &agents[0].ID, ViaProxy: true, RepoDir: "esxi-site"})
	if err != nil {
		t.Fatal(err)
	}
	inv, _ := json.Marshal(pve.Inventory{Platform: "vmware", Node: "site", Version: "ESXi 8.0.3"})
	// The proxy: signs in only with the password "new".
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		post := func(path string, body, out any) {
			b, _ := json.Marshal(body)
			req, _ := http.NewRequest("POST", e.ts.URL+path, bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
			if resp, err := e.ts.Client().Do(req); err == nil {
				if out != nil {
					_ = json.NewDecoder(resp.Body).Decode(out)
				}
				resp.Body.Close()
			}
		}
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			var pr api.PollResponse
			post(api.PathPoll, api.PollRequest{Hostname: "proxy1", OS: "Linux", Arch: "amd64", Version: "0.89.0"}, &pr)
			if pr.Run == nil || pr.Run.VMware == nil {
				continue
			}
			res := api.RunResult{Status: api.StatusFailed, Message: "incorrect user name or password"}
			if pr.Run.VMware.Password == "new" {
				d, _ := json.Marshal(api.VMwareProbe{Inventory: inv, Version: "8.0.3", APIWrites: true, Thumbprint: fp})
				res = api.RunResult{Status: api.StatusSuccess, Details: d}
			}
			post(fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, pr.Run.ID), res, nil)
		}
	}()
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	change := func(pw string) (string, string) {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/access", id), url.Values{"password": {pw}, "reauth_password": {"admin-pass-123"}})
		h, _ := e.store.GetVMwareHost(ctx, id)
		return unflash(loc), h.Password
	}
	if m, pw := change("wrong"); !strings.Contains(m, "Not saved") || !strings.Contains(m, "incorrect user name") || pw != "old" {
		t.Fatalf("wrong password: %s, saved %q", m, pw)
	}
	// The check with the earlier password, queued after that, ends first.
	for i := 0; i < 100; i++ {
		var n int
		_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE kind='vmware-probe' AND status IN ('queued','running')`).Scan(&n)
		if n == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if m, pw := change("new"); !strings.Contains(m, "Credentials of site saved") || strings.Contains(m, "as soon as it is free") || pw != "new" {
		t.Fatalf("right password: %s, saved %q", m, pw)
	}
	if h, _ := e.store.GetVMwareHost(ctx, id); h.LastError != "" {
		t.Errorf("error after the change: %s", h.LastError)
	}
}

// The proxy agent is offline: nobody could check the credentials, so they are
// not replaced.
func TestVMwareCredentialsProxyOffline(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.89.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET last_seen_at=now() - interval '1 day', version='0.89.0'`); err != nil {
		t.Fatal(err)
	}
	id, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "site", Address: "10.9.9.9", Username: "root", Password: "old", ProxyAgentID: &agents[0].ID, ViaProxy: true, RepoDir: "esxi-site"})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/access", id), url.Values{"password": {"new"}, "reauth_password": {"admin-pass-123"}})
	if h, _ := e.store.GetVMwareHost(ctx, id); !strings.Contains(unflash(loc), "proxy agent is offline") || h.Password != "old" {
		t.Errorf("%s, saved %q", unflash(loc), h.Password)
	}
}
