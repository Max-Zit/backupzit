package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// apiPostKey calls the REST API with a JSON body and an Idempotency-Key.
func apiPostKey(t *testing.T, e *env, tok, p, key, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", e.ts.URL+p, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// enrollAs enrolls an agent that reports host and OS.
func enrollAs(t *testing.T, e *env, host, os string) server.Agent {
	t.Helper()
	token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
	cfg, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, "0.79.0")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(e.ctx)
	for _, a := range agents {
		if a.UUID == cfg.AgentUUID {
			if err := e.store.TouchAgent(e.ctx, a.ID, api.PollRequest{Hostname: host, OS: os, Version: "0.79.0"}, ""); err != nil {
				t.Fatal(err)
			}
			a, _ = e.store.GetAgent(e.ctx, a.ID)
			return a
		}
	}
	t.Fatal("agent missing")
	return server.Agent{}
}

var newTokenRe = regexp.MustCompile(`<pre id="newtok">(bzt_[A-Za-z0-9_-]+)</pre>`)

// jobsToken creates a token that may create jobs from templates.
func jobsToken(t *testing.T, c *client, role string) string {
	t.Helper()
	code, _, body := c.do("POST", "/account/tokens", url.Values{"name": {"fullzit " + role}, "role": {role}, "days": {"30"}, "create_jobs": {"on"}, "reauth_password": {c.pw}})
	m := newTokenRe.FindStringSubmatch(body)
	if code != 200 || m == nil {
		t.Fatalf("create %s token that creates jobs: %d", role, code)
	}
	return m[1]
}

func jobsFrom(t *testing.T, e *env, tpl int64) map[int64]server.Job {
	t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT id FROM jobs WHERE template_id=$1`, tpl)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]server.Job{}
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		j, err := e.store.GetJob(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		out[j.AgentID] = j
	}
	return out
}

// 0.79: FullZit creates jobs through the API, only from templates an
// administrator saved, only with a token that may, one per agent and
// template, at most 20 a day, and through four-eyes approval when it is on.
func TestJobTemplatesAPI(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	// A second administrator, existing before any request (approvals).
	for _, u := range []struct{ name, role string }{{"admin2", "admin"}, {"viewer1", "viewer"}, {"op1", "operator"}} {
		if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {u.name}, "role": {u.role},
			"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
			t.Fatalf("create %s: %s", u.name, loc)
		}
	}
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas-secret-target", Kind: "local", URL: t.TempDir()})
	src := enrollAs(t, e, "web1", "Debian GNU/Linux 12")
	lin2 := enrollAs(t, e, "web2", "Ubuntu 24.04.1 LTS")
	lin3 := enrollAs(t, e, "web3", "Debian GNU/Linux 12")
	win := enrollAs(t, e, "pc1", "Windows 11 Pro")
	job := server.Job{Kind: server.JobFiles, AgentID: src.ID, TargetID: target, Name: "data", Paths: []string{"/srv/data", "/etc"},
		Excludes: []string{"*.tmp"}, Schedule: "0 22 * * 1-5", Enabled: true,
		Options: server.JobOptions{LimitMBps: 50, CatchUp: true, MaxHours: 6}}
	job.Retention.KeepLast, job.Retention.KeepDaily, job.Retention.KeepMonthly = 5, 14, 12
	jobID, err := e.store.CreateJob(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	sysID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobSystem, AgentID: src.ID, TargetID: target, Name: "system", Schedule: "0 1 * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// A job with commands before or after the backup is never a template
	// (a stolen token would run them on any agent it picks).
	cmdID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: src.ID, TargetID: target, Name: "with commands", Paths: []string{"/srv"},
		Schedule: "0 2 * * *", Enabled: true, Options: server.JobOptions{PostCommand: "echo secret-after"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", "/jobs/"+itoa(cmdID)+"/template", url.Values{"name": {"cmd"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "err=") {
		t.Errorf("job with commands saved as a template: %s", loc)
	}
	if _, _, body := admin.do("GET", "/jobs/"+itoa(cmdID), nil); strings.Contains(body, "/template\"") {
		t.Error("Save as template offered for a job with commands")
	}
	// Save as template: administrators only, confirmed with the password.
	op := newClient(t, e)
	op.login("op1", "correct-horse-9")
	if code, _, _ := op.do("POST", "/jobs/"+itoa(jobID)+"/template", url.Values{"name": {"x"}, "reauth_password": {"correct-horse-9"}}); code != 403 {
		t.Errorf("operator saved a template: %d", code)
	}
	if code, _, _ := op.do("GET", "/job-templates", nil); code != 403 {
		t.Errorf("operator sees the templates: %d", code)
	}
	if _, loc, _ := admin.do("POST", "/jobs/"+itoa(jobID)+"/template", url.Values{"name": {"Linux data"}}); !strings.Contains(loc, "err=") {
		t.Errorf("template without the password: %s", loc)
	}
	for _, x := range []struct {
		id   int64
		name string
	}{{jobID, "Linux data"}, {sysID, "Linux system"}} {
		if _, loc, _ := admin.do("POST", "/jobs/"+itoa(x.id)+"/template", url.Values{"name": {x.name}, "description": {"standard " + x.name},
			"reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "/job-templates?msg=") {
			t.Fatalf("save template %s: %s", x.name, loc)
		}
	}
	tpls, _ := e.store.ListJobTemplates(ctx)
	if len(tpls) != 2 {
		t.Fatalf("templates: %+v", tpls)
	}
	tpl, sysTpl := tpls[0].ID, tpls[1].ID
	if tpls[0].Name != "Linux data" {
		tpl, sysTpl = sysTpl, tpl
	}
	if _, _, body := admin.do("GET", "/job-templates", nil); !strings.Contains(body, "Linux data") || !strings.Contains(body, "standard Linux system") {
		t.Error("templates page")
	}

	viewerTok := apiToken(t, admin, "viewer")
	plainTok := apiToken(t, admin, "operator")
	jobsTok := jobsToken(t, admin, "operator")

	// A viewer token or one of a non-administrator cannot get the right.
	if _, loc, _ := admin.do("POST", "/account/tokens", url.Values{"name": {"v"}, "role": {"viewer"}, "days": {"30"}, "create_jobs": {"on"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "err=") {
		t.Errorf("viewer token that creates jobs: %s", loc)
	}
	if _, loc, _ := op.do("POST", "/account/tokens", url.Values{"name": {"o"}, "role": {"operator"}, "days": {"30"}, "create_jobs": {"on"}, "reauth_password": {"correct-horse-9"}}); !strings.Contains(loc, "err=") {
		t.Errorf("operator gave a token the right: %s", loc)
	}
	if _, _, body := admin.do("GET", "/account", nil); strings.Count(body, "/create-jobs-off") != 1 {
		t.Error("the token list does not show the one token that creates jobs")
	}

	// The list: names and kinds only.
	code, body := apiCall(t, e, viewerTok, "GET", "/api/v1/job-templates")
	var list []map[string]any
	if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list) != 2 {
		t.Fatalf("job-templates: %d %s", code, body)
	}
	for _, x := range list {
		if len(x) != 4 || x["id"] == nil || x["name"] == nil || x["kind"] == nil || x["description"] == nil {
			t.Errorf("template fields: %v", x)
		}
	}
	for _, secret := range []string{"secret-after", "/srv/data", "nas-secret-target", "keep", "*.tmp", "target"} {
		if strings.Contains(body, secret) {
			t.Errorf("job-templates shows %q: %s", secret, body)
		}
	}

	// zit/info: jobs.create only for the token that may.
	hasFeature := func(tok string) bool {
		code, body := apiCall(t, e, tok, "GET", "/api/v1/zit/info")
		var info struct{ Features []string }
		if code != 200 || json.Unmarshal([]byte(body), &info) != nil {
			t.Fatalf("zit/info: %d %s", code, body)
		}
		for _, f := range info.Features {
			if f == "jobs.create" {
				return true
			}
		}
		return false
	}
	if !hasFeature(jobsTok) || hasFeature(plainTok) || hasFeature(viewerTok) {
		t.Error("jobs.create feature")
	}
	resp, _ := e.ts.Client().Get(e.ts.URL + "/api/v1/zit/info")
	var anon struct{ Features []string }
	json.NewDecoder(resp.Body).Decode(&anon)
	resp.Body.Close()
	if strings.Contains(strings.Join(anon.Features, ","), "jobs.create") {
		t.Error("jobs.create without a token")
	}

	req := func(tplID, agentID int64, name string) string {
		b, _ := json.Marshal(map[string]any{"template_id": tplID, "agent_id": agentID, "name": name})
		return string(b)
	}
	// Without the right: 403; a viewer: 403.
	if code, body := apiPost(t, e, plainTok, "/api/v1/jobs", req(tpl, lin2.ID, "web2 data")); code != 403 || !strings.Contains(body, "may not create jobs") {
		t.Errorf("token without the right: %d %s", code, body)
	}
	if code, _ := apiPost(t, e, viewerTok, "/api/v1/jobs", req(tpl, lin2.ID, "web2 data")); code != 403 {
		t.Errorf("viewer token: %d", code)
	}
	// Nothing but template, agent and name.
	if code, body := apiPost(t, e, jobsTok, "/api/v1/jobs", `{"template_id":`+itoa(tpl)+`,"agent_id":`+itoa(lin2.ID)+`,"name":"x","paths":["/"]}`); code != 400 {
		t.Errorf("extra field: %d %s", code, body)
	}
	if code, _ := apiPost(t, e, jobsTok, "/api/v1/jobs", req(9999, lin2.ID, "x")); code != 404 {
		t.Errorf("unknown template: %d", code)
	}
	if code, _ := apiPost(t, e, jobsTok, "/api/v1/jobs", req(tpl, 9999, "x")); code != 404 {
		t.Errorf("unknown agent: %d", code)
	}
	// The kind must suit the agent, as in the console's form.
	if code, body := apiPost(t, e, jobsTok, "/api/v1/jobs", req(sysTpl, win.ID, "pc1 system")); code != 400 || !strings.Contains(body, "not a Linux machine") {
		t.Errorf("Linux system template on Windows: %d %s", code, body)
	}

	// Created with exactly the template's settings.
	code, body = apiPostKey(t, e, jobsTok, "/api/v1/jobs", "k-1", req(tpl, lin2.ID, "web2 data"))
	var got struct {
		JobID      int64 `json:"job_id"`
		ApprovalID int64 `json:"approval_id"`
	}
	if code != 202 || json.Unmarshal([]byte(body), &got) != nil || got.JobID == 0 {
		t.Fatalf("create: %d %s", code, body)
	}
	made, _ := e.store.GetJob(ctx, got.JobID)
	orig, _ := e.store.GetJob(ctx, jobID)
	if made.AgentID != lin2.ID || made.Name != "web2 data" || made.Kind != orig.Kind || made.TargetID != orig.TargetID || !made.Enabled ||
		!reflect.DeepEqual(made.Paths, orig.Paths) || !reflect.DeepEqual(made.Excludes, orig.Excludes) || made.Schedule != orig.Schedule ||
		made.Retention != orig.Retention || !reflect.DeepEqual(made.Options, orig.Options) {
		t.Errorf("job from template:\n%+v\nsource:\n%+v", made, orig)
	}
	// The same key again: the first answer, no second job.
	if code, body := apiPostKey(t, e, jobsTok, "/api/v1/jobs", "k-1", req(tpl, lin2.ID, "web2 data")); code != 202 || !strings.Contains(body, `"job_id":`+itoa(got.JobID)) {
		t.Errorf("repeated request: %d %s", code, body)
	}
	if code, _ := apiPostKey(t, e, jobsTok, "/api/v1/jobs", "k-1", req(tpl, lin2.ID, "other name")); code != 409 {
		t.Errorf("key used for another request: %d", code)
	}
	// One job per agent and template.
	if code, body := apiPostKey(t, e, jobsTok, "/api/v1/jobs", "k-2", req(tpl, lin2.ID, "web2 again")); code != 409 || !strings.Contains(body, "already has a job") {
		t.Errorf("second job from the template: %d %s", code, body)
	}
	if n := len(jobsFrom(t, e, tpl)); n != 1 {
		t.Errorf("%d jobs from the template", n)
	}

	// Four-eyes: the job waits for a second administrator.
	if err := e.store.SetSetting(ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	code, body = apiPostKey(t, e, jobsTok, "/api/v1/jobs", "k-3", req(tpl, lin3.ID, "web3 data"))
	got.JobID, got.ApprovalID = 0, 0
	if code != 202 || json.Unmarshal([]byte(body), &got) != nil || got.ApprovalID == 0 || got.JobID != 0 {
		t.Fatalf("with four-eyes: %d %s", code, body)
	}
	if _, ok := jobsFrom(t, e, tpl)[lin3.ID]; ok {
		t.Fatal("job created before the approval")
	}
	if code, _ := apiPost(t, e, jobsTok, "/api/v1/jobs", req(tpl, lin3.ID, "web3 again")); code != 409 {
		t.Errorf("second request while one waits: %d", code)
	}
	// The token's owner cannot approve it.
	if _, loc, _ := admin.do("POST", "/approvals/"+itoa(got.ApprovalID)+"/approve", url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("owner approved their token's request: %s", loc)
	}
	admin2 := newClient(t, e)
	admin2.login("admin2", "correct-horse-9")
	if _, loc, _ := admin2.do("POST", "/approvals/"+itoa(got.ApprovalID)+"/approve", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve: %s", loc)
	}
	j3, ok := jobsFrom(t, e, tpl)[lin3.ID]
	if !ok || j3.Name != "web3 data" || j3.Schedule != orig.Schedule {
		t.Fatalf("job after the approval: %+v", j3)
	}
	if code, body := apiPostKey(t, e, jobsTok, "/api/v1/jobs", "k-3", req(tpl, lin3.ID, "web3 data")); code != 202 || !strings.Contains(body, `"job_id":`+itoa(j3.ID)) {
		t.Errorf("repeated request after the approval: %d %s", code, body)
	}
	if err := e.store.SetSetting(ctx, "four_eyes", false); err != nil {
		t.Fatal(err)
	}

	// At most 20 a day per token.
	var tokID int64
	if err := e.pool.QueryRow(ctx, `SELECT id FROM api_tokens WHERE name='fullzit operator'`).Scan(&tokID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO api_job_requests(token_id, template_id, agent_id, name) SELECT $1, 0, 0, 'x' FROM generate_series(1, 18)`, tokID); err != nil {
		t.Fatal(err)
	}
	if code, body := apiPost(t, e, jobsTok, "/api/v1/jobs", req(sysTpl, lin2.ID, "web2 system")); code != 429 {
		t.Errorf("21st job of the day: %d %s", code, body)
	}

	// Every call is in the audit log, refused ones too.
	var n int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='api.job_create' AND detail LIKE '%refused%'`).Scan(&n)
	var ok2 int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='api.job_create' AND detail LIKE '%: job %' AND username LIKE 'admin (token %'`).Scan(&ok2)
	if n < 5 || ok2 < 1 {
		t.Errorf("audit: %d refused, %d created", n, ok2)
	}

	// Stopping the right: 403 again, and the feature is gone.
	toks, _ := e.store.ListAPITokens(ctx, 0)
	for _, x := range toks {
		if x.CreateJobs {
			if _, loc, _ := admin.do("POST", "/account/tokens/"+itoa(x.ID)+"/create-jobs-off", url.Values{}); !strings.Contains(loc, "msg=") {
				t.Fatalf("stop: %s", loc)
			}
		}
	}
	if hasFeature(jobsTok) {
		t.Error("jobs.create after stopping")
	}
	if code, _ := apiPost(t, e, jobsTok, "/api/v1/jobs", req(sysTpl, lin2.ID, "web2 system")); code != 403 {
		t.Errorf("after stopping: %d", code)
	}

	// Deleting a template keeps its jobs.
	if _, loc, _ := admin.do("POST", "/job-templates/"+itoa(tpl)+"/delete", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("delete template: %s", loc)
	}
	if _, err := e.store.GetJob(ctx, made.ID); err != nil {
		t.Errorf("job gone with its template: %v", err)
	}
	var audits int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action IN ('job_template.create','job_template.delete')`).Scan(&audits)
	if audits != 3 {
		t.Errorf("template audit entries: %d", audits)
	}
}

// 0.79 review: names without invisible format characters, the existing
// job's id on 409, refused calls audited with what they asked for, and the
// right to create jobs only while the token's owner is an administrator.
func TestJobTemplatesAPIReview(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"boss"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create boss: %s", loc)
	}
	boss := newClient(t, e)
	boss.login("boss", "correct-horse-9")
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "t", Kind: "local", URL: t.TempDir()})
	src := enrollAs(t, e, "web1", "Debian GNU/Linux 12")
	lin2 := enrollAs(t, e, "web2", "Debian GNU/Linux 12")
	jobID, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: src.ID, TargetID: target, Name: "data", Paths: []string{"/srv"},
		Schedule: "0 22 * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", "/jobs/"+itoa(jobID)+"/template", url.Values{"name": {"Linux data"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save template: %s", loc)
	}
	tpls, _ := e.store.ListJobTemplates(ctx)
	tpl := tpls[0].ID
	tok := jobsToken(t, boss, "operator")
	plain := apiToken(t, admin, "operator")
	req := func(name string) string {
		b, _ := json.Marshal(map[string]any{"template_id": tpl, "agent_id": lin2.ID, "name": name})
		return string(b)
	}

	// U+202E (right-to-left override) would make the approver read another
	// name.
	if code, body := apiPost(t, e, tok, "/api/v1/jobs", req("web2 "+string(rune(0x202e))+"atad")); code != 400 {
		t.Errorf("name with U+202E: %d %s", code, body)
	}
	if code, body := apiPost(t, e, tok, "/api/v1/jobs", req("web2"+string(rune(0x200b))+"data")); code != 400 {
		t.Errorf("name with U+200B: %d %s", code, body)
	}

	// A refused call is audited with its template and agent.
	if code, _ := apiPost(t, e, plain, "/api/v1/jobs", req("web2 data")); code != 403 {
		t.Errorf("token without the right: %d", code)
	}
	var n int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='api.job_create' AND detail LIKE $1`,
		"template "+itoa(tpl)+", agent "+itoa(lin2.ID)+", name \"web2 data\": refused%").Scan(&n)
	if n != 1 {
		t.Errorf("refused call audited without what it asked for: %d", n)
	}

	// 409 carries the job that already exists.
	code, body := apiPost(t, e, tok, "/api/v1/jobs", req("web2 data"))
	var got struct {
		JobID int64 `json:"job_id"`
	}
	if code != 202 || json.Unmarshal([]byte(body), &got) != nil || got.JobID == 0 {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, body := apiPost(t, e, tok, "/api/v1/jobs", req("web2 again")); code != 409 || !strings.Contains(body, `"job_id":`+itoa(got.JobID)) {
		t.Errorf("409 without the existing job: %d %s", code, body)
	}

	// Approved after the owner must use 2FA but has not set it up: the
	// approval fails and creates nothing, as the API refuses the token now.
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"op1"}, "role": {"operator"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create op1: %s", loc)
	}
	lin3 := enrollAs(t, e, "web3", "Debian GNU/Linux 12")
	if err := e.store.SetSetting(ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	b3, _ := json.Marshal(map[string]any{"template_id": tpl, "agent_id": lin3.ID, "name": "web3 data"})
	var wait struct {
		ApprovalID int64 `json:"approval_id"`
	}
	if code, body := apiPost(t, e, tok, "/api/v1/jobs", string(b3)); code != 202 || json.Unmarshal([]byte(body), &wait) != nil || wait.ApprovalID == 0 {
		t.Fatalf("request with four-eyes: %d %s", code, body)
	}
	if _, loc, _ := admin.do("POST", "/settings/sessions", url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"0"}, "require_2fa": {"admins"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("2FA policy: %s", loc)
	}
	op := newClient(t, e)
	op.login("op1", "correct-horse-9")
	if _, loc, _ := op.do("POST", "/approvals/"+itoa(wait.ApprovalID)+"/approve", url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("approved for an owner without the required 2FA: %s", loc)
	}
	if _, ok := jobsFrom(t, e, tpl)[lin3.ID]; ok {
		t.Error("job created for an owner without the required 2FA")
	}
	var status string
	e.pool.QueryRow(ctx, `SELECT status FROM approvals WHERE id=$1`, wait.ApprovalID).Scan(&status)
	if status != "failed" {
		t.Errorf("approval status: %q", status)
	}

	// The owner is demoted to operator: the token's right ends with it.
	if _, err := e.pool.Exec(ctx, `UPDATE users SET role='operator' WHERE username='boss'`); err != nil {
		t.Fatal(err)
	}
	if code, body := apiPost(t, e, tok, "/api/v1/jobs", req("web2 data")); code != 403 || !strings.Contains(body, "may not create jobs") {
		t.Errorf("token of a demoted owner: %d %s", code, body)
	}
	code, body = apiCall(t, e, tok, "GET", "/api/v1/zit/info")
	if code != 200 || strings.Contains(body, "jobs.create") {
		t.Errorf("zit/info of a demoted owner's token: %d %s", code, body)
	}
}
