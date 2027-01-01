package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// The app of a Microsoft 365 backup must only read. A new job and another app
// are refused with more; a job that has such an app already goes on, and the
// run warns once.
func TestM365AppThatMayWrite(t *testing.T) {
	roles := []string{"User.Read.All", "Mail.ReadWrite", "Files.Read.All", "Directory.Read.All"}
	fakeTenant(t, roles...)
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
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
	form := func(client string) url.Values {
		return url.Values{"name": {"Office 365"}, "kind": {"m365"}, "agent_id": {fmt.Sprint(agents[0].ID)}, "target_id": {fmt.Sprint(target)},
			"m365_form": {"1"}, "m365_tenant": {testTenant}, "m365_client": {client}, "m365_secret": {"app-secret-value"},
			"m365_mail": {"on"}, "m365_onedrive": {"on"}, "m365_users": {"ana@contoso.test"}, "sched_kind": {"manual"}, "keep_last": {"5"}}
	}
	post := func(path, client string) string {
		_, loc, _ := admin.do("POST", path, form(client))
		msg, _ := url.QueryUnescape(loc)
		return msg
	}
	refused := func(msg string) bool {
		return strings.Contains(msg, "err=") && strings.Contains(msg, "more in Microsoft 365 than read: Microsoft Graph: Mail.ReadWrite.") && strings.Contains(msg, "Revoke admin consent") && !strings.Contains(msg, "Roles & admins")
	}
	if msg := post("/jobs", testClient); !refused(msg) || !strings.Contains(msg, `consent": Mail.Read.`) {
		t.Fatalf("a new job: %s", msg)
	}
	var d map[string]any
	_, _, body := admin.do("POST", "/jobs/m365-directory", form(testClient))
	if json.Unmarshal([]byte(body), &d) != nil || !strings.Contains(fmt.Sprint(d["rights_error"]), "Mail.ReadWrite") {
		t.Errorf("the list of accounts says nothing: %s", body)
	}

	// The job is older than the permission.
	copy(roles[1:], []string{"Mail.Read"})
	if msg := post("/jobs", testClient); !strings.Contains(msg, "msg=Job created") {
		t.Fatalf("create: %s", msg)
	}
	id := e.val(t, `SELECT max(id)::text FROM jobs`)
	backup := func() server.Run {
		t.Helper()
		var n int64
		fmt.Sscan(id, &n)
		rid, err := e.store.QueueBackup(ctx, n, "manual")
		if err != nil {
			t.Fatal(err)
		}
		runAgent(t, ag)
		e.srv.WaitCleanups()
		run, _ := e.store.GetRun(ctx, rid)
		return run
	}
	shown := func() bool {
		_, _, job := admin.do("GET", "/jobs/"+id, nil)
		_, _, dash := admin.do("GET", "/", nil)
		a, b := strings.Contains(job, `id="m365-rights"`), strings.Contains(dash, "may do more than read")
		if a != b {
			t.Errorf("job page %v, dashboard %v", a, b)
		}
		return a
	}
	if run := backup(); run.Status != api.StatusSuccess || shown() {
		t.Fatalf("an app that only reads: %s %q", run.Status, run.Message)
	}
	copy(roles[1:], []string{"Mail.ReadWrite"})
	if run := backup(); run.Status != api.StatusWarning || !strings.Contains(run.Message, "Mail.ReadWrite") || run.SnapshotID == "" || !shown() {
		t.Errorf("the first backup after it: %s %q", run.Status, run.Message)
	}
	if run := backup(); run.Status != api.StatusSuccess || !strings.Contains(run.Message, "Mail.ReadWrite") || !shown() {
		t.Errorf("the second one: %s %q", run.Status, run.Message)
	}
	copy(roles[3:], []string{"Mail.Send"})
	if run := backup(); run.Status != api.StatusWarning {
		t.Errorf("one more permission: %s %q", run.Status, run.Message)
	}
	copy(roles[3:], []string{"Directory.Read.All"})
	if msg := post("/jobs/"+id+"/edit", testClient); !strings.Contains(msg, "msg=Job saved") || !strings.Contains(msg, "Mail.ReadWrite") {
		t.Errorf("saving the job with the same app: %s", msg)
	}
	if msg := post("/jobs/"+id+"/edit", "11111111-2222-4333-8444-555555555555"); !refused(msg) {
		t.Errorf("another app: %s", msg)
	}
	copy(roles[1:], []string{"Mail.Read"})
	if run := backup(); run.Status != api.StatusSuccess || shown() {
		t.Errorf("after the permission is gone: %s %q", run.Status, run.Message)
	}

	// Another API and a directory role; an API that gives no answer later does
	// not take back what it said.
	defer clear(fakeAPIs)
	fakeAPIs[fakeExchange] = map[string]any{"roles": []string{"full_access_as_app"}, "wids": []string{"29232cdf-9323-42fd-ade2-1d097af3e4de"}}
	if msg := post("/jobs", testClient); !strings.Contains(msg, "read: Directory role: Exchange Administrator, Office 365 Exchange Online: full_access_as_app.") ||
		!strings.Contains(msg, "API permissions") || !strings.Contains(msg, "Roles & admins") {
		t.Errorf("a new job with an app that may change mailboxes: %s", msg)
	}
	if run := backup(); run.Status != api.StatusWarning || !strings.Contains(run.Message, "full_access_as_app") || !shown() {
		t.Errorf("Exchange: %s %q", run.Status, run.Message)
	}
	fakeAPIs[fakeExchange] = nil
	if run := backup(); run.Status != api.StatusSuccess || !shown() {
		t.Errorf("Exchange gives no answer: %s %q", run.Status, run.Message)
	}
	if got := e.val(t, `SELECT rights::text FROM m365_rights`); got != `{"Office 365 Exchange Online: full_access_as_app"}` {
		t.Errorf("kept: %s", got)
	}
	if msg := post("/jobs", testClient); !strings.Contains(msg, "msg=Job created") || !strings.Contains(msg, "could not be asked: Office 365 Exchange Online.") {
		t.Errorf("saved without an answer of Exchange: %s", msg)
	}
	clear(fakeAPIs)
	if run := backup(); run.Status != api.StatusSuccess || shown() {
		t.Errorf("all gone: %s %q", run.Status, run.Message)
	}

	// An agent that does not look: the console asks itself.
	copy(roles[1:], []string{"Mail.ReadWrite"})
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET details = details - 'm365_app' - 'm365_extra_rights' - 'm365_unasked_apis'`); err != nil {
		t.Fatal(err)
	}
	var last int64
	fmt.Sscan(e.val(t, `SELECT max(id)::text FROM runs WHERE kind='backup'`), &last)
	e.srv.M365RightsAfter(ctx, last)
	e.srv.WaitCleanups()
	if !shown() {
		t.Error("nothing is said with an older agent")
	}
	if e.val(t, `SELECT told::text FROM m365_rights`) != "{}" {
		t.Error("counts as told although no run warned")
	}
}

// The permission came between the request for another app and its approval.
func TestM365AppApprovedLater(t *testing.T) {
	roles := []string{"User.Read.All", "Mail.Send"}
	fakeTenant(t, roles...)
	e := setup(t)
	payload := `{"held":["m365_app"],"before":{"m365_app":{"tenant":"` + testTenant + `","client":"a"}},"after":{"m365_app":{"tenant":"` + testTenant + `","client":"b"}},"m365_secret":"app-secret-value"}`
	if err := e.srv.M365AppRefusal(e.ctx, payload); err == nil || !strings.Contains(err.Error(), "Mail.Send") {
		t.Errorf("approved: %v", err)
	}
	copy(roles[1:], []string{"Mail.Read"})
	if err := e.srv.M365AppRefusal(e.ctx, payload); err != nil {
		t.Errorf("an app that only reads: %v", err)
	}
	defer clear(fakeAPIs)
	fakeAPIs[fakeSharePoint] = map[string]any{"roles": []string{"Sites.FullControl.All"}}
	if err := e.srv.M365AppRefusal(e.ctx, payload); err == nil || !strings.Contains(err.Error(), "SharePoint: Sites.FullControl.All") {
		t.Errorf("approved with full control of SharePoint: %v", err)
	}
}
