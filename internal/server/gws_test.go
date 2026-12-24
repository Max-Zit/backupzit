package server_test

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

const (
	gwsVersion       = "0.81.0+gws.1"
	gwsBackupClient  = "100000000000000000001"
	gwsOtherClient   = "100000000000000000002"
	gwsRestoreClient = "100000000000000000003"
	// gwsKeyMark is in every test key: finding it anywhere is a leak.
	gwsKeyMark = "feedfacecafe"
)

var gwsTestRSA = sync.OnceValue(func() string {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	b, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}))
})

// gwsTestKey is a service account key file.
func gwsTestKey(client string) string {
	b, _ := json.Marshal(map[string]string{"type": "service_account", "client_id": client, "client_email": "sa@backupzit-test.iam.gserviceaccount.com",
		"private_key_id": gwsKeyMark, "private_key": gwsTestRSA(), "token_uri": "https://evil.example/token"})
	return string(b)
}

// fakeGoogle is the sign-in, the directory and the shared drives of
// example.test. scopes are the delegated ones, down answers 503.
type fakeGoogle struct {
	mu     sync.Mutex
	scopes []string
	down   bool
}

func (g *fakeGoogle) set(down bool, scopes ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down, g.scopes = down, scopes
}

func startFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	g := &fakeGoogle{scopes: []string{gws.ScopeUsers, gws.ScopeGmail, gws.ScopeDrive, gws.ScopeCalendar, gws.ScopeContacts}}
	users := []string{"admin@example.test", "ana@example.test", "bob@example.test"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		j := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
		if g.down {
			j(503, map[string]string{})
			return
		}
		if r.URL.Path == "/token" {
			parts := strings.Split(r.FormValue("assertion"), ".")
			if len(parts) != 3 {
				j(400, map[string]string{"error": "invalid_grant"})
				return
			}
			b, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c struct{ Sub, Scope string }
			_ = json.Unmarshal(b, &c)
			switch {
			case !slices.Contains(g.scopes, c.Scope):
				j(401, map[string]string{"error": "unauthorized_client", "error_description": "Client is unauthorized to retrieve access tokens using this method, or client not authorized for any of the scopes requested."})
			case !slices.Contains(users, c.Sub):
				j(400, map[string]string{"error": "invalid_grant", "error_description": "Invalid email or User ID"})
			default:
				j(200, map[string]any{"access_token": "SECRET-" + c.Sub, "expires_in": 3600})
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer SECRET-admin@example.test" {
			j(403, map[string]any{"error": map[string]any{"message": "Not Authorized to access this resource/api", "errors": []map[string]string{{"reason": "forbidden"}}}})
			return
		}
		user := func(a string) map[string]any {
			return map[string]any{"primaryEmail": a, "suspended": a == "bob@example.test", "name": map[string]string{"fullName": "Name of " + strings.Split(a, "@")[0]}}
		}
		switch p := r.URL.Path; {
		case p == "/users":
			var l []any
			for _, u := range users {
				l = append(l, user(u))
			}
			j(200, map[string]any{"users": l})
		case strings.HasPrefix(p, "/users/") && slices.Contains(users, strings.TrimPrefix(p, "/users/")):
			j(200, user(strings.TrimPrefix(p, "/users/")))
		case p == "/drive/v3/drives":
			j(200, map[string]any{"drives": []map[string]string{{"id": "0AFinance", "name": "Finance <b>"}}})
		default:
			j(404, map[string]any{"error": map[string]string{"message": "Resource Not Found"}})
		}
	}))
	t.Cleanup(srv.Close)
	for _, x := range []struct {
		v *string
		s string
	}{{&gws.TokenURL, srv.URL + "/token"}, {&gws.DirectoryURL, srv.URL}, {&gws.DriveURL, srv.URL}} {
		old := *x.v
		*x.v = x.s
		t.Cleanup(func() { *x.v = old })
	}
	return g
}

// gwsEnv is a console with an agent of the test build and an S3 storage.
type gwsEnv struct {
	*env
	g      *fakeGoogle
	admin  *client
	ag     *agent.Agent
	agent  int64
	target int64
}

func setupGWS(t *testing.T) *gwsEnv {
	t.Helper()
	x := &gwsEnv{g: startFakeGoogle(t), env: setup(t)}
	x.admin = newClient(t, x.env)
	x.admin.login("admin", "admin-pass-123")
	token, _, _ := x.store.CreateEnrollmentToken(x.ctx, time.Hour)
	cfg, err := agent.Enroll(x.ctx, x.ts.URL, token, x.fp, gwsVersion)
	if err != nil {
		t.Fatal(err)
	}
	x.ag = agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), gwsVersion)
	x.ag.VSS = false
	agents, _ := x.store.ListAgents(x.ctx)
	x.agent = agents[0].ID
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s3.Close() })
	x.target, err = x.store.CreateTarget(x.ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/lab?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *gwsEnv) form(change ...string) url.Values {
	f := url.Values{"name": {"Workspace"}, "kind": {"gws"}, "agent_id": {fmt.Sprint(x.agent)}, "target_id": {fmt.Sprint(x.target)},
		"gws_form": {"1"}, "gws_key": {gwsTestKey(gwsBackupClient)}, "gws_admin": {"Admin@example.test"}, "gws_gmail": {"on"}, "gws_drive": {"on"},
		"gws_users_mode": {"list"}, "gws_users": {"Ana@example.test"}, "gws_drives_mode": {"all"}, "sched_kind": {"manual"}, "keep_last": {"5"}}
	for i := 0; i+1 < len(change); i += 2 {
		f.Set(change[i], change[i+1])
	}
	return f
}

// send posts a form and returns the message of the answer.
func (x *gwsEnv) send(p string, f url.Values) string {
	_, loc, _ := x.admin.do("POST", p, f)
	msg, _ := url.QueryUnescape(loc)
	return msg
}

func (x *gwsEnv) create(t *testing.T, change ...string) int64 {
	t.Helper()
	msg := x.send("/jobs", x.form(change...))
	var id int64
	if _, err := fmt.Sscanf(strings.TrimPrefix(msg, "/jobs/"), "%d", &id); err != nil {
		t.Fatalf("create: %s", msg)
	}
	return id
}

// diagnostics is the text of all files in the diagnostics bundle.
func (x *gwsEnv) diagnostics(t *testing.T) string {
	t.Helper()
	_, _, body := x.admin.do("GET", "/settings/diagnostics/bundle", nil)
	z, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(&all, r); err != nil { // #nosec G110 -- the console's own bundle
			t.Fatal(err)
		}
		_ = r.Close()
	}
	return all.String()
}

func TestGWSJob(t *testing.T) {
	x := setupGWS(t)
	ctx, admin := x.ctx, x.admin
	for _, c := range []struct{ field, value, want string }{
		{"gws_admin", "admin", "administrator account"},
		{"gws_key", "", "paste the key"},
		{"gws_key", `{"type":"authorized_user"}`, "service_account"},
		{"gws_key", "enc:v1:AAAA", "not a service account key"},
		{"gws_users", "", "at least one account"},
		{"gws_users", "ana", "is not an account address"},
		{"gws_users", "nobody@example.test", "no such account"},
		{"gws_admin", "ana@example.test", "administrator role"},
	} {
		if msg := x.send("/jobs", x.form(c.field, c.value)); !strings.Contains(msg, "err=") || !strings.Contains(msg, c.want) || strings.Contains(msg, gwsKeyMark) {
			t.Errorf("%s=%q: %s", c.field, c.value, msg)
		}
	}
	if msg := x.send("/jobs", x.form("gws_shared", "on", "gws_drives_mode", "list", "gws_drives", "0AUnknown")); !strings.Contains(msg, "no shared drive with the ID 0AUnknown") {
		t.Errorf("unknown shared drive: %s", msg)
	}
	// Each missing scope is named, with the client ID and where to add it.
	x.g.set(false, gws.ScopeUsers, gws.ScopeGmail)
	msg := x.send("/jobs", x.form("gws_calendar", "on"))
	head, _, _ := strings.Cut(msg, "In the Google Admin console")
	for _, want := range []string{gws.ScopeDrive, gws.ScopeCalendar, gws.ScopeContacts} {
		if !strings.Contains(head, want) {
			t.Errorf("missing scope %s not named: %s", want, head)
		}
	}
	if strings.Contains(head, gws.ScopeGmail) || !strings.Contains(msg, "Security > Access and data control > API controls > Manage Domain Wide Delegation") ||
		!strings.Contains(msg, gwsBackupClient) || !strings.Contains(msg, "24 hours") {
		t.Errorf("missing scopes: %s", msg)
	}
	// Google does not answer: the job is saved with a note.
	x.g.set(true)
	restore := server.SetGWSTestTimeout(300 * time.Millisecond)
	if msg := x.send("/jobs", x.form("name", "offline")); !strings.Contains(msg, "msg=Job created. The console could not reach Google") {
		t.Errorf("without internet: %s", msg)
	}
	restore()
	x.g.set(false, gws.ScopeUsers, gws.ScopeGmail, gws.ScopeDrive, gws.ScopeCalendar, gws.ScopeContacts)

	// Agents of regular releases are refused, when saving and with a run.
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET version='0.81.0'`)
	if msg := x.send("/jobs", x.form()); !strings.Contains(msg, "+gws.") {
		t.Errorf("regular agent: %s", msg)
	}
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET version=$1`, gwsVersion)

	id := x.create(t, "gws_shared", "on", "gws_spam_trash", "on")
	stored := func() (s string) {
		_ = x.pool.QueryRow(ctx, `SELECT options->>'gws_key' FROM jobs WHERE id=$1`, id).Scan(&s)
		return s
	}
	first := stored()
	if !strings.HasPrefix(first, "enc:") {
		t.Fatalf("key stored as %.40q", first)
	}
	rid, err := x.store.QueueBackup(ctx, id, "manual")
	if err != nil {
		t.Fatal(err)
	}
	ar, err := x.srv.APIRun(ctx, rid)
	if err != nil {
		t.Fatal(err)
	}
	if s := ar.GWS; s == nil || s.Key != gwsTestKey(gwsBackupClient) || s.Admin != "admin@example.test" || !s.Gmail || !s.Drive || s.Calendar || !s.SharedDrives || !s.SpamTrash ||
		strings.Join(ar.Paths, ",") != "ana@example.test" || !strings.Contains(ar.Repository.URL, "/lab/gws-example.test?") {
		t.Fatalf("agent gets %v, repository %s", ar.Paths, ar.Repository.URL)
	}
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET version='0.81.0'`)
	if _, err := x.srv.APIRun(ctx, rid); err == nil || !strings.Contains(err.Error(), "+gws.") {
		t.Errorf("run for a regular agent: %v", err)
	}
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET version=$1`, gwsVersion)

	// Editing: an empty key keeps the stored one, not for another domain.
	edit := fmt.Sprintf("/jobs/%d/edit", id)
	if msg := x.send(edit, x.form("name", "W2", "gws_key", "")); !strings.Contains(msg, "msg=Job saved.") || stored() != first {
		t.Errorf("edit without a key: %s", msg)
	}
	if msg := x.send(edit, x.form("gws_key", "", "gws_admin", "admin@other.test")); !strings.Contains(msg, "paste the key") || stored() != first {
		t.Errorf("another domain with the stored key: %s", msg)
	}
	if msg := x.send(edit, x.form("gws_key", gwsTestKey(gwsOtherClient))); !strings.Contains(msg, "msg=Job saved.") || stored() == first {
		t.Errorf("new key: %s", msg)
	}

	// The pages show the client ID and the scopes, never the key.
	_, _, page := admin.do("GET", edit, nil)
	if !strings.Contains(page, gwsOtherClient) || !strings.Contains(page, gws.ScopeUsers+","+gws.ScopeGmail+","+gws.ScopeDrive+"</code>") {
		t.Error("the edit page lacks the client ID or the scopes")
	}
	_, _, list := admin.do("GET", "/jobs", nil)
	if !strings.Contains(list, "Google Workspace") || !strings.Contains(list, `value="gws"`) || !strings.Contains(list, "data-gws-key") {
		t.Error("the jobs page lacks the kind")
	}
	tok := apiToken(t, admin, "admin")
	_, apiJobs := apiCall(t, x.env, tok, "GET", "/api/v1/jobs")
	if !strings.Contains(apiJobs, `"gws"`) {
		t.Errorf("API jobs: %s", apiJobs)
	}
	_, apiRuns := apiCall(t, x.env, tok, "GET", "/api/v1/runs")
	_, _, job := admin.do("GET", fmt.Sprintf("/jobs/%d", id), nil)
	_, _, run := admin.do("GET", fmt.Sprintf("/runs/%d", rid), nil)
	bundle := x.diagnostics(t)
	var audit string
	_ = x.pool.QueryRow(ctx, `SELECT coalesce(string_agg(a::text, ' '), '') FROM audit_log a`).Scan(&audit)
	for name, text := range map[string]string{"edit": page, "jobs": list, "job": job, "run": run, "API jobs": apiJobs, "API runs": apiRuns, "diagnostics": bundle, "audit log": audit} {
		if strings.Contains(text, gwsKeyMark) || strings.Contains(text, "PRIVATE KEY") || strings.Contains(text, stored()) || strings.Contains(text, "SECRET-") {
			t.Errorf("%s: holds the key", name)
		}
	}
	// The guide, also for users of a language without a translation.
	admin.do("POST", "/lang", url.Values{"lang": {"sr"}, "back": {"/"}})
	if code, _, b := admin.do("GET", "/docs/gws", nil); code != 200 || !strings.Contains(b, "Preview: part of a test build") {
		t.Errorf("guide: %d", code)
	}
}

func TestGWSDirectory(t *testing.T) {
	x := setupGWS(t)
	dir := func(f url.Values) string {
		_, _, b := x.admin.do("POST", "/jobs/gws-directory", f)
		if strings.Contains(b, gwsKeyMark) || strings.Contains(b, "SECRET-") {
			t.Error("the answer holds a secret")
		}
		return b
	}
	b := dir(url.Values{"gws_key": {gwsTestKey(gwsBackupClient)}, "gws_admin": {"admin@example.test"}})
	var d struct {
		Accounts, Drives []struct{ ID, Name, Note string }
	}
	if err := json.Unmarshal([]byte(b), &d); err != nil || len(d.Accounts) != 3 || d.Accounts[1].ID != "ana@example.test" || d.Accounts[1].Note != "" || d.Accounts[2].Note == "" ||
		len(d.Drives) != 1 || d.Drives[0].ID != "0AFinance" || d.Drives[0].Name != "Finance <b>" {
		t.Errorf("%v %s", err, b)
	}
	id := x.create(t)
	if b := dir(url.Values{"gws_admin": {"admin@example.test"}, "job_id": {fmt.Sprint(id)}}); !strings.Contains(b, "ana@example.test") {
		t.Errorf("stored key: %s", b)
	}
	if b := dir(url.Values{"gws_admin": {"admin@other.test"}, "job_id": {fmt.Sprint(id)}}); !strings.Contains(b, "paste the key") {
		t.Errorf("stored key for another domain: %s", b)
	}
	x.g.set(false, gws.ScopeUsers)
	if b := dir(url.Values{"gws_admin": {"admin@example.test"}, "job_id": {fmt.Sprint(id)}}); !strings.Contains(b, "ana@example.test") || !strings.Contains(b, `"drives_error"`) || !strings.Contains(b, gws.ScopeDrive) {
		t.Errorf("without the Drive scope: %s", b)
	}
	if _, err := x.store.CreateUser(x.ctx, server.User{Username: "vera", DisplayName: "Vera", Role: "viewer"}, "vera-password-1"); err != nil {
		t.Fatal(err)
	}
	v := newClient(t, x.env)
	v.login("vera", "vera-password-1")
	if _, _, b := v.do("POST", "/jobs/gws-directory", url.Values{"gws_admin": {"admin@example.test"}, "job_id": {fmt.Sprint(id)}}); strings.Contains(b, "ana@example.test") {
		t.Error("a viewer reads the accounts")
	}
}

// With four-eyes approval another domain waits; approved, the job asks for
// the key of the other service account.
func TestGWSOtherDomainApproval(t *testing.T) {
	x := setupGWS(t)
	id := x.create(t)
	// The approver must be older than the request.
	if _, err := x.store.CreateUser(x.ctx, server.User{Username: "boss", DisplayName: "Boss", Role: "admin"}, "boss-password-1"); err != nil {
		t.Fatal(err)
	}
	if err := x.store.SetSetting(x.ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	msg := x.send(fmt.Sprintf("/jobs/%d/edit", id), x.form("gws_admin", "admin@other.test", "gws_users", "u@other.test", "gws_key", gwsTestKey(gwsOtherClient)))
	if !strings.Contains(msg, "Waiting for approval") {
		t.Fatalf("not held: %s", msg)
	}
	j, _ := x.store.GetJob(x.ctx, id)
	if j.Options.GWSAdmin != "admin@example.test" || j.Options.GWSClient != gwsBackupClient || j.Paths[0] != "ana@example.test" {
		t.Errorf("changed before the approval: %s %s %v", j.Options.GWSAdmin, j.Options.GWSClient, j.Paths)
	}
	var payload string
	var aid int64
	if err := x.pool.QueryRow(x.ctx, `SELECT id, payload::text FROM approvals WHERE action='job.update' AND status='pending'`).Scan(&aid, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, gwsKeyMark) || strings.Contains(payload, "enc:") {
		t.Error("the request holds the key")
	}
	boss := newClient(t, x.env)
	boss.login("boss", "boss-password-1")
	_, loc, _ := boss.do("POST", fmt.Sprintf("/approvals/%d/approve", aid), url.Values{"reauth_password": {"boss-password-1"}})
	j, _ = x.store.GetJob(x.ctx, id)
	if j.Options.GWSAdmin != "admin@other.test" || j.Options.GWSClient != gwsOtherClient || j.Options.GWSKey != "" || j.Paths[0] != "u@other.test" {
		t.Fatalf("approved: %s: %s %s %v", loc, j.Options.GWSAdmin, j.Options.GWSClient, j.Paths)
	}
	if _, _, b := x.admin.do("GET", fmt.Sprintf("/jobs/%d", id), nil); !strings.Contains(b, "The key of the service account is missing") {
		t.Error("the job page does not ask for the key")
	}
	rid, _ := x.store.QueueBackup(x.ctx, id, "manual")
	if _, err := x.srv.APIRun(x.ctx, rid); err == nil || !strings.Contains(err.Error(), "paste the key") {
		t.Errorf("run without a key: %v", err)
	}
}

// backup gives the job a finished backup of a folder laid out like one of
// Google Workspace.
func (x *gwsEnv) backup(t *testing.T, job int64) int64 {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mail.eml"), []byte("Subject: hi\r\n\r\nhi"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := x.store.CreateJob(x.ctx, server.Job{Kind: server.JobFiles, AgentID: x.agent, TargetID: x.target, Name: "tree", Paths: []string{dir}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rid, err := x.store.QueueBackup(x.ctx, files, "manual")
	if err != nil {
		t.Fatal(err)
	}
	runAgent(t, x.ag)
	if run, _ := x.store.GetRun(x.ctx, rid); run.Status != api.StatusSuccess {
		t.Fatalf("backup: %s %s", run.Status, run.Message)
	}
	if _, err := x.pool.Exec(x.ctx, `UPDATE runs SET job_id=$2 WHERE id=$1`, rid, job); err != nil {
		t.Fatal(err)
	}
	return rid
}

func TestGWSRestoreIntoDomain(t *testing.T) {
	x := setupGWS(t)
	ctx, admin := x.ctx, x.admin
	job := x.create(t)
	rid := x.backup(t, job)
	_, _, b := admin.do("GET", fmt.Sprintf("/runs/%d/files", rid), nil)
	if !strings.Contains(b, "files-gws-restore") || !strings.Contains(b, `name="gws_restore_key"`) || strings.Contains(b, `value="original"`) || strings.Contains(b, "files-m365-restore") {
		t.Fatal("the file browser does not offer the restore")
	}
	if _, _, b := admin.do("GET", "/restore", nil); !strings.Contains(b, `href="/restore?type=gws"`) {
		t.Error("the wizard lacks Google Workspace")
	}
	if _, _, b := admin.do("GET", fmt.Sprintf("/restore?type=gws&src=job:%d&run=%d", job, rid), nil); !strings.Contains(b, "Restore into a folder") || strings.Contains(b, `value="original"`) {
		t.Error("wizard restore form")
	}
	if _, err := x.store.QueueRestore(ctx, rid, x.agent, "", nil, false); err == nil || !strings.Contains(err.Error(), "into a folder") {
		t.Errorf("original location: %v", err)
	}
	if code, out := apiPost(t, x.env, apiToken(t, admin, "restore"), fmt.Sprintf("/api/v1/runs/%d/restore", rid), `{"original":true}`); code != 409 || !strings.Contains(string(out), "in the console only") {
		t.Errorf("API restore into the domain: %d %s", code, out)
	}

	path := fmt.Sprintf("/runs/%d/files-gws-restore", rid)
	form := func(change ...string) url.Values {
		f := url.Values{"sel": {"ana@example.test/Gmail"}, "gws_agent_id": {fmt.Sprint(x.agent)}, "gws_to": {"own"},
			"gws_restore_key": {gwsTestKey(gwsRestoreClient)}, "reauth_password": {"admin-pass-123"}}
		for i := 0; i+1 < len(change); i += 2 {
			f.Set(change[i], change[i+1])
		}
		return f
	}
	for _, c := range []struct {
		change []string
		want   string
	}{
		{[]string{"gws_restore_key", ""}, "paste the key of the restore"},
		{[]string{"gws_restore_key", "{}"}, "service_account"},
		{[]string{"gws_restore_key", gwsTestKey(gwsBackupClient)}, "service account of the backup"},
		{[]string{"gws_to", "other"}, "enter the account"},
		{[]string{"gws_to", "other", "gws_destination", "bob"}, "not an account address"},
		{[]string{"sel", "/"}, "tick the files"},
		{[]string{"sel", "ana@example.test/Contacts/x.vcf"}, "contacts cannot be put back"},
		{[]string{"sel", "Shared drives/Finance"}, "choose another account"},
		{[]string{"sel", "Shared drives", "gws_to", "other", "gws_destination", "bob@example.test"}, "one shared drive"},
		{[]string{"gws_agent_id", "999"}, "unknown agent"},
		{[]string{"reauth_password", "wrong"}, "Enter your password"},
	} {
		if msg := x.send(path, form(c.change...)); !strings.Contains(msg, "err=") || !strings.Contains(msg, c.want) || strings.Contains(msg, gwsKeyMark) {
			t.Errorf("%.40v: %s", c.change, msg)
		}
	}
	two := form("gws_to", "other", "gws_destination", "bob@example.test")
	two["sel"] = []string{"ana@example.test/Gmail", "bob@example.test/Drive"}
	if msg := x.send(path, two); !strings.Contains(msg, "one account or one shared drive") {
		t.Errorf("two accounts to one: %s", msg)
	}
	// Only users who may restore.
	if _, err := x.store.CreateUser(ctx, server.User{Username: "vera", DisplayName: "Vera", Role: "viewer"}, "some-password-1"); err != nil {
		t.Fatal(err)
	}
	vera := newClient(t, x.env)
	vera.login("vera", "some-password-1")
	if code, _, _ := vera.do("POST", path, form("reauth_password", "some-password-1")); code != http.StatusForbidden {
		t.Errorf("a viewer restores: %d", code)
	}
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET version='0.81.0'`)
	if msg := x.send(path, form()); !strings.Contains(msg, "+gws.") {
		t.Errorf("regular agent: %s", msg)
	}
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET version=$1`, gwsVersion)
	var n int
	if _ = x.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE kind='gws-restore'`).Scan(&n); n != 0 {
		t.Fatalf("%d restores queued by refused requests", n)
	}

	start := func() int64 {
		t.Helper()
		msg := x.send(path, form())
		var id int64
		if _, err := fmt.Sscanf(strings.TrimPrefix(msg, "/runs/"), "%d", &id); err != nil {
			t.Fatal(msg)
		}
		return id
	}
	key := func(id int64) string {
		t.Helper()
		var k *string
		if err := x.pool.QueryRow(ctx, `SELECT gws_restore_key FROM runs WHERE id=$1`, id).Scan(&k); err != nil {
			t.Fatal(err)
		}
		if k == nil {
			return ""
		}
		return *k
	}
	running := func(id int64) {
		t.Helper()
		if _, err := x.pool.Exec(ctx, `UPDATE runs SET status='running', started_at=now() WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if key(id) == "" {
			t.Fatal("the key is gone before the run ended")
		}
	}

	// Queued: encrypted, handed to the agent, on no page and in no backup.
	id := start()
	sealed := key(id)
	if !strings.HasPrefix(sealed, "enc:") {
		t.Fatalf("key stored as %.40q", sealed)
	}
	ar, err := x.srv.APIRun(ctx, id)
	if err != nil || ar.GWSRestore == nil || ar.GWSRestore.Key != gwsTestKey(gwsRestoreClient) || strings.Join(ar.GWSRestore.Paths, ",") != "ana@example.test/Gmail" || ar.SnapshotID == "" {
		t.Fatalf("the agent gets %v", err)
	}
	page := func(id int64) string {
		_, _, b := admin.do("GET", fmt.Sprintf("/runs/%d", id), nil)
		return b
	}
	if b := page(id); !strings.Contains(b, "the original accounts") || !strings.Contains(b, gwsRestoreClient) {
		t.Error("the run page does not say where the restore goes")
	}
	run, _ := x.store.GetRun(ctx, id)
	runJSON, _ := json.Marshal(run)
	apiJSON, _ := json.Marshal(x.srv.APIRunJSON(ctx, id))
	bundle := x.diagnostics(t)
	var audit string
	_ = x.pool.QueryRow(ctx, `SELECT coalesce(string_agg(a::text, ' '), '') FROM audit_log a`).Scan(&audit)
	for name, text := range map[string]string{"page": page(id), "run": string(runJSON), "API": string(apiJSON), "diagnostics": bundle, "audit log": audit} {
		if strings.Contains(html.UnescapeString(text), gwsKeyMark) || strings.Contains(text, sealed) || strings.Contains(text, "PRIVATE KEY") {
			t.Errorf("%s: holds the key", name)
		}
	}
	if !strings.Contains(audit, "into Google Workspace, to the original accounts, service account "+gwsRestoreClient) {
		t.Error("the restore is not audited")
	}
	if cols, err := x.store.ConsoleColumns(ctx, "runs"); err != nil || strings.Contains(cols, "gws_restore_key") || !strings.Contains(cols, `"vm_restore"`) {
		t.Errorf("console backup reads %s %v", cols, err)
	}

	// Cancelled before it started.
	admin.do("POST", fmt.Sprintf("/runs/%d/cancel", id), url.Values{})
	if run, _ := x.store.GetRun(ctx, id); run.Status != api.StatusCancelled || key(id) != "" {
		t.Errorf("cancelled: %s, key %.10q", run.Status, key(id))
	}
	if _, err := x.srv.APIRun(ctx, id); err == nil || !strings.Contains(err.Error(), "no longer stored") {
		t.Errorf("run without its key: %v", err)
	}

	// Finished and failed.
	for _, status := range []string{api.StatusSuccess, api.StatusWarning, api.StatusFailed} {
		id := start()
		running(id)
		details, _ := json.Marshal(api.GWSRestoreDetails{Places: []string{"Gmail label Restored by BackupZit"}, Total: 4711})
		if err := x.store.FinishRun(ctx, x.agent, id, api.RunResult{Status: status, Details: details, Stats: json.RawMessage(`{"files":3}`)}); err != nil {
			t.Fatal(err)
		}
		if key(id) != "" {
			t.Errorf("%s: the key is kept", status)
		}
		if b := page(id); !strings.Contains(b, "Gmail label Restored by BackupZit") || !strings.Contains(b, "4711") || !strings.Contains(b, "items restored") {
			t.Errorf("%s: the run page lacks the result", status)
		}
	}

	// The agent went away.
	id = start()
	running(id)
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET last_seen_at=now() - interval '2 hours'`)
	if _, err := x.store.FailStaleRuns(ctx, time.Hour, time.Now().Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if run, _ := x.store.GetRun(ctx, id); run.Status != api.StatusFailed || key(id) != "" {
		t.Errorf("lost agent: %s, key kept %v", run.Status, key(id) != "")
	}

	// Never started, and still running after a day.
	never, long, fresh := start(), start(), start()
	running(long)
	_, _ = x.pool.Exec(ctx, `UPDATE runs SET queued_at=now() - interval '25 hours' WHERE id = ANY($1)`, []int64{never, long})
	_, _ = x.pool.Exec(ctx, `UPDATE agents SET last_seen_at=now()`)
	server.NewScheduler(x.store, slog.New(slog.NewTextHandler(io.Discard, nil))).Tick(context.Background(), time.Now())
	if run, _ := x.store.GetRun(ctx, never); run.Status != api.StatusFailed || !strings.Contains(run.Message, "within a day") || key(never) != "" {
		t.Errorf("never started: %s %s", run.Status, run.Message)
	}
	if run, _ := x.store.GetRun(ctx, long); run.Status != api.StatusRunning || key(long) != "" {
		t.Errorf("running for a day: %s, key kept %v", run.Status, key(long) != "")
	}
	if key(fresh) == "" {
		t.Error("the key of a waiting restore is gone")
	}
}

// Items that fail on every run are ignored like those of Microsoft 365.
func TestGWSIgnoreItem(t *testing.T) {
	x := setupGWS(t)
	job := x.create(t)
	rid, err := x.store.QueueBackup(x.ctx, job, "manual")
	if err != nil {
		t.Fatal(err)
	}
	const item = "ana@example.test/Drive/Locked.pdf"
	_, err = x.pool.Exec(x.ctx, `UPDATE runs SET status='warning', finished_at=now(), errors=$2, details=$3 WHERE id=$1`, rid,
		[]string{item + ": its owner does not allow downloading it"}, json.RawMessage(`{"gws_item_errors":["`+item+`"],"gws_ignored":0}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _, b := x.admin.do("GET", fmt.Sprintf("/runs/%d", rid), nil)
	if !strings.Contains(b, "Ignore on later runs") || !strings.Contains(b, `href="/docs/gws#ignore"`) {
		t.Fatal("the run page offers no ignore action")
	}
	if msg := x.send(fmt.Sprintf("/runs/%d/m365-ignore", rid), url.Values{"item": {item}}); !strings.Contains(msg, "msg=Ignored") {
		t.Fatal(msg)
	}
	next, _ := x.store.QueueBackup(x.ctx, job, "manual")
	ar, err := x.srv.APIRun(x.ctx, next)
	if err != nil || strings.Join(ar.GWS.Ignore, "|") != strings.ToLower(item) {
		t.Fatalf("the agent gets %v", err)
	}
	var audited int
	_ = x.pool.QueryRow(x.ctx, `SELECT count(*) FROM audit_log WHERE action='job.gws_ignore'`).Scan(&audited)
	_, _, b = x.admin.do("GET", fmt.Sprintf("/jobs/%d/edit", job), nil)
	if audited != 1 || !strings.Contains(b, item) || !strings.Contains(b, "m365-ignore-remove") {
		t.Errorf("audited %d, or not on the edit page", audited)
	}
}
