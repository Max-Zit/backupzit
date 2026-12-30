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
	"github.com/max-zit/backupzit/internal/server"
)

// An SSH host key that appears after a host was added is never taken by
// itself: neither from the proxy's check nor from a refused run. The Agents
// page offers it, and a password confirms it.
func TestVMwareSSHKeyIsConfirmed(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.86.0")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	const k1, k2 = "SHA256:DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD", "SHA256:EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE"
	id, err := e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "esx1", Address: "esx1.example", Username: "root", Password: "x", Thumbprint: "SHA256:AAAA", ProxyAgentID: &aid, ViaProxy: true, RepoDir: "esx1"})
	if err != nil {
		t.Fatal(err)
	}
	finish := func(kind string, res api.RunResult) {
		t.Helper()
		var run int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, vmware_host_id, started_at) VALUES ($1,$2,'manual','running','',$3,now()) RETURNING id`, aid, kind, id).Scan(&run); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res)
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s%s%d/finish", e.ts.URL, api.PathRunsPrefix, run), bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("finish: %d", resp.StatusCode)
		}
	}
	state := func() (pinned, seen string) {
		h, err := e.store.GetVMwareHost(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return h.SSHHostKey, h.NewSSHKey()
	}
	// A backup the agent refused, by its message (0.86) or that of an older one.
	finish("vm-backup", api.RunResult{Status: api.StatusFailed, Message: "VM web: the ESXi SSH host key changed (" + k2 + ", expected none confirmed yet: accept the key on the Agents page of the console)"})
	if p, n := state(); p != "" || n != k2 {
		t.Fatalf("after an older agent's refusal: pinned %q, offered %q", p, n)
	}
	finish("vm-backup", api.RunResult{Status: api.StatusFailed, Message: "3 VMs failed", Errors: []string{"VM web: the SSH host key " + k1 + " of the ESXi host is not confirmed yet, so"}})
	if p, n := state(); p != "" || n != k1 {
		t.Fatalf("after a refused backup: pinned %q, offered %q", p, n)
	}
	// The check of the proxy reports a key: offered, not pinned.
	d, _ := json.Marshal(api.VMwareProbe{Inventory: json.RawMessage(`{"platform":"vmware"}`), Version: "8.0.3", Thumbprint: "SHA256:AAAA", SSHHostKey: k2, SSHError: "x"})
	finish(api.KindVMwareProbe, api.RunResult{Status: api.StatusSuccess, Details: d})
	if p, n := state(); p != "" || n != k2 {
		t.Fatalf("after the check: pinned %q, offered %q", p, n)
	}
	path := fmt.Sprintf("/vmware/%d/ssh-key", id)
	if _, _, page := admin.do("GET", "/agents", nil); !strings.Contains(page, path) || !strings.Contains(page, k2) {
		t.Error("the Agents page does not offer the key")
	}
	if _, loc, _ := admin.do("POST", path, url.Values{"ssh_key": {k1}, "confirm": {"1"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "err=") {
		t.Errorf("another key accepted: %s", loc)
	}
	if code, _, page := admin.do("POST", path, url.Values{"ssh_key": {k2}, "unconfirmed": {"1"}}); code != 200 || !strings.Contains(page, `name="reauth_password"`) || !strings.Contains(page, `name="ssh_key" value="`+k2) {
		t.Errorf("does not ask: %d", code)
	}
	if _, loc, _ := admin.do("POST", path, url.Values{"ssh_key": {k2}, "confirm": {"1"}, "unconfirmed": {"1"}}); !strings.Contains(loc, "err=") {
		t.Errorf("without the password: %s", loc)
	}
	if p, _ := state(); p != "" {
		t.Fatal("pinned without a confirmation")
	}
	if _, loc, _ := admin.do("POST", path, url.Values{"ssh_key": {k2}, "confirm": {"1"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Errorf("accept: %s", unflash(loc))
	}
	if p, n := state(); p != k2 || n != "" {
		t.Errorf("accepted: pinned %q, offered %q", p, n)
	}
	finish("vm-backup", api.RunResult{Status: api.StatusFailed, Message: "the SSH host key " + k1 + " of the ESXi host is not confirmed yet"})
	if p, n := state(); p != k2 || n != "" {
		t.Errorf("a pinned key was replaced: %q, %q", p, n)
	}
}

// vmwareAccess is a console with a vCenter connection and two proxies.
func vmwareAccess(t *testing.T, e *env) (hostID, pa, pb int64) {
	t.Helper()
	pa, pb = enrollTestAgent(t, e, "proxy-a"), enrollTestAgent(t, e, "proxy-b")
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET os='linux', version='99.0.0', last_seen_at=now()`); err != nil {
		t.Fatal(err)
	}
	hostID, err := e.store.CreateVMwareHost(e.ctx, server.VMwareHost{Name: "vc1", Address: "vc1.example", Username: "root", Password: "x", Thumbprint: certOld,
		ProxyAgentID: &pa, ViaProxy: true, RepoDir: "esxi-vc1_0001", Inventory: json.RawMessage(`{"platform":"vmware","version":"vCenter 8.0.3"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE vmware_hosts SET last_error=$1, ssh_key_seen=$2`, "the host's certificate changed ("+certNew+", expected "+certOld+")", sshNew); err != nil {
		t.Fatal(err)
	}
	return hostID, pa, pb
}

var (
	certOld = "SHA256:" + strings.Repeat("A", 43)
	certNew = "SHA256:" + strings.Repeat("B", 43)
	sshNew  = "SHA256:" + strings.Repeat("C", 43)
)

// Whatever hands the password of a VMware host to another agent or server
// asks for a confirmation; a session alone is not enough.
func TestVMwareAccessNeedsConfirmation(t *testing.T) {
	e := setup(t)
	id, _, pb := vmwareAccess(t, e)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for _, c := range []struct {
		path string
		form url.Values
		done func(h server.VMwareHost) bool
	}{
		{"proxies", url.Values{"agent_id": {fmt.Sprint(pb)}}, func(h server.VMwareHost) bool { return len(h.ExtraProxies) == 1 }},
		{"certificate", url.Values{"thumbprint": {certNew}}, func(h server.VMwareHost) bool { return h.Thumbprint == certNew }},
		{"ssh-key", url.Values{"ssh_key": {sshNew}}, func(h server.VMwareHost) bool { return h.SSHHostKey == sshNew }},
		{"proxy", url.Values{"proxy_agent_id": {fmt.Sprint(pb)}}, func(h server.VMwareHost) bool { return *h.ProxyAgentID == pb }},
	} {
		path := fmt.Sprintf("/vmware/%d/%s", id, c.path)
		c.form.Set("unconfirmed", "1")
		get := func() server.VMwareHost {
			h, err := e.store.GetVMwareHost(e.ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return h
		}
		code, _, page := admin.do("POST", path, c.form)
		if code != 200 || !strings.Contains(page, `name="reauth_password"`) || c.done(get()) {
			t.Errorf("%s: does not ask: %d", c.path, code)
		}
		for k, v := range c.form { // the page sends the choice again
			if k != "unconfirmed" && !strings.Contains(page, `name="`+k+`" value="`+v[0]+`"`) {
				t.Errorf("%s: the page forgets %s", c.path, k)
			}
		}
		c.form.Set("confirm", "1")
		if _, loc, _ := admin.do("POST", path, c.form); !strings.Contains(loc, "err=") || c.done(get()) {
			t.Errorf("%s: done without the password: %s", c.path, unflash(loc))
		}
		c.form.Set("reauth_password", "admin-pass-123")
		if _, loc, _ := admin.do("POST", path, c.form); !strings.Contains(loc, "msg=") || !c.done(get()) {
			t.Errorf("%s: %s", c.path, unflash(loc))
		}
	}
}

// With four-eyes approval each of them waits for a second user, who sees
// what gets the password, and is then carried out with the same checks.
func TestVMwareAccessNeedsApproval(t *testing.T) {
	e := setup(t)
	id, _, pb := vmwareAccess(t, e)
	admin, admin2 := fourEyesPair(t, e)
	get := func() server.VMwareHost {
		h, err := e.store.GetVMwareHost(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	approve := func(action string) string {
		_, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, e, action)), url.Values{})
		return unflash(loc)
	}
	for _, c := range []struct {
		path, action string
		form         url.Values
		shown        string
		done         func(h server.VMwareHost) bool
	}{
		{"proxies", "vmware.proxies", url.Values{"agent_id": {fmt.Sprint(pb)}}, "proxy-b", func(h server.VMwareHost) bool { return len(h.ExtraProxies) == 1 }},
		{"certificate", "vmware.certificate", url.Values{"thumbprint": {certNew}}, certNew, func(h server.VMwareHost) bool { return h.Thumbprint == certNew }},
		{"ssh-key", "vmware.ssh_key", url.Values{"ssh_key": {sshNew}}, sshNew, func(h server.VMwareHost) bool { return h.SSHHostKey == sshNew }},
		{"proxy", "vmware.proxy", url.Values{"proxy_agent_id": {fmt.Sprint(pb)}}, "proxy-b", func(h server.VMwareHost) bool { return *h.ProxyAgentID == pb }},
	} {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/%s", id, c.path), c.form)
		if !strings.Contains(unflash(loc), "Waiting for approval") || c.done(get()) {
			t.Errorf("%s: not held: %s", c.path, unflash(loc))
			continue
		}
		if _, _, page := admin2.do("GET", "/approvals", nil); !strings.Contains(page, "vc1.example") || !strings.Contains(page, c.shown) {
			t.Errorf("%s: the approver does not see %s", c.path, c.shown)
		}
		if m := approve(c.action); !strings.Contains(m, "Approved") || !c.done(get()) {
			t.Errorf("%s: approve: %s", c.path, m)
		}
		var logged int
		e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action=$1 AND detail LIKE '%'||$2||'%'`, c.action, c.shown).Scan(&logged)
		if logged != 1 {
			t.Errorf("%s: %d entries of the audit log name it", c.path, logged)
		}
	}
	// An agent that reports another name since the request is not the one
	// the approver saw.
	pc := enrollTestAgent(t, e, "proxy-c")
	e.pool.Exec(e.ctx, `UPDATE agents SET os='linux', version='99.0.0', last_seen_at=now()`)
	admin.do("POST", fmt.Sprintf("/vmware/%d/proxy", id), url.Values{"proxy_agent_id": {fmt.Sprint(pc)}})
	e.pool.Exec(e.ctx, `UPDATE agents SET hostname='other' WHERE id=$1`, pc)
	if m := approve("vmware.proxy"); !strings.Contains(m, "is called other now") || *get().ProxyAgentID != pb {
		t.Errorf("another name: %s", m)
	}
}

// A new VMware host waits for a second user too, directly and through the
// proxy agent; its password is sealed in the request and goes with it.
func TestVMwareAddNeedsApproval(t *testing.T) {
	e := setup(t)
	model := simulator.ESX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	model.Service.Listen = &url.URL{Host: "127.0.0.1:0", User: url.UserPassword("root", "esx-secret-77")}
	sim := model.Service.NewServer()
	defer sim.Close()
	proxy := enrollTestAgent(t, e, "proxy-a")
	admin, admin2 := fourEyesPair(t, e)
	add := func(name string, more ...string) string {
		form := url.Values{"reauth_password": {"admin-pass-123"}, "name": {name}, "address": {sim.URL.Host}, "username": {"root"}, "password": {"esx-secret-77"}, "proxy_agent_id": {fmt.Sprint(proxy)}}
		for i := 0; i < len(more); i += 2 {
			form.Set(more[i], more[i+1])
		}
		_, loc, body := admin.do("POST", "/vmware", form)
		return unflash(confirmIdentity(t, admin, loc, body))
	}
	row := func() (id int64, status, payload string) {
		if err := e.pool.QueryRow(e.ctx, `SELECT id, status, payload::text FROM approvals WHERE action='vmware.create' ORDER BY id DESC LIMIT 1`).Scan(&id, &status, &payload); err != nil {
			t.Fatal(err)
		}
		return
	}
	hosts := func() []server.VMwareHost {
		hs, err := e.store.ListVMwareHosts(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return hs
	}
	if m := add("bad", "password", "wrong"); !strings.Contains(m, "cannot connect") {
		t.Errorf("a wrong password is found out only at the approval: %s", m)
	}
	if m := add("esx1"); !strings.Contains(m, "Waiting for approval") || len(hosts()) != 0 {
		t.Fatalf("not held: %s", m)
	}
	if m := add("ESX1"); !strings.Contains(m, "already waiting") {
		t.Errorf("the same name again: %s", m)
	}
	id, _, payload := row()
	if strings.Contains(payload, "esx-secret-77") || !strings.Contains(payload, "sealed") {
		t.Errorf("payload not sealed: %s", payload)
	}
	_, _, page := admin2.do("GET", "/approvals", nil)
	if !strings.Contains(page, sim.URL.Host) || !strings.Contains(page, "SHA256:") || !strings.Contains(page, "proxy-a") || strings.Contains(page, "esx-secret-77") || strings.Contains(page, "sealed") {
		t.Error("the approver must see address, certificate and proxy, and no password")
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "msg=Approved") {
		t.Fatalf("approve: %s", unflash(loc))
	}
	if hs := hosts(); len(hs) != 1 || hs[0].Name != "esx1" || hs[0].Password != "esx-secret-77" || hs[0].Inv() == nil || hs[0].RepoDir == "" || *hs[0].ProxyAgentID != proxy {
		t.Fatalf("approved host: %+v", hs)
	}
	if _, status, payload := row(); status != "approved" || strings.Contains(payload, "sealed") {
		t.Errorf("the password stays in the decided request: %s", status)
	}
	if m := add("esx1"); !strings.Contains(m, "already exists") {
		t.Errorf("an existing name: %s", m)
	}
	// Through a proxy agent that cannot read the fingerprints first.
	e.pool.Exec(e.ctx, `UPDATE agents SET version='0.56.0' WHERE id=$1`, proxy)
	_, loc, _ := admin.do("POST", "/vmware", url.Values{"reauth_password": {"admin-pass-123"}, "name": {"esx2"}, "address": {"esx2.example"}, "username": {"root"}, "password": {"x"}, "proxy_agent_id": {fmt.Sprint(proxy)}, "via_proxy": {"on"}})
	if !strings.Contains(unflash(loc), "Waiting for approval") || len(hosts()) != 1 {
		t.Fatalf("through the proxy, not held: %s", unflash(loc))
	}
	// Exchanged in the database: not what the request holds.
	id, _, _ = row()
	e.pool.Exec(e.ctx, `UPDATE approvals SET payload=payload||'{"address":"evil.example"}' WHERE id=$1`, id)
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(unflash(loc), "does not match") || len(hosts()) != 1 {
		t.Errorf("an exchanged address was accepted: %s", unflash(loc))
	}
	admin.do("POST", "/vmware", url.Values{"reauth_password": {"admin-pass-123"}, "name": {"esx2"}, "address": {"esx2.example"}, "username": {"root"}, "password": {"x"}, "proxy_agent_id": {fmt.Sprint(proxy)}, "via_proxy": {"on"}})
	id, _, _ = row()
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "msg=Approved") {
		t.Fatalf("approve through the proxy: %s", unflash(loc))
	}
	if hs := hosts(); len(hs) != 2 || !hs[1].ViaProxy || hs[1].Address != "esx2.example" {
		t.Errorf("host through the proxy: %d", len(hs))
	}
}
