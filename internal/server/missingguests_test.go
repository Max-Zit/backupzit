package server_test

import (
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// #107: a VM that drops out of a VM backup job is reported once: the run
// becomes a warning and names it, the dashboard lists it until someone
// confirms, and the next backup compares with this one.
func TestMissingGuests(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	var jobID int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO jobs (name, agent_id, target_id, kind, paths, schedule) VALUES ('Hyper-V VMs', $1, $2, 'vm', '{*}', 'manual') RETURNING id`,
		agents[0].ID, targetID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int{"dc1": 100, "sql1": 101, "web1": 102}
	run := func(status string, names []string, errs []string, ago int) int64 {
		var parts []string
		for _, n := range names {
			parts = append(parts, fmt.Sprintf(`{"vmid":%d,"type":"vm","name":%q,"size":100}`, ids[n], n))
		}
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs (agent_id, job_id, kind, trigger, status, target_id, repo_url, snapshot_id, details, errors, message, queued_at, started_at, finished_at)
			VALUES ($1, $2, 'vm-backup', 'manual', $3, $4, 'r', 'snap', $5, $6, 'Backed up', now()-make_interval(mins => $7), now()-make_interval(mins => $7), now()-make_interval(mins => $7))
			RETURNING id`, agents[0].ID, jobID, status, targetID, `{"guests":[`+strings.Join(parts, ",")+`]}`, errs, ago).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := e.store.NoteMissingGuestsForTest(ctx, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := run("success", []string{"dc1", "sql1", "web1"}, []string{}, 50)
	if r, _ := e.store.GetRun(ctx, first); r.Status != "success" {
		t.Fatalf("the first backup has nothing to compare with: %s %q", r.Status, r.Message)
	}
	// sql1 fails (its error is reported), web1 is gone.
	second := run("success", []string{"dc1"}, []string{"sql1: checkpoint failed"}, 40)
	r, _ := e.store.GetRun(ctx, second)
	if r.Status != "warning" || !strings.Contains(r.Message, "VMs missing compared with the previous backup: web1") || strings.Contains(r.Message, "sql1,") {
		t.Fatalf("second backup: %s %q", r.Status, r.Message)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, dash := admin.do("GET", "/", nil)
	if !strings.Contains(html.UnescapeString(dash), "VMs missing compared with the previous backup: web1") || !strings.Contains(dash, fmt.Sprintf(`action="/runs/%d/missing-ack"`, second)) {
		t.Fatal("the dashboard does not list the missing VM with its confirm button")
	}
	// 0.70 review L1: one more backup before anyone confirms. It does not
	// warn again, but web1 stays on the dashboard (on the newer run).
	between := run("success", []string{"dc1", "sql1"}, []string{}, 35)
	if r, _ := e.store.GetRun(ctx, between); r.Status != "success" || strings.Contains(r.Message, "missing") {
		t.Errorf("the backup after the warning warns again: %s %q", r.Status, r.Message)
	}
	if _, _, dash = admin.do("GET", "/", nil); !strings.Contains(html.UnescapeString(dash), "web1") || !strings.Contains(dash, fmt.Sprintf(`action="/runs/%d/missing-ack"`, between)) {
		t.Fatal("the unconfirmed missing VM left the dashboard after one more backup")
	}
	second = between
	// Confirmed on purpose: gone from the dashboard.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/missing-ack", second), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("confirm: %s", loc)
	}
	if _, _, dash = admin.do("GET", "/", nil); strings.Contains(dash, "missing-ack") {
		t.Error("the confirmed missing VM is still listed")
	}
	// The next backup compares with the second one: no new warning for web1.
	third := run("success", []string{"dc1", "sql1"}, []string{}, 30)
	if r, _ := e.store.GetRun(ctx, third); r.Status != "success" || strings.Contains(r.Message, "missing") {
		t.Errorf("third backup warns again: %s %q", r.Status, r.Message)
	}
	// A viewer cannot confirm.
	e.store.CreateUser(ctx, server.User{Username: "v1", DisplayName: "V", Role: "viewer"}, "viewer-pass-123")
	v := newClient(t, e)
	v.login("v1", "viewer-pass-123")
	if code, _, _ := v.do("POST", fmt.Sprintf("/runs/%d/missing-ack", second), url.Values{}); code == 303 || code == 200 {
		t.Errorf("a viewer could confirm: %d", code)
	}
}

// #107: reports list the VMs of VM backups: one CSV line per VM and run,
// and each job's VMs with size and consistency in the text and the PDF.
func TestReportVMs(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	var jobID int64
	e.pool.QueryRow(ctx, `INSERT INTO jobs (name, agent_id, target_id, kind, paths, schedule) VALUES ('Proxmox VMs', $1, $2, 'vm', '{*}', 'manual') RETURNING id`,
		agents[0].ID, targetID).Scan(&jobID)
	for i, d := range []string{
		`{"guests":[{"vmid":100,"type":"qemu","name":"dc1","consistency":"application-consistent","disks":2,"size":1073741824,"stored":1000},{"vmid":101,"type":"lxc","name":"web","consistency":"crash-consistent (no guest agent)","disks":1,"size":2147483648,"stored":2000}]}`,
		`{"guests":[{"vmid":100,"type":"qemu","name":"dc1","consistency":"application-consistent","disks":2,"size":1073741824,"stored":500}]}`,
	} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs (agent_id, job_id, job_name, kind, trigger, status, target_id, repo_url, snapshot_id, details, message, queued_at, started_at, finished_at)
			VALUES ($1, $2, 'Proxmox VMs', 'vm-backup', 'manual', 'success', $3, 'r', 'snap', $4, 'ok', now()-make_interval(hours => $5), now()-make_interval(hours => $5), now()-make_interval(hours => $5))`,
			agents[0].ID, jobID, targetID, d, 5-i); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := server.ResolvePeriod("last7", "", "", time.Now())
	rep, err := e.store.BuildReport(ctx, p, server.ReportFilter{})
	if err != nil {
		t.Fatal(err)
	}
	csv := string(rep.VMCSV())
	if strings.Count(csv, "\n") != 4 || !strings.Contains(csv, ",dc1,qemu,2,1073741824,1000,application-consistent") || !strings.Contains(csv, ",web,lxc,1,2147483648,2000,crash-consistent") {
		t.Errorf("VM CSV:\n%s", csv)
	}
	text := rep.ReportTextForTest()
	if !strings.Contains(text, "VM dc1: 1.0 GiB, application-consistent") || strings.Contains(text, "VM web:") {
		t.Errorf("the text does not list the job's VMs of its newest backup:\n%s", text)
	}
	if b, err := rep.ReportPDFForTest(); err != nil || len(b) < 1000 {
		t.Errorf("PDF: %d bytes, %v", len(b), err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, page := admin.do("GET", "/reports?period=last7", nil); !strings.Contains(page, "vms=1") {
		t.Error("the reports page has no CSV per VM link")
	}
	if code, _, body := admin.do("GET", "/reports/csv?period=last7&vms=1", nil); code != 200 || !strings.Contains(body, "vm,guest_type") {
		t.Errorf("CSV per VM download: %d", code)
	}
}
