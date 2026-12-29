package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/jackc/pgx/v5/pgxpool"
)

func pdfTestWriter(t *testing.T) *pdfWriter {
	t.Helper()
	pdf := fpdf.New("P", "mm", "A4", "")
	for _, f := range [][3]string{{"DejaVu", "", "DejaVuSans"}, {"DejaVu", "B", "DejaVuSans-Bold"}, {"Droid", "", "DroidSansFallbackFull"}} {
		b, err := pdfFonts.ReadFile("fonts/" + f[2] + ".ttf")
		if err != nil {
			t.Fatal(err)
		}
		pdf.AddUTF8FontFromBytes(f[0], f[1], b)
	}
	return &pdfWriter{pdf: pdf}
}

// Texts are cut at the same character as by measuring them one character
// shorter each time, as it was done before 0.85.
func TestPDFFitUnchanged(t *testing.T) {
	w := pdfTestWriter(t)
	slow := func(s string, max float64) string {
		if w.width(s) <= max {
			return s
		}
		r := []rune(s)
		for len(r) > 1 && w.width(string(r)+"…") > max {
			r = r[:len(r)-1]
		}
		return string(r) + "…"
	}
	rng := rand.New(rand.NewPCG(1, 2))
	letters := []rune("il.|  WMmxä€жЩ日本語한あ、…🔥\t\n\xff")
	texts := []string{"", "x", "日", strings.Repeat("i", 400), strings.Repeat("W", 700), "backup failed: \xff\xfe broken"}
	for range 60 {
		r := make([]rune, rng.IntN(320))
		for i := range r {
			r[i] = letters[rng.IntN(len(letters))]
		}
		texts = append(texts, string(r))
	}
	for i, s := range texts {
		w.font([]string{"", "B"}[i%2], []float64{7, 8, 9, 14}[i%4])
		for _, max := range []float64{0.5, 10, 28, 79, 178} {
			if got, want := w.fit(s, max), slow(s, max); got != want {
				t.Errorf("%q in %v mm: %q, before %q", s, max, got, want)
			}
		}
	}
}

// One message of megabytes does not keep the report busy.
func TestReportPDFLongMessage(t *testing.T) {
	now := time.Now()
	job := strings.Repeat("日x", 1<<19)
	rep := &Report{Generated: now, Period: Period{Key: "custom", From: now.AddDate(0, 0, -1), To: now}}
	for range 40 {
		rep.Problems = append(rep.Problems, Run{ID: 1, Status: "failed", Hostname: "pc", JobName: &job, QueuedAt: now, Message: strings.Repeat("x", 4<<20)})
	}
	start := time.Now()
	if _, err := rep.PDF(t.Context(), languageByCode("en"), ""); err != nil || time.Since(start) > 20*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}

func TestReportPDFWaitsForItsTurn(t *testing.T) {
	for range cap(pdfSlots) {
		pdfSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := (&Report{}).PDF(ctx, languageByCode("en"), ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("one more at once: %v", err)
	}
	for range cap(pdfSlots) {
		<-pdfSlots
	}
	cancel()
	if _, err := (&Report{Jobs: make([]JobReport, 1)}).makePDF(ctx, languageByCode("en"), ""); err == nil {
		t.Error("goes on after its end")
	}
	if len(pdfSlots) != 0 {
		t.Error("a place stays taken")
	}
}

// While a report is made the alerts go on, in the scheduler and beside it.
func TestReportsDoNotHoldAlerts(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool, err := pgxpool.New(t.Context(), "postgres://x@127.0.0.1:1/x?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := NewScheduler(&Store{db: pool}, log)
	s.Notifier = NewNotifier(s.store, log, func() string { return "" })
	s.Notifier.reportMu.Lock() // a report that takes long
	for range 2 {
		s.notify(t.Context(), time.Now())
		for end := time.Now().Add(20 * time.Second); s.notifying.Load(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the alerts wait for the report")
			}
		}
		if !s.reporting.Load() {
			t.Error("no report was started")
		}
	}
	s.Notifier.reportMu.Unlock()
	s.notices.Wait()
}
