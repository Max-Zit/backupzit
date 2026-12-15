package server_test

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// #182: a message that fails on every run is ignored from the run page;
// later runs skip it without a warning and say once how many items they
// skipped. Only users who may change jobs ignore items, only items a run of
// the job reported, at most 1000 per job; the edit page lists them
// (escaped) and removes them; every change is audited.
func TestM365IgnoreItem(t *testing.T) {
	downloads := fakeTenant(t, "User.Read.All", "Mail.Read", "Files.Read.All")
	fakeBrokenMessage = "a2"
	t.Cleanup(func() { fakeBrokenMessage = "" })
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
	form := url.Values{"name": {"Office 365"}, "kind": {"m365"}, "agent_id": {fmt.Sprint(agents[0].ID)}, "target_id": {fmt.Sprint(target)},
		"m365_form": {"1"}, "m365_tenant": {testTenant}, "m365_client": {testClient}, "m365_secret": {"app-secret-value"},
		"m365_mail": {"on"}, "m365_onedrive": {"on"}, "m365_users": {"ana@contoso.test"}, "sched_kind": {"manual"}, "keep_last": {"5"}}
	_, loc, _ := admin.do("POST", "/jobs", form)
	var id int64
	if _, err := fmt.Sscanf(strings.TrimPrefix(loc, "/jobs/"), "%d", &id); err != nil {
		t.Fatalf("create: %s", loc)
	}

	// The first backup warns about the damaged message and names its path.
	rid, _ := e.store.QueueBackup(ctx, id, "manual")
	runAgent(t, ag)
	run, _ := e.store.GetRun(ctx, rid)
	var d api.M365Details
	_ = json.Unmarshal(run.Details, &d)
	if run.Status != api.StatusWarning || len(d.ItemErrors) != 1 || len(run.Errors) != 1 || !strings.HasPrefix(run.Errors[0], d.ItemErrors[0]+": ") {
		t.Fatalf("first backup: %s %q %v %+v", run.Status, run.Message, run.Errors, d)
	}
	item := d.ItemErrors[0]
	if !strings.HasPrefix(item, "ana@contoso.test/Mail/Inbox/") || !strings.Contains(item, "Invoice 7_2026") {
		t.Fatalf("item path %q", item)
	}
	_, _, page := admin.do("GET", fmt.Sprintf("/runs/%d", rid), nil)
	if !strings.Contains(page, fmt.Sprintf(`action="/runs/%d/m365-ignore"`, rid)) || !strings.Contains(html.UnescapeString(page), `value="`+item+`"`) {
		t.Fatal("the run page offers no ignore action")
	}

	// A viewer cannot ignore it, nor a request from another site.
	e.store.CreateUser(ctx, server.User{Username: "v1", DisplayName: "V", Role: "viewer"}, "viewer-pass-123")
	v := newClient(t, e)
	v.login("v1", "viewer-pass-123")
	if _, _, p := v.do("GET", fmt.Sprintf("/runs/%d", rid), nil); strings.Contains(p, "m365-ignore") {
		t.Error("a viewer is offered the ignore action")
	}
	if code, _, _ := v.do("POST", fmt.Sprintf("/runs/%d/m365-ignore", rid), url.Values{"item": {item}}); code == 303 || code == 200 {
		t.Errorf("a viewer could ignore an item: %d", code)
	}
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/runs/%d/m365-ignore", e.ts.URL, rid), strings.NewReader(url.Values{"item": {item}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	if resp, err := admin.c.Do(req); err != nil || resp.StatusCode == http.StatusSeeOther {
		t.Errorf("a cross-site request was taken: %v", err)
	} else {
		resp.Body.Close()
	}
	// Only items the run reported.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/m365-ignore", rid), url.Values{"item": {"ana@contoso.test/OneDrive/plan.xlsx"}}); !strings.Contains(loc, "err=") {
		t.Errorf("an item the run did not report was ignored: %s", loc)
	}
	count := func() (n int) {
		e.pool.QueryRow(ctx, `SELECT count(*) FROM m365_ignored WHERE job_id=$1`, id).Scan(&n)
		return n
	}
	if n := count(); n != 0 {
		t.Fatalf("%d items ignored before the admin's request", n)
	}

	// With four-eyes approval on, a second user approves it.
	if err := e.store.SetSetting(ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/m365-ignore", rid), url.Values{"item": {item}}); !strings.Contains(loc, "msg=Waiting+for+approval") || count() != 0 {
		t.Errorf("four-eyes: %s, %d ignored", loc, count())
	}
	var pending int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE action='job.m365_ignore' AND status='pending' AND object_id=$1`, id).Scan(&pending)
	if pending != 1 {
		t.Errorf("%d approval requests", pending)
	}
	e.store.SetSetting(ctx, "four_eyes", false)

	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/m365-ignore", rid), url.Values{"item": {item}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("ignore: %s", loc)
	}
	var audited int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='job.m365_ignore' AND detail LIKE '%Invoice 7_2026%'`).Scan(&audited)
	if count() != 1 || audited != 1 {
		t.Fatalf("%d ignored, %d audited", count(), audited)
	}
	if _, _, p := admin.do("GET", fmt.Sprintf("/runs/%d", rid), nil); !strings.Contains(p, "ignored on later runs") {
		t.Error("the run page does not mark the item ignored")
	}

	// The next backup gets the list, skips the message and says so once.
	before := downloads.Load()
	rid2, _ := e.store.QueueBackup(ctx, id, "manual")
	ar, err := e.srv.APIRun(ctx, rid2)
	if err != nil || ar.M365 == nil || strings.Join(ar.M365.Ignore, "|") != strings.ToLower(item) {
		t.Fatalf("agent gets %v %+v", err, ar.M365)
	}
	runAgent(t, ag)
	run2, _ := e.store.GetRun(ctx, rid2)
	if run2.Status != api.StatusSuccess || len(run2.Errors) != 0 || !strings.Contains(run2.Message, "1 item skipped as ignored") {
		t.Fatalf("second backup: %s %q %v", run2.Status, run2.Message, run2.Errors)
	}
	if downloads.Load() != before {
		t.Errorf("the second backup downloaded %d items", downloads.Load()-before)
	}

	// The edit page lists it, escaped, and removes it.
	if _, err := e.pool.Exec(ctx, `INSERT INTO m365_ignored(job_id, item_key, label, added_by) VALUES($1, 'x/<script>', 'x/<script>alert(1)</script>', 'admin')`, id); err != nil {
		t.Fatal(err)
	}
	_, _, edit := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", id), nil)
	if !strings.Contains(html.UnescapeString(edit), item) || strings.Contains(edit, "<script>alert(1)") || !strings.Contains(edit, "m365-ignore-remove") {
		t.Error("the edit page does not list the ignored items (escaped)")
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/m365-ignore-remove", id), url.Values{"item": {strings.ToLower(item)}}); !strings.Contains(loc, "msg=") || count() != 1 {
		t.Fatalf("remove: %s, %d left", loc, count())
	}
	e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='job.m365_unignore'`).Scan(&audited)
	if audited != 1 {
		t.Errorf("%d removals audited", audited)
	}

	// At most 1000 items per job.
	if _, err := e.pool.Exec(ctx, `INSERT INTO m365_ignored(job_id, item_key) SELECT $1, 'x/' || g FROM generate_series(2, 1000) g`, id); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/m365-ignore", rid), url.Values{"item": {item}}); !strings.Contains(loc, "err=") || count() != 1000 {
		t.Errorf("past the limit: %s, %d", loc, count())
	}
	// Deleting the job deletes its list.
	if _, err := e.pool.Exec(ctx, `DELETE FROM jobs WHERE id=$1`, id); err == nil && count() != 0 {
		t.Errorf("%d entries left after the job", count())
	}
}
