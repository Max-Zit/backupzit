package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// #107 follow-up: a job can attach the report of each run (PDF and CSV) to
// the run's email. Off by default; the job form switches it; a PDF that
// cannot be made does not stop the email.
func TestRunEmailAttachesRunReport(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	smtpSrv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtpSrv.Close()
	host, port, _ := net.SplitHostPort(smtpSrv.Addr)
	p, _ := strconv.Atoi(port)
	if err := e.store.SetSetting(ctx, "email", server.EmailSettings{Enabled: true, Host: host, Port: p, Security: "none",
		From: "backup@example.com", To: []string{"it@example.com"}, OnFailure: true}); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, _ := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	ag := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	ag.VSS = false
	agents, _ := e.store.ListAgents(ctx)
	targetID, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	missing := filepath.Join(t.TempDir(), "missing")
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: targetID, Name: "broken", Paths: []string{missing}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if j, _ := e.store.GetJob(ctx, jobID); j.Options.AttachReport {
		t.Fatal("on by default")
	}
	n := server.NewNotifier(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "https://backup.example" })
	failRun := func() (int64, testutil.Mail) {
		t.Helper()
		before := len(smtpSrv.Messages())
		id, _ := e.store.QueueBackup(ctx, jobID, "manual")
		runAgent(t, ag)
		n.Pass(ctx, time.Date(2026, 10, 2, 10, 0, 0, 0, time.Local))
		msgs := smtpSrv.Messages()
		if len(msgs) != before+1 || !strings.Contains(msgs[len(msgs)-1].Data, `FAILED Backup "broken"`) {
			t.Fatalf("run %d: %d new emails", id, len(msgs)-before)
		}
		return id, msgs[len(msgs)-1]
	}

	// Off: a plain text email.
	if _, m := failRun(); strings.Contains(m.Data, "multipart/mixed") || strings.Contains(m.Data, "filename=") {
		t.Errorf("attachments without the option:\n%s", m.Data)
	}

	// The form switches it on, and the edit page shows it.
	edit := func(form url.Values) {
		t.Helper()
		form.Set("name", "broken")
		form.Set("paths", missing)
		form.Set("sched_kind", "manual")
		form.Set("keep_last", "5")
		form.Set("reauth_password", "admin-pass-123") // shorter than the stored retention (0.78 S3)
		if _, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), form); !strings.Contains(loc, "msg=") {
			t.Fatalf("edit: %s", loc)
		}
	}
	edit(url.Values{"attach_report": {"on"}})
	if j, _ := e.store.GetJob(ctx, jobID); !j.Options.AttachReport {
		t.Fatal("option not stored")
	}
	if _, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil); !strings.Contains(page, `name="attach_report" checked`) {
		t.Error("edit form does not show the option as on")
	}
	id, m := failRun()
	for _, want := range []string{"multipart/mixed", fmt.Sprintf(`filename="backupzit-run-%d.pdf"`, id), fmt.Sprintf(`filename="backupzit-run-%d.csv"`, id), "X-BackupZit-Run: " + strconv.FormatInt(id, 10)} {
		if !strings.Contains(m.Data, want) {
			t.Errorf("no %q in the email with the option", want)
		}
	}
	if strings.Contains(m.Data, "-vms.csv") {
		t.Error("a files backup has a VM CSV")
	}

	// A PDF that fails: the email still goes out, with the CSV.
	restore := server.FailRunReportPDF()
	id, m = failRun()
	restore()
	if strings.Contains(m.Data, ".pdf") || !strings.Contains(m.Data, fmt.Sprintf(`filename="backupzit-run-%d.csv"`, id)) {
		t.Errorf("email with a failing PDF:\n%s", m.Data)
	}

	// Switched off again by a form without the box.
	edit(url.Values{})
	if j, _ := e.store.GetJob(ctx, jobID); j.Options.AttachReport {
		t.Fatal("option not cleared")
	}
	if _, m := failRun(); strings.Contains(m.Data, "filename=") {
		t.Error("attachments after the option was switched off")
	}
}
