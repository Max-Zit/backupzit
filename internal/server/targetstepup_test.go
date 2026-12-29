package server_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// A stolen session alone must not add storage (and copy the backups there)
// or remove a storage target with its recovery key (K1, K3).
func TestTargetAddAndRemoveNeedConfirmation(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	count := func() int {
		ts, err := e.store.ListTargets(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(ts)
	}
	form := url.Values{"name": {"nas"}, "kind": {"local"}, "url": {t.TempDir()}, "encrypted": {"on"}, "unconfirmed": {"1"}}
	if _, loc, _ := admin.do("POST", "/targets", form); !strings.Contains(unflash(loc), "to confirm") || count() != 0 {
		t.Fatalf("added without a confirmation: %s", unflash(loc))
	}
	form.Set("reauth_password", "wrong-password-1")
	if _, loc, _ := admin.do("POST", "/targets", form); !strings.Contains(unflash(loc), "password is wrong") || count() != 0 {
		t.Fatalf("added with a wrong password: %s", unflash(loc))
	}
	form.Set("reauth_password", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/targets", form); !strings.Contains(loc, "msg=") || count() != 1 {
		t.Fatalf("add: %s", unflash(loc))
	}
	ts, _ := e.store.ListTargets(e.ctx)
	del := fmt.Sprintf("/targets/%d/delete", ts[0].ID)
	if code, _, body := admin.do("POST", del, url.Values{"unconfirmed": {"1"}}); code != 200 || !strings.Contains(body, `name="reauth_password"`) || !strings.Contains(body, "recovery sheet") || count() != 1 {
		t.Fatalf("removing does not ask: %d", code)
	}
	if _, loc, _ := admin.do("POST", del, url.Values{"unconfirmed": {"1"}, "confirm": {"1"}}); !strings.Contains(loc, "err=") || count() != 1 {
		t.Fatalf("removed without the password: %s", loc)
	}
	if _, loc, _ := admin.do("POST", del, url.Values{"confirm": {"1"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") || count() != 0 {
		t.Fatalf("remove: %s", unflash(loc))
	}
}

// With four-eyes approval a new storage target waits for a second user,
// who sees where it is and whether it is encrypted, never its secrets.
func TestTargetAddNeedsApproval(t *testing.T) {
	e := setup(t)
	const pw, secret = "correct-horse-9", "s3-secret-value-77"
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	admin2 := newClient(t, e)
	if !admin2.login("admin2", pw) {
		t.Fatal("login admin2")
	}
	add := func(name string) string {
		_, loc, _ := admin.do("POST", "/targets", url.Values{"reauth_password": {"admin-pass-123"}, "name": {name}, "kind": {"s3"}, "s3_endpoint": {"127.0.0.1:1"},
			"s3_bucket": {"b"}, "s3_access_key": {"AK77"}, "s3_secret_key": {secret}, "recovery_key": {server.NewRecoveryKey()}, "encrypted": {"on"}})
		return unflash(loc)
	}
	row := func() (id int64, status, payload string) {
		if err := e.pool.QueryRow(e.ctx, `SELECT id, status, payload::text FROM approvals WHERE action='storage.create' ORDER BY id DESC LIMIT 1`).Scan(&id, &status, &payload); err != nil {
			t.Fatal(err)
		}
		return
	}
	if m := add("cloud"); !strings.Contains(m, "Waiting for approval") {
		t.Fatalf("not held: %s", m)
	}
	if ts, _ := e.store.ListTargets(e.ctx); len(ts) != 0 {
		t.Fatal("added before the approval")
	}
	if m := add("Cloud"); !strings.Contains(m, "already waiting") {
		t.Errorf("the same name again: %s", m)
	}
	id, _, payload := row()
	if strings.Contains(payload, secret) || strings.Contains(payload, "AK77") || !strings.Contains(payload, "sealed") {
		t.Errorf("payload not sealed: %s", payload)
	}
	_, _, page := admin2.do("GET", "/approvals", nil)
	if !strings.Contains(page, "s3://127.0.0.1:1/b") || !strings.Contains(page, "Add storage target") || strings.Contains(page, secret) || strings.Contains(page, "AK77") || strings.Contains(page, "sealed") {
		t.Error("the approver must see the location and no secret")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "err=") {
		t.Error("the requester approved it")
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=Approved") {
		t.Fatalf("approve: %s", unflash(loc))
	}
	ts, _ := e.store.ListTargets(e.ctx)
	if len(ts) != 1 || ts[0].Name != "cloud" || ts[0].S3SecretKey != secret || !ts[0].Encrypted || ts[0].RecoveryKey == "" {
		t.Fatalf("approved target: %+v", len(ts))
	}
	if _, status, payload := row(); status != "approved" || strings.Contains(payload, "sealed") {
		t.Errorf("the secrets stay in the decided request: %s", status)
	}
	if m := add("cloud"); !strings.Contains(m, "already exists") {
		t.Errorf("an existing name: %s", m)
	}
	var logged int
	e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action='storage.create' AND detail LIKE '%s3://127.0.0.1:1/b%'`).Scan(&logged)
	if logged != 1 {
		t.Errorf("%d entries of the audit log name the location", logged)
	}
	// Rejected: nothing added, the secrets go too.
	add("other")
	id, _, _ = row()
	admin2.do("POST", fmt.Sprintf("/approvals/%d/reject", id), url.Values{})
	if _, status, payload := row(); status != "rejected" || strings.Contains(payload, "sealed") {
		t.Errorf("rejected request keeps the secrets: %s", status)
	}
	if ts, _ := e.store.ListTargets(e.ctx); len(ts) != 1 {
		t.Error("a rejected target was added")
	}
	// The requester is disabled: cancelled, without the secrets.
	add("third")
	var uid int64
	e.pool.QueryRow(e.ctx, `SELECT id FROM users WHERE username='admin'`).Scan(&uid)
	if err := server.CancelRequestsOfForTest(e.store, e.ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, status, payload := row(); status != "cancelled" || strings.Contains(payload, "sealed") {
		t.Errorf("cancelled with its requester, secrets kept: %s", status)
	}
}

// Files of a whole machine restored into a folder could be downloaded from
// that folder's next backup: restoring them asks like downloading (K2). A
// copy of unknown content counts as a whole machine (K5).
func TestSystemFileRestoreNeedsConfirmation(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "srv1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	run := func(kind, details string) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
			VALUES ($1, $2, 'manual', 'success', $3, $4, 'abcd', NULLIF($5,'')::jsonb, now(), now()) RETURNING id`, agents[0].ID, kind, filepath.Join(t.TempDir(), "srv1"), tid, details).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sys, files, img, cp := run("system-backup", ""), run("backup", ""), run("image-backup", ""), run("copy", "")
	vm := run("vm-backup", `{"guests":[{"vmid":100,"type":"qemu","name":"web"}]}`)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	base := func(kv ...string) url.Values {
		v := url.Values{"agent_id": {fmt.Sprint(agents[0].ID)}, "target": {"/srv/out"}, "mode": {"folder"}}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}
	for _, c := range []struct {
		name, path string
		form       url.Values
		asks       bool
	}{
		{"system, ticked", fmt.Sprintf("/runs/%d/files-pick-restore", sys), base("path", "etc", "sel", "etc/shadow"), true},
		{"system, by path", fmt.Sprintf("/runs/%d/restore", sys), base("includes", "/etc/shadow"), true},
		{"copy of unknown content", fmt.Sprintf("/runs/%d/files-pick-restore", cp), base("path", "etc", "sel", "etc/shadow"), true},
		{"copy of unknown content, download", fmt.Sprintf("/runs/%d/files-download", cp), base("path", "etc", "sel", "etc/shadow"), true},
		{"image", fmt.Sprintf("/runs/%d/files-restore", img), base("part", "1", "path", `\`, "sel", `\Windows\System32\config\SAM`), true},
		{"VM", fmt.Sprintf("/runs/%d/vmfiles-restore", vm), base("vmid", "100", "path", "/", "sel", "/etc/shadow"), true},
		{"files, ticked", fmt.Sprintf("/runs/%d/files-pick-restore", files), base("path", "data", "sel", "data/a.txt"), false},
		{"files, by path", fmt.Sprintf("/runs/%d/restore", files), base("includes", "/data/a.txt"), false},
	} {
		code, loc, _ := admin.do("POST", c.path, c.form)
		if got := strings.Contains(unflash(loc), "to confirm"); got != c.asks || code == 404 {
			t.Errorf("%s: %d, asks %v: %s", c.name, code, got, unflash(loc))
		}
		c.form.Set("reauth_password", "admin-pass-123")
		if _, loc, _ := admin.do("POST", c.path, c.form); strings.Contains(unflash(loc), "to confirm") {
			t.Errorf("%s with the password: %s", c.name, unflash(loc))
		}
		if _, err := e.pool.Exec(ctx, `UPDATE sessions SET download_ok_until=NULL`); err != nil {
			t.Fatal(err)
		}
	}
	// The page asks for it, too.
	if _, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", sys), nil); !strings.Contains(body, `name="reauth_password"`) {
		t.Error("the restore form of a system backup has no field to confirm")
	}
}

// The diagnostics archive is made to be passed on: what a job's command
// printed is not in it (K4).
func TestDiagnosticsLeavesCommandOutputOut(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "srv1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, errors, started_at, finished_at)
		SELECT id, 'backup', 'manual', 'failed', 'x', $1, now(), now() FROM agents`, []string{"ordinary problem", server.CommandOutputPrefixForTest + "PGPASSWORD=hunter2"}); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/settings/diagnostics/bundle", nil)
	zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := zr.Open("problems.csv")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	if s := string(b); strings.Contains(s, "hunter2") || !strings.Contains(s, "ordinary problem") || !strings.Contains(s, "command output") {
		t.Errorf("problems.csv: %s", s)
	}
}
