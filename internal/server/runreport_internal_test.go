package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// #107 follow-up: the report of one VM backup run, as attached to its
// email: the PDF, the CSV of the run and the CSV of its guests.
func TestRunReportAttachments(t *testing.T) {
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	det, _ := json.Marshal(vmBackupDetails{Guests: []vmGuestSummary{
		{VMID: 101, Type: "qemu", Name: "web01", Size: 32 << 30, Stored: 1 << 30, Consistency: "application-consistent (guest agent)"},
		{Name: "SQL01", Size: 100 << 30, Stored: 2 << 30, Consistency: "crash-consistent"},
	}})
	start := time.Date(2026, 12, 14, 22, 0, 0, 0, time.Local)
	end := start.Add(40 * time.Minute)
	job, jobID := "VMs", int64(3)
	r := Run{ID: 77, JobID: &jobID, Kind: api.KindVMBackup, Status: api.StatusSuccess, Hostname: "pve1", JobName: &job,
		QueuedAt: start, StartedAt: &start, FinishedAt: &end, Message: "Backed up 2 guests.", Details: det,
		Stats: json.RawMessage(`{"bytes": 1000, "bytes_stored": 300}`)}

	atts := runReportAttachments(context.Background(), log, languageByCode("en"), r, "https://backup.example")
	names := map[string]attachment{}
	for _, a := range atts {
		names[a.Name] = a
	}
	pdf, csvRun, csvVMs := names["backupzit-run-77.pdf"], names["backupzit-run-77.csv"], names["backupzit-run-77-vms.csv"]
	if len(atts) != 3 || !bytes.HasPrefix(pdf.Data, []byte("%PDF")) || pdf.ContentType != "application/pdf" {
		t.Fatalf("attachments: %d %v", len(atts), keys(names))
	}
	if !strings.Contains(string(csvRun.Data), "\n77,vm-backup,pve1,VMs,success,") {
		t.Errorf("run CSV:\n%s", csvRun.Data)
	}
	if s := string(csvVMs.Data); !strings.Contains(s, ",web01,qemu,") || !strings.Contains(s, ",SQL01,") {
		t.Errorf("VM CSV:\n%s", s)
	}
	rep := runReport(r)
	if rep.Backups != 1 || rep.Success != 1 || rep.ScopeIn(languageByCode("en")) != "job VMs" || rep.titleIn(languageByCode("en")) != "Run #77 (2026-12-14 22:00 – 22:40)" {
		t.Errorf("report: backups %d success %d scope %q title %q", rep.Backups, rep.Success, rep.Scope(), rep.titleIn(languageByCode("en")))
	}
	if de := rep.titleIn(languageByCode("de")); !strings.HasPrefix(de, "Lauf #77") {
		t.Errorf("German title %q", de)
	}

	// A files backup: PDF and run CSV, no VM CSV.
	f := r
	f.Kind, f.Details = api.KindBackup, nil
	if atts := runReportAttachments(context.Background(), log, languageByCode("en"), f, ""); len(atts) != 2 {
		t.Errorf("files backup: %d attachments", len(atts))
	}

	// A PDF that fails or panics is left out and logged; the CSVs stay.
	old := runReportPDF
	defer func() { runReportPDF = old }()
	runReportPDF = func(context.Context, *Report, *language, string) ([]byte, error) {
		return nil, errors.New("font missing")
	}
	if atts := runReportAttachments(context.Background(), log, languageByCode("en"), r, ""); len(atts) != 2 || strings.HasSuffix(atts[0].Name, ".pdf") || !strings.Contains(logged.String(), "font missing") {
		t.Errorf("failing PDF: %v\n%s", atts, logged.String())
	}
	runReportPDF = func(context.Context, *Report, *language, string) ([]byte, error) { panic("fpdf broke") }
	if atts := runReportAttachments(context.Background(), log, languageByCode("en"), r, ""); len(atts) != 2 || !strings.Contains(logged.String(), "fpdf broke") {
		t.Errorf("panicking PDF: %d attachments\n%s", len(atts), logged.String())
	}
	// A file over the limit is left out.
	runReportPDF = func(context.Context, *Report, *language, string) ([]byte, error) {
		return make([]byte, maxRunAttachment+1), nil
	}
	if atts := runReportAttachments(context.Background(), log, languageByCode("en"), r, ""); len(atts) != 2 || !strings.Contains(logged.String(), "too large") {
		t.Errorf("large PDF: %d attachments\n%s", len(atts), logged.String())
	}
}

// Runs that are no backup or copy, and runs without a job, get no report:
// the job is not even looked up.
func TestRunAttachmentsOnlyForBackups(t *testing.T) {
	n := &Notifier{log: slog.New(slog.NewTextHandler(io.Discard, nil)), publicURL: func() string { return "" }}
	jobID := int64(1)
	for _, r := range []Run{{Kind: api.KindRestore, JobID: &jobID}, {Kind: api.KindVerify, JobID: &jobID}, {Kind: api.KindRepoCheck, JobID: &jobID}, {Kind: api.KindBackup}} {
		if atts := n.runAttachments(t.Context(), languageByCode("en"), r); atts != nil {
			t.Errorf("%s: %d attachments", r.Kind, len(atts))
		}
	}
}

func keys(m map[string]attachment) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
