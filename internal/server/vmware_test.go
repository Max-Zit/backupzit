package server_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/simulator"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/max-zit/backupzit/internal/update"
)

// TestVMwareHosts drives the console side of VMware support against the
// vSphere simulator: adding a host, a VM job through its proxy agent, the
// connection handed to the agent, and the restore form and wizard.
func TestVMwareHosts(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	model := simulator.ESX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	sim := model.Service.NewServer()
	defer sim.Close()
	simPass, _ := sim.URL.User.Password()

	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	var proxy server.Agent
	agents, _ := e.store.ListAgents(ctx)
	for _, a := range agents {
		if a.UUID == cfg.AgentUUID {
			proxy = a
		}
	}
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}

	// An unreachable host is refused.
	_, loc, _ := admin.do("POST", "/vmware", url.Values{"reauth_password": {"admin-pass-123"}, "address": {"127.0.0.1:1"}, "username": {"root"}, "password": {"x"}, "proxy_agent_id": {fmt.Sprint(proxy.ID)}})
	if !strings.Contains(loc, "err=") || !strings.HasSuffix(loc, "#vmware") {
		t.Fatalf("unreachable host accepted: %s", loc)
	}
	_, loc, body := admin.do("POST", "/vmware", url.Values{"reauth_password": {"admin-pass-123"}, "name": {"esxi1"}, "address": {sim.URL.Host}, "username": {sim.URL.User.Username()},
		"password": {simPass}, "proxy_agent_id": {fmt.Sprint(proxy.ID)}})
	if p := pendingPrints(body); len(p) == 0 || !strings.HasPrefix(p[0], "SHA256:") {
		t.Errorf("certificate not shown before the password: %v", p)
	}
	loc = confirmIdentity(t, admin, loc, body)
	if !strings.Contains(loc, "msg=") {
		t.Fatalf("add host: %s", loc)
	}
	hosts, err := e.store.ListVMwareHosts(ctx)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("hosts: %v %v", hosts, err)
	}
	h := hosts[0]
	inv := h.Inv()
	if h.Thumbprint == "" || h.Password != simPass || inv == nil || len(inv.Guests) == 0 || !h.SSHOK || h.UsesSSH() || h.ProxyAgentID == nil || *h.ProxyAgentID != proxy.ID {
		t.Fatalf("host: %+v", h)
	}
	var stored string
	e.pool.QueryRow(ctx, `SELECT password FROM vmware_hosts WHERE id=$1`, h.ID).Scan(&stored)
	if stored == simPass {
		t.Error("ESXi password stored in plaintext")
	}
	if _, _, body := admin.do("GET", "/agents", nil); !strings.Contains(body, "esxi1") || !strings.Contains(body, "SSH not needed") || strings.Contains(body, "SSH off") {
		t.Error("agents page lacks the ESXi host on the API")
	}
	// Forcing SSH is checked at once: the simulator has no SSH.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/method", h.ID), url.Values{"method": {"ssh"}}); !strings.Contains(loc, "err=") || !strings.Contains(loc, "SSH") {
		t.Errorf("method ssh: %s", loc)
	}
	if h2, _ := e.store.GetVMwareHost(ctx, h.ID); h2.Method != "ssh" || h2.SSHOK || !h2.UsesSSH() {
		t.Errorf("after choosing SSH: %+v", h2)
	}
	if _, _, body := admin.do("GET", "/agents", nil); !strings.Contains(body, "SSH off") {
		t.Error("agents page does not warn that SSH is off")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/method", h.ID), url.Values{"method": {""}}); !strings.Contains(loc, "msg=") {
		t.Errorf("method automatic: %s", loc)
	}
	if h2, _ := e.store.GetVMwareHost(ctx, h.ID); h2.Method != "" || h2.UsesSSH() {
		t.Errorf("after automatic: %+v", h2)
	}

	// Hot-add is off until chosen, and goes to the proxy with each run.
	if _, _, body := admin.do("GET", "/agents", nil); !strings.Contains(body, fmt.Sprintf(`action="/vmware/%d/hotadd"`, h.ID)) || strings.Contains(body, `name="hot_add" data-autosubmit checked`) {
		t.Error("agents page lacks the hot-add checkbox, or it is on by default")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/hotadd", h.ID), url.Values{"hot_add": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Errorf("hot-add on: %s", loc)
	}
	if h2, _ := e.store.GetVMwareHost(ctx, h.ID); !h2.HotAdd {
		t.Errorf("hot-add not stored: %+v", h2)
	}

	// A VM job on the host runs on the proxy agent.
	g := inv.Guests[0]
	_, loc, _ = admin.do("POST", "/jobs", url.Values{"name": {"esx vms"}, "agent_id": {fmt.Sprintf("vmware:%d", h.ID)}, "target_id": {fmt.Sprint(targetID)},
		"kind": {"vm"}, "vm_mode": {"selected"}, "vms": {fmt.Sprint(g.VMID)}, "keep_last": {"3"}, "sched_kind": {"manual"}})
	m := regexp.MustCompile(`^/jobs/(\d+)`).FindStringSubmatch(loc)
	if m == nil {
		t.Fatalf("create job: %s", loc)
	}
	var jobID int64
	fmt.Sscan(m[1], &jobID)
	j, _ := e.store.GetJob(ctx, jobID)
	if j.AgentID != proxy.ID || j.VMwareHostID == nil || *j.VMwareHostID != h.ID {
		t.Fatalf("job: %+v", j)
	}
	if _, _, body := admin.do("GET", "/jobs/new", nil); !strings.Contains(body, "esxi1 <span class=\"muted small\">ESXi, via") {
		t.Error("jobs page does not show the ESXi host")
	}
	runID, err := e.store.QueueBackup(ctx, jobID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	poll := func() *api.Run {
		b, _ := json.Marshal(api.PollRequest{Hostname: "proxy", OS: "Linux", Arch: "amd64", Version: "1.0.0"})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var pr api.PollResponse
		json.NewDecoder(resp.Body).Decode(&pr)
		return pr.Run
	}
	run := poll()
	if run == nil || run.ID != runID || run.VMware == nil || run.VMware.Password != simPass || run.VMware.Thumbprint != h.Thumbprint ||
		!strings.Contains(run.Repository.URL, "esxi-esxi1_") || len(run.VMs) != 1 || !run.VMware.HotAdd {
		t.Fatalf("run for the proxy: %+v", run)
	}
	details, _ := json.Marshal(map[string]any{"guests": []map[string]any{{"vmid": g.VMID, "type": "vm", "name": g.Name, "platform": "vmware",
		"consistency": "snapshot, guest quiesced by VMware Tools (application-consistent)", "disks": 1, "size": 1 << 30, "stored": 1 << 20}}})
	e.store.FinishRun(ctx, proxy.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: strings.Repeat("cd", 32), Details: details, Stats: json.RawMessage(`{}`)})

	get := func(p string) string {
		_, _, body := admin.do("GET", p, nil)
		return html.UnescapeString(body)
	}
	if p := get(fmt.Sprintf("/runs/%d", runID)); !strings.Contains(p, "VMware virtual machines") || !strings.Contains(p, "Restore a VMware VM") ||
		!strings.Contains(p, `name="vmware_host_id"`) || !strings.Contains(p, "</html>") {
		t.Error("run page lacks the VMware restore form")
	}
	if p := get("/restore?type=vm"); !strings.Contains(p, "VMware ESXi") || !strings.Contains(p, g.Name) {
		t.Error("restore wizard lacks the VMware VM")
	}
	// Restore on the host: in place, and validation.
	_, loc, _ = admin.do("POST", fmt.Sprintf("/runs/%d/restore", runID), url.Values{"kind": {"vm"}, "vmid": {fmt.Sprint(g.VMID)},
		"vmware_host_id": {fmt.Sprint(h.ID)}, "id_mode": {"next"}, "name": {"bad/name"}})
	if !strings.Contains(loc, "err=") {
		t.Error("invalid VM name accepted")
	}
	// The instant recovery NFS datastore of a proxy is neither offered nor
	// accepted as the restore's datastore.
	if _, err := e.pool.Exec(ctx, `UPDATE vmware_hosts SET inventory = jsonb_set(inventory, '{storage}', COALESCE(inventory->'storage','[]'::jsonb) || '["backupzit-proxy"]'::jsonb) WHERE id=$1`, h.ID); err != nil {
		t.Fatal(err)
	}
	if p := get(fmt.Sprintf("/runs/%d", runID)); strings.Contains(p, `value="backupzit-proxy"`) {
		t.Error("the instant recovery datastore is offered")
	}
	_, loc, _ = admin.do("POST", fmt.Sprintf("/runs/%d/restore", runID), url.Values{"kind": {"vm"}, "vmid": {fmt.Sprint(g.VMID)},
		"vmware_host_id": {fmt.Sprint(h.ID)}, "id_mode": {"next"}, "storage": {"backupzit-proxy"}})
	if !strings.Contains(loc, "err=") || !strings.Contains(loc, "not+available") && !strings.Contains(loc, "not%20available") {
		t.Errorf("instant recovery datastore accepted: %s", loc)
	}
	_, loc, _ = admin.do("POST", fmt.Sprintf("/runs/%d/restore", runID), url.Values{"kind": {"vm"}, "vmid": {fmt.Sprint(g.VMID)},
		"vmware_host_id": {fmt.Sprint(h.ID)}, "id_mode": {"original"}, "overwrite": {"on"}, "start": {"on"}})
	m = regexp.MustCompile(`^/runs/(\d+)`).FindStringSubmatch(loc)
	if m == nil {
		t.Fatalf("queue restore: %s", loc)
	}
	run = poll()
	if run == nil || run.Kind != api.KindVMRestore || run.VMware == nil || run.VMRestore == nil || !run.VMRestore.Overwrite || run.VMRestore.NewVMID != 0 {
		t.Fatalf("restore run: %+v", run)
	}

	// Removing the host removes its jobs.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/delete", h.ID), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	if _, err := e.store.GetJob(ctx, jobID); err == nil {
		t.Error("job of the removed host still exists")
	}
}

func TestCertificateSettings(t *testing.T) {
	e := setup(t)
	e.srv.StartWeb(e.ctx, t.TempDir())
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	if _, _, body := admin.do("GET", "/settings/certificate", nil); !strings.Contains(body, "HTTPS certificate for browsers") || !strings.Contains(body, `value="acme"`) {
		t.Fatal("certificate tab missing")
	}
	if _, loc, _ := admin.do("POST", "/settings/certificate", url.Values{"mode": {"upload"}, "hostname": {"backup.example.com"}, "port": {"8444"},
		"cert_pem": {"-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----"}, "key_pem": {"x"}}); !strings.Contains(loc, "err=") {
		t.Errorf("invalid certificate accepted: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/certificate", url.Values{"mode": {"acme"}, "hostname": {"backup.example.com"}, "port": {"8444"},
		"acme_email": {"a@example.com"}, "challenge": {"cloudflare"}}); !strings.Contains(loc, "err=") || !strings.Contains(loc, "Cloudflare") {
		t.Errorf("Let's Encrypt without token accepted: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/certificate", url.Values{"mode": {"self"}, "unconfirmed": {"1"}}); !strings.Contains(unflash(loc), "to confirm") {
		t.Errorf("certificate changed without the password: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/certificate", url.Values{"mode": {"self"}}); !strings.Contains(loc, "msg=") {
		t.Errorf("self mode: %s", loc)
	}
}

func TestConsoleUpdate(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	pub, key, _ := ed25519.GenerateKey(nil)
	saved := update.TrustedKeys
	update.TrustedKeys = []string{base64.StdEncoding.EncodeToString(pub)}
	defer func() { update.TrustedKeys = saved }()

	src := t.TempDir()
	pkg := []byte("new console package")
	sum := sha256.Sum256(pkg)
	m := update.Manifest{Product: "backupzit", Version: "9.9.9", Notes: "Better everything."}
	for _, n := range []string{"backupzit-server_9.9.9_amd64.deb", "backupzit-server-9.9.9-1.x86_64.rpm"} {
		os.WriteFile(filepath.Join(src, n), pkg, 0o644)
		format := "deb"
		if strings.HasSuffix(n, ".rpm") {
			format = "rpm"
		}
		m.Files = append(m.Files, update.File{Name: n, Kind: "server", Format: format, Arch: "amd64", Size: int64(len(pkg)), SHA256: hex.EncodeToString(sum[:])})
	}
	raw, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(src, "manifest.json"), raw, 0o644)
	os.WriteFile(filepath.Join(src, "manifest.json.sig"), []byte(update.Sign(raw, key)), 0o644)

	data := t.TempDir()
	e.srv.Version = "0.27.0"
	e.srv.StartUpdates(ctx, data)
	e.srv.EnableUpdateHelper()
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/updates", url.Values{"source": {src}, "notify": {"on"}, "auto_agents": {"on"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save source: %s", loc)
	}
	if _, _, body := admin.do("GET", "/settings/updates", nil); !strings.Contains(body, "BackupZit 9.9.9 is available") || !strings.Contains(body, "Better everything.") {
		t.Fatal("new version not shown")
	}
	// The source offers another version by now (the testing channel keeps
	// only the newest candidate): the install asks it again and shows the
	// new version instead of failing to download the old one.
	m2 := m
	m2.Version = "9.9.10"
	raw2, _ := json.Marshal(m2)
	os.WriteFile(filepath.Join(src, "manifest.json"), raw2, 0o644)
	os.WriteFile(filepath.Join(src, "manifest.json.sig"), []byte(update.Sign(raw2, key)), 0o644)
	if _, loc, _ := admin.do("POST", "/settings/updates/install", url.Values{"version": {"9.9.9"}}); !strings.Contains(loc, "msg=") || !strings.Contains(loc, "9.9.10+instead+of+9.9.9") {
		t.Fatalf("install after the source changed: %s", loc)
	}
	if _, err := os.Stat(filepath.Join(data, "update", "request.json")); err == nil {
		t.Fatal("a version whose notes were not shown was staged")
	}
	os.WriteFile(filepath.Join(src, "manifest.json"), raw, 0o644)
	os.WriteFile(filepath.Join(src, "manifest.json.sig"), []byte(update.Sign(raw, key)), 0o644)
	if _, loc, _ := admin.do("POST", "/settings/updates/install", url.Values{"version": {"9.9.9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("install: %s", loc)
	}
	var req update.Request
	if err := update.ReadJSON(filepath.Join(data, "update", "request.json"), &req); err != nil || !strings.Contains(req.File, "9.9.9") || req.User != "admin" {
		t.Fatalf("request for the helper: %+v %v", req, err)
	}
	if _, err := update.Verify(req.Manifest, req.Signature, nil); err != nil {
		t.Errorf("request manifest: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "update", req.File)); string(b) != string(pkg) {
		t.Error("package not staged")
	}
	if _, loc, _ := admin.do("POST", "/settings/updates/install", url.Values{}); !strings.Contains(loc, "already+being+installed") {
		t.Errorf("second install: %s", loc)
	}
	// A tampered source is refused.
	os.WriteFile(filepath.Join(src, "manifest.json"), append(raw, ' '), 0o644)
	if _, loc, _ := admin.do("POST", "/settings/updates/check", url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("tampered manifest accepted: %s", loc)
	}
	// The helper's result is recorded once after the restart.
	os.Remove(filepath.Join(data, "update", "request.json"))
	update.WriteJSON(filepath.Join(data, "update", "result.json"), update.Result{From: "0.27.0", Version: "9.9.9", Status: "rolled-back", Message: "did not start", Finished: time.Now().UTC()}, 0o644)
	e.srv.StartUpdates(ctx, data)
	e.srv.EnableUpdateHelper()
	if _, _, body := admin.do("GET", "/audit", nil); !strings.Contains(body, "update.result") {
		t.Error("update result not in the audit log")
	}
	if _, _, body := admin.do("GET", "/settings/updates", nil); !strings.Contains(body, "rolled-back") {
		t.Error("last update not shown")
	}
	// Operating system: status shown, tasks handed to the helper.
	update.WriteJSON(filepath.Join(data, "update", "os-status.json"), update.OSStatus{OS: "Debian GNU/Linux 12", Pending: 3, Security: 2, RebootRequired: true, Checked: time.Now()}, 0o644)
	if _, _, body := admin.do("GET", "/settings/updates", nil); !strings.Contains(body, "2 security") || !strings.Contains(body, "Switch on automatic security updates") || !strings.Contains(body, "required") {
		t.Error("OS status not shown")
	}
	if _, loc, _ := admin.do("POST", "/settings/os", url.Values{"action": {"auto-on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("auto-on: %s", loc)
	}
	var osReq update.Request
	if update.ReadJSON(filepath.Join(data, "update", "request.json"), &osReq); osReq.Action != update.ActionOSAuto || !osReq.Enable {
		t.Errorf("OS request %+v", osReq)
	}
	if _, loc, _ := admin.do("POST", "/settings/os", url.Values{"action": {"reboot"}}); !strings.Contains(loc, "another+update+task") {
		t.Errorf("second task: %s", loc)
	}
}

func TestConsoleBackupRestore(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("company-backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/company-backups?tls=false",
		S3AccessKey: "k", S3SecretKey: "s", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	// Written with checks: under heavy load Windows can refuse a write
	// ("insufficient system resources"), which made the test report a file
	// missing from the backup instead of the real cause.
	mustWriteFile(t, filepath.Join(data, server.SecretKeyFile), "secret key bytes", 0o600)
	mustWriteFile(t, filepath.Join(data, "cert.pem"), "pinned certificate", 0o644)
	mustWriteFile(t, filepath.Join(data, "key.pem"), "certificate key", 0o600)
	e.srv.StartConsoleBackup(ctx, data)
	// A console backup repository from before 0.69, encrypted with the
	// storage's recovery key: the next console backup gives it its own key.
	tgt0, _ := e.store.GetTarget(ctx, targetID)
	oldBe, _ := backend.Open(ctx, "s3://"+s3.Host+"/company-backups/backupzit-console?tls=false", backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	var oldID string
	if old, err := repo.Init(ctx, oldBe, repo.Password(tgt0.RecoveryKey)); err != nil {
		t.Fatal(err)
	} else {
		oldID = old.Config().ID
		old.Close()
	}
	if _, err := e.store.CreateUser(ctx, server.User{Username: "ana", DisplayName: "Ana", Role: "operator"}, "ana-password-1"); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/console", url.Values{"enabled": {"on"}, "target_id": {fmt.Sprint(targetID)}, "hour": {"3"}, "keep": {"2"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("settings: %s", loc)
	}
	// Pending when the backup is made (L5): an uninstall, a restore under
	// way and a request.
	var agentID int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir) VALUES('u1','x','pc1','pc1') RETURNING id`).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO runs(agent_id, kind, trigger, repo_url) VALUES($1,'agent-uninstall','manual','')`,
		`INSERT INTO runs(agent_id, kind, trigger, repo_url, status, started_at) VALUES($1,'restore','manual','','running',now())`,
		`INSERT INTO agent_removals(agent_id, run_id, backups) SELECT $1, max(id), 'all' FROM runs`,
		`INSERT INTO approvals(action, object_id, requested_by) VALUES('agent.delete',$1,'ana')`,
	} {
		if _, err := e.pool.Exec(ctx, q, agentID); err != nil {
			t.Fatal(err)
		}
	}
	// A FullZit connection: its table and the one of the tokens refer to each
	// other, which once stopped every console backup.
	if _, err := e.pool.Exec(ctx, `WITH t AS (INSERT INTO api_tokens(user_id, name, token_hash, role) SELECT id, 'FullZit x', '\x01', 'viewer' FROM users WHERE username='ana' RETURNING id),
		c AS (INSERT INTO fullzit_connections(origin, read_token_id, last_code_id) SELECT 'https://fullzit.example.com', id, 1 FROM t RETURNING id)
		INSERT INTO api_tokens(user_id, name, token_hash, role, scope, connection_id) SELECT u.id, 'FullZit x', '\x02', 'operator', 'actions', c.id FROM users u, c WHERE u.username='ana'`); err != nil {
		t.Fatal(err)
	}
	// A token of a script and a code for new agents (0.86): the first is
	// named after the restore, the code and the sessions end.
	if _, err := e.pool.Exec(ctx, `INSERT INTO api_tokens(user_id, name, token_hash, role) SELECT id, 'monitoring', '\x03', 'viewer' FROM users WHERE username='ana'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.store.CreateEnrollmentToken(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateReportSchedule(ctx, server.ReportSchedule{Name: "Customer", Frequency: "weekly", Tag: "Kunde A"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ { // three backups, two are kept
		if _, loc, _ := admin.do("POST", "/settings/console/run", url.Values{}); !strings.Contains(loc, "msg=") {
			t.Fatalf("backup: %s", loc)
		}
	}
	if _, _, body := admin.do("GET", "/settings/console", nil); !strings.Contains(body, "badge success") || !strings.Contains(body, "backupzit-console") {
		t.Error("console backup page")
	}
	var cfg server.ConsoleBackupSettings
	e.store.GetSetting(ctx, "console_backup", &cfg)
	tgt, _ := e.store.GetTarget(ctx, targetID)
	be, err := backend.Open(ctx, cfg.LastRepo, backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	// A1: the storage's recovery key (which agents receive) no longer opens
	// the console backup; its own key, shown after confirming, does.
	if _, err := repo.Open(ctx, be, repo.Password(tgt.RecoveryKey)); !errors.Is(err, repo.ErrWrongPassword) {
		t.Errorf("the recovery key still opens the console backup: %v", err)
	}
	if _, _, page := admin.do("POST", "/settings/console/key", url.Values{}); strings.Contains(page, `class="mono key"`) {
		t.Error("the console backup key is shown without confirmation")
	}
	_, _, page := admin.do("POST", "/settings/console/key", url.Values{"reauth_password": {"admin-pass-123"}})
	m := regexp.MustCompile(`<dd class="mono key">([^<]+)</dd>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("console backup key not shown")
	}
	r, err := repo.Open(ctx, be, repo.Password(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// 0.70 review R3: a new repository (new master key), not the old one
	// with a new key file.
	if r.Config().ID == oldID {
		t.Error("the console backup still uses the repository the recovery key opened")
	}
	if sns, _ := r.ListSnapshots(ctx); len(sns) != 2 {
		t.Errorf("%d console backups kept, want 2", len(sns))
	}

	// Disaster: users gone, a new data directory without keys.
	e.pool.Exec(ctx, `DELETE FROM sessions`)
	e.pool.Exec(ctx, `DELETE FROM users WHERE username='ana'`)
	fresh := t.TempDir()
	var said strings.Builder
	if _, err := server.RestoreConsole(ctx, e.pool.Config().ConnString(), fresh, r, "latest", func(f string, a ...any) { fmt.Fprintf(&said, f+"\n", a...) }); err != nil {
		t.Fatal(err)
	}
	var n int
	e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions) + (SELECT count(*) FROM enrollment_tokens) + (SELECT count(*) FROM fullzit_connect_codes)`).Scan(&n)
	if n != 0 {
		t.Errorf("%d sessions and codes of the backup work again", n)
	}
	if s := said.String(); !strings.Contains(s, "API token 'monitoring' of ana") || !strings.Contains(s, "FullZit connection 'https://fullzit.example.com'") {
		t.Errorf("the restore does not name the access that works again:\n%s", s)
	}
	e.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE username IN ('admin','ana')`).Scan(&n)
	if n != 2 {
		t.Errorf("%d users after restore, want 2", n)
	}
	var states string
	e.pool.QueryRow(ctx, `SELECT string_agg(kind||' '||status||' '||stale_failed||' '||(message LIKE 'The console was restored%'), ', ' ORDER BY id) FROM runs`).Scan(&states)
	if states != "agent-uninstall cancelled false true, restore failed true true" {
		t.Errorf("pending runs after the restore: %s", states)
	}
	if r, err := e.store.ClaimRun(ctx, agentID); err != nil || r != nil {
		t.Errorf("the old uninstall is handed out again: %+v %v", r, err)
	}
	e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM approvals WHERE status='pending') + (SELECT count(*) FROM agent_removals)`).Scan(&n)
	if n != 0 {
		t.Errorf("%d requests and removals still pending after the restore", n)
	}
	var tn string
	e.pool.QueryRow(ctx, `SELECT name FROM storage_targets WHERE id=$1`, targetID).Scan(&tn)
	if tn != "s3" {
		t.Error("storage target not restored")
	}
	if list, _ := e.store.ListReportSchedules(ctx); len(list) != 1 || list[0].Tag != "Kunde A" {
		t.Errorf("scheduled report after the restore: %+v", list)
	}
	for name, want := range map[string]string{server.SecretKeyFile: "secret key bytes", "cert.pem": "pinned certificate", "key.pem": "certificate key"} {
		if b, _ := os.ReadFile(filepath.Join(fresh, name)); string(b) != want {
			t.Errorf("%s not restored: %q", name, b)
		}
	}
	// New rows get new IDs (sequences continue after the restored ones).
	if _, err := e.store.CreateUser(ctx, server.User{Username: "marko", DisplayName: "Marko", Role: "viewer"}, "marko-password-1"); err != nil {
		t.Errorf("insert after restore: %v", err)
	}
	if _, loc, _ := newClientLogin(t, e, "ana", "ana-password-1"); loc != "/" {
		t.Errorf("restored user cannot sign in: %s", loc)
	}
}

// mustWriteFile writes a test file, retrying briefly when the system is
// short of resources, and stops the test if it still cannot.
func mustWriteFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	var err error
	for i := 0; i < 5; i++ {
		if err = os.WriteFile(path, []byte(content), mode); err == nil {
			if b, rerr := os.ReadFile(path); rerr == nil && string(b) == content {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("write %s: %v", path, err)
}

func newClientLogin(t *testing.T, e *env, user, pw string) (*client, string, string) {
	c := newClient(t, e)
	code, loc, body := c.do("POST", "/login", url.Values{"username": {user}, "password": {pw}})
	_ = code
	return c, loc, body
}

func TestInstantRecovery(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	var a server.Agent
	for _, x := range agents {
		if x.UUID == cfg.AgentUUID {
			a = x
		}
	}
	inv := `{"node":"pve","guests":[{"vmid":100,"name":"web","type":"qemu","node":"pve","status":"running"},{"vmid":200,"name":"db","type":"lxc","node":"pve","status":"running"}],"storage":["local-lvm","backupzit-instant"]}`
	e.store.TouchAgent(ctx, a.ID, api.PollRequest{Hypervisor: json.RawMessage(inv)}, "")
	poll := func() *api.Run {
		b, _ := json.Marshal(api.PollRequest{Hostname: "pve", Version: "test", Hypervisor: json.RawMessage(inv)})
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var pr api.PollResponse
		json.NewDecoder(resp.Body).Decode(&pr)
		return pr.Run
	}
	jobID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobVM, AgentID: a.ID, TargetID: targetID, Name: "vms", Paths: []string{"100", "200"},
		Retention: repo.RetentionPolicy{KeepLast: 1}})
	if err != nil {
		t.Fatal(err)
	}
	backupRun, _ := e.store.QueueBackup(ctx, jobID, "manual")
	if r := poll(); r == nil || r.ID != backupRun || len(r.KeepSnapshots) != 0 {
		t.Fatalf("backup run: %+v", r)
	}
	snap := strings.Repeat("ab", 32)
	e.store.FinishRun(ctx, a.ID, backupRun, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap,
		Details: json.RawMessage(`{"guests":[{"vmid":100,"type":"qemu","name":"web","disks":1},{"vmid":200,"type":"lxc","name":"db","disks":1}]}`)})

	if _, err := e.store.QueueVMInstant(ctx, backupRun, a.ID, api.VMRestore{VMID: 200, NewVMID: -1}); err == nil {
		t.Error("instant recovery of a container accepted")
	}
	if _, err := e.store.QueueVMInstant(ctx, backupRun, a.ID, api.VMRestore{VMID: 100, NewVMID: 200}); err == nil {
		t.Error("instant recovery onto an existing guest ID accepted")
	}
	// 0.75 cross-review: an agent running a recovery system is refused
	// here too, like for the VM restore.
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET recovery=true WHERE id=$1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.QueueVMInstant(ctx, backupRun, a.ID, api.VMRestore{VMID: 100, NewVMID: -1, Name: "web-instant"}); err == nil || !strings.Contains(err.Error(), "recovery system") {
		t.Errorf("instant recovery on a recovery agent: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET recovery=false WHERE id=$1`, a.ID); err != nil {
		t.Fatal(err)
	}
	ir, err := e.store.QueueVMInstant(ctx, backupRun, a.ID, api.VMRestore{VMID: 100, NewVMID: -1, Name: "web-instant", KeepHostKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	r := poll()
	if r == nil || r.ID != ir || r.Kind != api.KindVMInstant || r.SnapshotID != snap || r.VMRestore == nil || r.VMRestore.VMID != 100 || !r.VMRestore.KeepHostKeys || r.Repository.URL == "" {
		t.Fatalf("instant run: %+v", r)
	}
	if _, err := e.store.QueueInstantEnd(ctx, ir, false, ""); err == nil {
		t.Error("discard queued before the VM started")
	}
	e.store.FinishRun(ctx, a.ID, ir, api.RunResult{Status: api.StatusSuccess, Message: "VM 101 runs from the backup",
		Details: json.RawMessage(`{"instant_vmid":101,"node":"pve","name":"web-instant","state":"running","disks":["scsi0 → backupzit-instant:101/vm-101-disk-0.qcow2"]}`)})
	if vms, err := e.store.RunningInstantVMs(ctx); err != nil || len(vms) != 1 || vms[0].VMID != 101 || vms[0].RunID != ir {
		t.Fatalf("running instant VMs: %+v %v", vms, err)
	}

	// While VM 101 runs from the backup, retention keeps it.
	b2, _ := e.store.QueueBackup(ctx, jobID, "manual")
	if r := poll(); r == nil || r.ID != b2 || r.Retention == nil || strings.Join(r.KeepSnapshots, ",") != snap {
		t.Fatalf("backup run during instant recovery: %+v", r)
	}
	e.store.FinishRun(ctx, a.ID, b2, api.RunResult{Status: api.StatusSuccess, SnapshotID: strings.Repeat("cd", 32)})

	jar, _ := cookiejar.New(nil)
	hc := e.ts.Client()
	hc.Jar = jar
	post := func(p string, form url.Values) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+p, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.ts.URL)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	get := func(p string) string {
		resp, err := hc.Get(e.ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return html.UnescapeString(string(b))
	}
	post("/login", url.Values{"username": {"admin"}, "password": {"admin-pass-123"}})
	if p := get("/"); !strings.Contains(p, "1 VM still runs from a backup") || !strings.Contains(p, "VM 101 (web-instant)") {
		t.Error("dashboard does not show the instant VM")
	}
	if p := get(fmt.Sprintf("/runs/%d", backupRun)); !strings.Contains(p, "Instantly, running from the backup") {
		t.Error("restore form lacks instant recovery")
	}
	p := get(fmt.Sprintf("/runs/%d", ir))
	if !strings.Contains(p, "VM 101 runs from the backup") || !strings.Contains(p, "<option>local-lvm</option>") || strings.Contains(p, "<option>backupzit-instant</option>") {
		t.Error("instant run page lacks finish/discard or offers the overlay storage")
	}
	post(fmt.Sprintf("/runs/%d/instant", ir), url.Values{"action": {"finish"}, "storage": {"backupzit-instant"}})
	post(fmt.Sprintf("/runs/%d/instant", ir), url.Values{"action": {"finish"}, "storage": {"local-lvm"}})
	if _, err := e.store.QueueInstantEnd(ctx, ir, false, ""); err == nil {
		t.Error("discard queued while finish is pending")
	}
	r = poll()
	if r == nil || r.Kind != api.KindVMInstantFinish || r.VMRestore == nil || r.VMRestore.InstantVMID != 101 || r.VMRestore.Storage != "local-lvm" || r.VMRestore.InstantRun != ir {
		t.Fatalf("finish run: %+v", r)
	}
	e.store.FinishRun(ctx, a.ID, r.ID, api.RunResult{Status: api.StatusSuccess})
	if vms, _ := e.store.RunningInstantVMs(ctx); len(vms) != 0 {
		t.Errorf("VM still listed as running from the backup: %+v", vms)
	}
	if p := get(fmt.Sprintf("/runs/%d", ir)); !strings.Contains(p, "101 on node pve — finished") {
		t.Error("instant run page does not show the finished state")
	}
	if _, err := e.store.QueueInstantEnd(ctx, ir, false, ""); err == nil {
		t.Error("discard of a finished VM accepted")
	}
	b3, _ := e.store.QueueBackup(ctx, jobID, "manual")
	if r := poll(); r == nil || r.ID != b3 || len(r.KeepSnapshots) != 0 {
		t.Fatalf("backup after finish still keeps snapshots: %+v", r)
	}
	e.store.FinishRun(ctx, a.ID, b3, api.RunResult{Status: api.StatusFailed})

	// Copies of VM backups are restored like the originals.
	offsite, err := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	copyJob, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, SourceJobID: &jobID, TargetID: offsite, Name: "vms offsite"})
	if err != nil {
		t.Fatal(err)
	}
	cr, err := e.store.QueueBackup(ctx, copyJob, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if r := poll(); r == nil || r.ID != cr || r.Kind != api.KindCopy {
		t.Fatalf("copy run: %+v", r)
	}
	copySnap := strings.Repeat("ef", 32)
	if err := e.store.FinishRun(ctx, a.ID, cr, api.RunResult{Status: api.StatusSuccess, SnapshotID: copySnap,
		Details: json.RawMessage(`{"guests":[{"vmid":100,"type":"qemu","name":"web","disks":1,"platform":"proxmox"}]}`)}); err != nil {
		t.Fatal(err)
	}
	if p := get(fmt.Sprintf("/runs/%d", cr)); !strings.Contains(p, "Restore a VM or container") || !strings.Contains(p, "Browse files") {
		t.Error("copy run page lacks the VM restore")
	}
	if p := get("/restore?type=vm&src=vm%3aproxmox%3a100"); !strings.Contains(p, fmt.Sprintf("run=%d", cr)) || !strings.Contains(p, "copy") {
		t.Error("restore wizard does not offer the copy of the VM backup")
	}
	rr, err := e.store.QueueVMRestore(ctx, cr, a.ID, api.VMRestore{VMID: 100, NewVMID: -1})
	if err != nil {
		t.Fatal(err)
	}
	if r := poll(); r == nil || r.ID != rr || r.Kind != api.KindVMRestore || r.SnapshotID != copySnap || r.Repository.URL == "" {
		t.Fatalf("restore from copy: %+v", r)
	}
	e.store.FinishRun(ctx, a.ID, rr, api.RunResult{Status: api.StatusSuccess})

	// Restore tests with boot test.
	if resp := post("/settings/tests", url.Values{"enabled": {"on"}, "every": {"weekly"}, "files": {"10"}, "max_mb": {"100"}, "blocks": {"100"},
		"boot_vms": {"on"}, "boot_minutes": {"0"}}); !strings.Contains(resp.Header.Get("Location"), "err=") && resp.Request.URL.Query().Get("err") == "" {
		t.Error("boot test of 0 minutes accepted")
	}
	post("/settings/tests", url.Values{"enabled": {"on"}, "every": {"weekly"}, "files": {"10"}, "max_mb": {"100"}, "blocks": {"100"},
		"boot_vms": {"on"}, "boot_minutes": {"3"}})
	vr, err := e.store.QueueRestoreTest(ctx, jobID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if r := poll(); r == nil || r.ID != vr || r.Kind != api.KindVerify || r.VerifyBootSeconds != 180 {
		t.Fatalf("restore test run: %+v", r)
	}
	e.store.FinishRun(ctx, a.ID, vr, api.RunResult{Status: api.StatusFailed, Message: "BOOT TEST FAILED",
		Details: json.RawMessage(`{"boot":[{"vmid":100,"name":"web","booted":true,"seconds":42},{"vmid":101,"name":"db","error":"the VM stopped by itself"}]}`)})
	if p := get(fmt.Sprintf("/runs/%d", vr)); !strings.Contains(p, "Boot test") || !strings.Contains(p, "QEMU guest agent answered") || !strings.Contains(p, "the VM stopped by itself") {
		t.Error("restore test page lacks the boot results")
	}
	if p := get("/settings/tests"); !strings.Contains(p, `name="boot_vms" checked`) || !strings.Contains(p, `value="3"`) {
		t.Error("boot test settings not shown")
	}
}

// TestVCenterConnection adds a (simulated) vCenter Server: it is recognised,
// listed with its ESXi hosts and has no SSH/API choice.
func TestVCenterConnection(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	model := simulator.VPX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	sim := model.Service.NewServer()
	defer sim.Close()
	pw, _ := sim.URL.User.Password()
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, loc, body := admin.do("POST", "/vmware", url.Values{"reauth_password": {"admin-pass-123"}, "name": {"vc1"}, "address": {sim.URL.Host}, "username": {sim.URL.User.Username()},
		"password": {pw}, "proxy_agent_id": {fmt.Sprint(agents[0].ID)}})
	loc = confirmIdentity(t, admin, loc, body)
	if !strings.Contains(loc, "msg=vCenter+Server+vc1+added") {
		t.Fatalf("add vCenter: %s", loc)
	}
	probed := false
	entries, _ := e.store.ListAudit(ctx, 20)
	for _, a := range entries {
		probed = probed || (a.Action == "vmware.probe" && strings.HasPrefix(a.Detail, sim.URL.Host+": certificate SHA256:") && !strings.Contains(a.Detail, pw))
	}
	if !probed {
		t.Errorf("the fingerprint probe is not in the audit log: %+v", entries)
	}
	hosts, _ := e.store.ListVMwareHosts(ctx)
	if len(hosts) != 1 || !hosts[0].IsVCenter() || hosts[0].UsesSSH() || len(hosts[0].Inv().Hosts) == 0 {
		t.Fatalf("vCenter: %+v", hosts)
	}
	_, _, body = admin.do("GET", "/agents", nil)
	if !strings.Contains(body, "vCenter Server (vSphere API)") || strings.Contains(body, fmt.Sprintf(`action="/vmware/%d/method"`, hosts[0].ID)) {
		t.Error("agents page: vCenter mode or a method choice")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/method", hosts[0].ID), url.Values{"method": {"ssh"}}); !strings.Contains(loc, "err=") {
		t.Errorf("SSH accepted for vCenter: %s", loc)
	}
	// Jobs naming a VM by its number from before vCenter (BIOS UUID) are
	// renumbered when the host is refreshed.
	g := hosts[0].Inv().Guests[0]
	if g.FormerVMID == 0 {
		t.Fatalf("guest %+v without a former number", g)
	}
	hid := hosts[0].ID
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	jid, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobVM, AgentID: agents[0].ID, TargetID: targetID, Name: "old ids",
		Paths: []string{fmt.Sprint(g.FormerVMID)}, Enabled: true, VMwareHostID: &hid})
	if err != nil {
		t.Fatal(err)
	}
	admin.do("POST", fmt.Sprintf("/vmware/%d/refresh", hid), nil)
	if j, _ := e.store.GetJob(ctx, jid); len(j.Paths) != 1 || j.Paths[0] != fmt.Sprint(g.VMID) {
		t.Errorf("job VMs %v, want %d", j.Paths, g.VMID)
	}

	// A changed certificate is refused; the admin accepts the one shown.
	id, real := hosts[0].ID, hosts[0].Thumbprint
	e.store.UpdateVMwareThumbprint(ctx, id, "SHA256:"+strings.Repeat("A", 43))
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/refresh", id), nil); !strings.Contains(loc, "err=") {
		t.Fatalf("changed certificate accepted: %s", loc)
	}
	if h, _ := e.store.GetVMwareHost(ctx, id); h.NewCertificate() != real {
		t.Fatalf("new certificate %q, want %q (%s)", h.NewCertificate(), real, h.LastError)
	}
	if _, _, body := admin.do("GET", "/agents", nil); !strings.Contains(body, fmt.Sprintf(`action="/vmware/%d/certificate"`, id)) {
		t.Error("agents page offers no way to accept the new certificate")
	}
	// U2: the next connection sends the password to whoever presents the
	// accepted certificate, so a backup operator can neither see nor use it.
	if _, err := e.store.CreateUser(ctx, server.User{Username: "op1", DisplayName: "Operator", Role: "operator"}, "operator-pass-123"); err != nil {
		t.Fatal(err)
	}
	op := newClient(t, e)
	if !op.login("op1", "operator-pass-123") {
		t.Fatal("operator login")
	}
	if _, _, body := op.do("GET", "/agents", nil); strings.Contains(body, fmt.Sprintf(`action="/vmware/%d/certificate"`, id)) {
		t.Error("an operator is offered to accept the new certificate")
	}
	if code, _, _ := op.do("POST", fmt.Sprintf("/vmware/%d/certificate", id), url.Values{"thumbprint": {real}}); code != http.StatusForbidden {
		t.Errorf("operator accepted a certificate: %d, want 403", code)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/certificate", id), url.Values{"thumbprint": {"SHA256:" + strings.Repeat("B", 43)}}); !strings.Contains(loc, "err=") {
		t.Errorf("other fingerprint accepted: %s", loc)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/vmware/%d/certificate", id), url.Values{"thumbprint": {real}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("accept certificate: %s", loc)
	}
	if h, _ := e.store.GetVMwareHost(ctx, id); h.Thumbprint != real || h.LastError != "" || h.NewCertificate() != "" {
		t.Errorf("after accepting: %q %q", h.Thumbprint, h.LastError)
	}
}
