package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

const testRestoreApp = "5a26b8da-fd5d-46d6-a1d5-295818eea537"

// signInTenant is fakeTenant with the device code sign-in and uploads; the
// sign-in stays open until signed is set.
type signInTenant struct {
	signed atomic.Bool
	mu     sync.Mutex
	files  map[string]string
}

func withSignIn(t *testing.T) *signInTenant {
	t.Helper()
	back, _ := url.Parse(m365.LoginURL)
	proxy := httputil.NewSingleHostReverseProxy(back)
	x := &signInTenant{files: map[string]string{}}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
		p := strings.TrimPrefix(r.URL.Path, "/v1.0")
		switch {
		case strings.HasSuffix(p, "/devicecode"):
			j(200, map[string]any{"device_code": "SECRET-device", "user_code": "WXYZ-1234", "verification_uri": "https://microsoft.com/devicelogin", "expires_in": 900, "interval": 1})
		case strings.HasSuffix(p, "/oauth2/v2.0/token"):
			b, _ := io.ReadAll(r.Body)
			if f, _ := url.ParseQuery(string(b)); f.Get("client_secret") != "" {
				r.Body = io.NopCloser(bytes.NewReader(b))
				proxy.ServeHTTP(w, r)
				return
			}
			if !x.signed.Load() {
				j(400, map[string]string{"error": "authorization_pending"})
				return
			}
			id := fmt.Sprintf(`{"aud":%q,"tid":%q,"preferred_username":"restore@contoso.test"}`, testRestoreApp, testTenant)
			j(200, map[string]any{"access_token": "SECRET-access", "refresh_token": "SECRET-refresh", "expires_in": 3600, "id_token": "e30." + base64.RawURLEncoding.EncodeToString([]byte(id)) + ".s"})
		case p == "/users/ana@contoso.test/drive":
			j(200, map[string]string{"id": "live"})
		case strings.HasSuffix(p, "/children") && r.Method == "POST":
			j(201, map[string]string{"id": "new", "name": "Restored"})
		case strings.HasSuffix(p, "/createUploadSession"):
			j(200, map[string]string{"uploadUrl": srv.URL + "/up?name=" + url.QueryEscape(p)})
		case p == "/up":
			b, _ := io.ReadAll(r.Body)
			x.mu.Lock()
			x.files[r.URL.Query().Get("name")] = string(b)
			x.mu.Unlock()
			j(201, map[string]string{"id": "f"})
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close) // fakeTenant puts the addresses back
	m365.LoginURL, m365.GraphURL = srv.URL, srv.URL+"/v1.0"
	return x
}

// A restore into the tenant: confirmed and audited, the sign-in code only on
// the run page of those who may restore, who signed in recorded, no token
// anywhere on the console or in the agent's log.
func TestM365RestoreIntoTenant(t *testing.T) {
	fakeTenant(t, "User.Read.All", "Mail.Read", "Files.Read.All")
	tenant := withSignIn(t)
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	var logMu sync.Mutex
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(lockedWriter{&logMu, &log}, nil)), "test")
	ag.VSS = false
	agents, _ := e.store.ListAgents(ctx)
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	target, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/m365?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	_, loc, _ := admin.do("POST", "/jobs", url.Values{"name": {"Office 365"}, "kind": {"m365"}, "agent_id": {fmt.Sprint(agents[0].ID)}, "target_id": {fmt.Sprint(target)},
		"m365_form": {"1"}, "m365_tenant": {testTenant}, "m365_client": {testClient}, "m365_secret": {"app-secret-value"},
		"m365_mail": {"on"}, "m365_onedrive": {"on"}, "m365_users": {"ana@contoso.test"}, "sched_kind": {"manual"}, "keep_last": {"5"}})
	var job int64
	if _, err := fmt.Sscanf(strings.TrimPrefix(loc, "/jobs/"), "%d", &job); err != nil {
		t.Fatal(loc)
	}
	rid, err := e.store.QueueBackup(ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	runAgent(t, ag)

	_, _, body := admin.do("GET", fmt.Sprintf("/runs/%d/files?path=ana@contoso.test/OneDrive", rid), nil)
	if !strings.Contains(body, "files-m365-restore") || !strings.Contains(body, testTenant) {
		t.Fatal("the file browser does not offer the restore")
	}
	const file = "ana@contoso.test/OneDrive/plan.xlsx"
	form := url.Values{"sel": {file}, "m365_agent_id": {fmt.Sprint(agents[0].ID)}, "m365_to": {"own"}, "m365_restore_client": {strings.ToUpper(testRestoreApp)}, "reauth_password": {"admin-pass-123"}}
	path := fmt.Sprintf("/runs/%d/files-m365-restore", rid)
	for _, c := range []struct{ field, value, want string }{
		{"m365_restore_client", "abc", "application (client) ID of the restore app"},
		{"m365_restore_client", testClient, "app of the backup"},
		{"m365_to", "other", "enter the account or site"},
		{"m365_destination", "https://contoso.sharepoint.com/sites/x", "not an account address"},
		{"sel", "/", "tick the files"},
		{"reauth_password", "wrong", "Enter your password"},
		{"m365_agent_id", "999", "unknown agent"},
	} {
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		if c.field == "m365_destination" {
			f.Set("m365_to", "other")
		}
		f.Set(c.field, c.value)
		_, loc, _ := admin.do("POST", path, f)
		if msg, _ := url.QueryUnescape(loc); !strings.Contains(msg, "err=") || !strings.Contains(msg, c.want) {
			t.Errorf("%s=%q: %s", c.field, c.value, msg)
		}
	}
	// Two accounts cannot go to one; agents before 0.80 cannot do it.
	if _, err := e.store.QueueM365Restore(ctx, rid, agents[0].ID, api.M365Restore{Client: testRestoreApp, Paths: []string{file, "bob@contoso.test/Mail"}, Destination: "eve@contoso.test"}); err == nil || !strings.Contains(err.Error(), "one account or one site") {
		t.Errorf("two accounts to one: %v", err)
	}
	_, _ = e.pool.Exec(ctx, `UPDATE agents SET version='0.79.1'`)
	if _, loc, _ = admin.do("POST", path, form); !strings.Contains(loc, "0.80.0") {
		t.Errorf("old agent: %s", loc)
	}
	// Agents before 0.86 find the original account by its address only: the
	// page says so, and only a named destination goes to them.
	files := fmt.Sprintf("/runs/%d/files", rid)
	for _, v := range []string{"0.80.0", "0.85.0", "0.80.0-gws.1"} {
		_, _ = e.pool.Exec(ctx, `UPDATE agents SET version=$1`, v)
		if _, loc, _ = admin.do("POST", path, form); !strings.Contains(loc, "0.86.0") || !strings.Contains(loc, "err=") {
			t.Errorf("agent %s to the original account: %s", v, loc)
		}
		if _, _, b := admin.do("GET", files, nil); !strings.Contains(b, "only to another account or site") || !strings.Contains(b, `value="own" disabled`) ||
			!strings.Contains(b, `value="other" checked`) || !strings.Contains(b, "update an agent to 0.86.0") {
			t.Errorf("agent %s: the page does not say what it can do", v)
		}
	}
	named, err := e.store.QueueM365Restore(ctx, rid, agents[0].ID, api.M365Restore{Client: testRestoreApp, Paths: []string{file}, Destination: "eve@contoso.test"})
	if err != nil {
		t.Errorf("an old agent to a named account: %v", err)
	} else if _, err := e.srv.APIRun(ctx, named); err != nil {
		t.Errorf("an old agent to a named account: %v", err)
	}
	// Queued before the console was updated: refused when the agent asks.
	_, _ = e.pool.Exec(ctx, `UPDATE runs SET vm_restore=vm_restore-'destination' WHERE id=$1`, named)
	if _, err := e.srv.APIRun(ctx, named); err == nil || !strings.Contains(err.Error(), "0.86.0") {
		t.Errorf("queued for an old agent: %v", err)
	}
	_, _ = e.pool.Exec(ctx, `DELETE FROM runs WHERE id=$1`, named)
	_, _ = e.pool.Exec(ctx, `UPDATE agents SET version='0.86.0-dev'`)
	if _, _, b := admin.do("GET", files, nil); !strings.Contains(b, `value="own" checked`) || strings.Contains(b, "only to another account or site") {
		t.Error("a development version of 0.86 counts as older")
	}
	_, _ = e.pool.Exec(ctx, `UPDATE agents SET version='test'`)

	_, loc, _ = admin.do("POST", path, form)
	var restore int64
	if _, err := fmt.Sscanf(strings.TrimPrefix(loc, "/runs/"), "%d", &restore); err != nil {
		t.Fatal(loc)
	}
	if _, err := e.store.CreateUser(ctx, server.User{Username: "vera", DisplayName: "Vera", Role: "viewer"}, "vera-password-1"); err != nil {
		t.Fatal(err)
	}
	viewer := newClient(t, e)
	viewer.login("vera", "vera-password-1")
	page := func(c *client) string {
		_, _, b := c.do("GET", fmt.Sprintf("/runs/%d", restore), nil)
		return b
	}
	poll := func() {
		t.Helper()
		if _, err := ag.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	waitFor(t, func() bool { poll(); return strings.Contains(page(admin), "WXYZ-1234") })
	if !strings.Contains(page(admin), `href="https://microsoft.com/devicelogin"`) {
		t.Error("no address for the sign-in")
	}
	if strings.Contains(page(viewer), "WXYZ-1234") {
		t.Error("a viewer sees the code")
	}
	if p, _ := json.Marshal(e.srv.APIRunJSON(ctx, restore)); strings.Contains(string(p), "WXYZ") {
		t.Errorf("the API tells the code: %s", p)
	}

	// The REST API cannot sign anybody in: it says so.
	if code, out := apiPost(t, e, apiToken(t, admin, "restore"), fmt.Sprintf("/api/v1/runs/%d/restore", rid), `{"original":true}`); code != 409 || !strings.Contains(string(out), "in the console only") {
		t.Errorf("API restore into the tenant: %d %s", code, out)
	}

	// Cancelled while it waits: at once, and nothing is restored.
	admin.do("POST", fmt.Sprintf("/runs/%d/cancel", restore), url.Values{})
	poll()
	ag.Wait()
	if run, _ := e.store.GetRun(ctx, restore); run.Status != api.StatusCancelled || len(tenant.files) != 0 {
		t.Fatalf("cancelled: %s %s", run.Status, run.Message)
	}
	if strings.Contains(page(admin), "WXYZ-1234") {
		t.Error("the code stays on the page")
	}

	// Again, and somebody signs in.
	tenant.signed.Store(true)
	_, loc, _ = admin.do("POST", path, form)
	if _, err := fmt.Sscanf(strings.TrimPrefix(loc, "/runs/"), "%d", &restore); err != nil {
		t.Fatal(loc)
	}
	runAgent(t, ag)
	run, _ := e.store.GetRun(ctx, restore)
	if run.Status != api.StatusSuccess || !strings.Contains(run.Message, "Signed in as restore@contoso.test. 1 of 1 item restored") {
		t.Fatalf("restore: %s %s %v", run.Status, run.Message, run.Errors)
	}
	if len(tenant.files) != 1 {
		t.Fatalf("uploaded %v", tenant.files)
	}
	for k, v := range tenant.files {
		if !strings.HasSuffix(k, ":/plan.xlsx:/createUploadSession") || v != "plan bytes" {
			t.Errorf("uploaded %s: %q", k, v)
		}
	}
	if b := page(admin); !strings.Contains(b, "restore@contoso.test") || !strings.Contains(b, "the OneDrive of ana@contoso.test") {
		t.Error("the run page does not say who signed in and where the items are")
	}
	var audited, started int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='restore.m365_sign_in' AND detail LIKE '%restore@contoso.test%'`).Scan(&audited)
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='restore.m365' AND username='admin'`).Scan(&started)
	if audited != 1 || started != 2 {
		t.Errorf("audit log: %d sign-ins, %d restores", audited, started)
	}
	if _, _, b := admin.do("GET", fmt.Sprintf("/runs/%d/files", rid), nil); !strings.Contains(b, `value="`+testRestoreApp+`"`) {
		t.Error("the restore app is not remembered")
	}
	// Mail goes by address: the console tells the agent who has it now, and
	// an address nobody has any more.
	form["sel"] = []string{"ana@contoso.test/Mail/Inbox", "left@contoso.test"}
	_, loc, _ = admin.do("POST", path, form)
	if _, err := fmt.Sscanf(strings.TrimPrefix(loc, "/runs/"), "%d", &restore); err != nil {
		t.Fatal(loc)
	}
	var holders string
	_ = e.pool.QueryRow(ctx, `SELECT vm_restore->>'holders' FROM runs WHERE id=$1`, restore).Scan(&holders)
	var who map[string]string
	if json.Unmarshal([]byte(holders), &who) != nil || len(who) != 2 || who["ana@contoso.test"] != "u1" || who["left@contoso.test"] != "" {
		t.Errorf("who has the addresses: %s", holders)
	}
	// Nothing secret in the database or the agent's log.
	var hits int
	_ = e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs r WHERE r::text LIKE '%SECRET-%' OR r::text LIKE '%WXYZ-1234%')
		+ (SELECT count(*) FROM audit_log a WHERE a::text LIKE '%SECRET-%' OR a::text LIKE '%WXYZ-1234%') + (SELECT count(*) FROM settings s WHERE s::text LIKE '%SECRET-%')`).Scan(&hits)
	logMu.Lock()
	defer logMu.Unlock()
	if hits != 0 || strings.Contains(log.String(), "SECRET-") || strings.Contains(log.String(), "WXYZ-1234") {
		t.Errorf("secrets kept: %d rows, log %s", hits, log.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// waitFor waits up to 20 seconds for what another goroutine does.
func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("did not happen in 20 seconds")
		}
	}
}
