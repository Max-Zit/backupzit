package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// The report of a run attached to its email (#107 follow-up): jobs with
// JobOptions.AttachReport get the PDF and CSV of the run, and for VM
// backups and their copies the CSV of the guests, with the email of each
// backup or copy run, like a scheduled report of the job for that run.
// Other runs of the job (restores, restore tests, data checks) are mailed
// without. Building the files never holds back the email: a file that
// fails or is too large is left out and logged.

// maxRunAttachment bounds each attached file; a larger one is left out
// (the console keeps the run and its report).
const maxRunAttachment = 5 << 20

// runPDFLimit bounds the PDF of one run.
const runPDFLimit = 20 * time.Second

// runReportPDF renders the PDF of a run report (replaced in tests).
var runReportPDF = func(ctx context.Context, rep *Report, l *language, consoleURL string) ([]byte, error) {
	return rep.PDF(ctx, l, consoleURL)
}

// runAttachments are the files attached to the email of run: none unless
// its job asks for them.
func (n *Notifier) runAttachments(ctx context.Context, l *language, run Run) []attachment {
	if run.JobID == nil || (!isBackupKind(run.Kind) && run.Kind != api.KindCopy) {
		return nil
	}
	j, err := n.store.GetJob(ctx, *run.JobID)
	if err != nil || !j.Options.AttachReport {
		return nil
	}
	return runReportAttachments(ctx, n.log, l, run, n.publicURL())
}

// runReportAttachments builds the report files of one run.
func runReportAttachments(ctx context.Context, log *slog.Logger, l *language, run Run, consoleURL string) (atts []attachment) {
	defer func() {
		// A panic while building the files must not stop the email.
		if p := recover(); p != nil {
			log.Error("report of the run for its email", "run", run.ID, "err", fmt.Sprint(p))
			atts = nil
		}
	}()
	rep := runReport(run)
	add := func(name, contentType string, b []byte) {
		if len(b) > maxRunAttachment {
			log.Warn("report file of the run left out of its email: too large", "run", run.ID, "file", name, "bytes", len(b), "limit", maxRunAttachment)
			return
		}
		atts = append(atts, attachment{Name: name, ContentType: contentType, Data: b})
	}
	if b, err := safeRunPDF(ctx, rep, l, consoleURL); err != nil {
		log.Error("PDF report of the run for its email", "run", run.ID, "err", err)
	} else {
		add(rep.PDFFileName(), "application/pdf", b)
	}
	add(rep.FileName(), "text/csv; charset=utf-8", rep.CSV())
	if len(rep.VMs) > 0 {
		add(rep.VMFileName(), "text/csv; charset=utf-8", rep.VMCSV())
	}
	return atts
}

// safeRunPDF is runReportPDF with a panic of the PDF library turned into an
// error, so the CSVs still go out.
func safeRunPDF(ctx context.Context, rep *Report, l *language, consoleURL string) (b []byte, err error) {
	// Waiting for its turn and making it must not hold up the alerts.
	ctx, cancel := context.WithTimeout(ctx, runPDFLimit)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			b, err = nil, fmt.Errorf("PDF: %v", p)
		}
	}()
	return runReportPDF(ctx, rep, l, consoleURL)
}
