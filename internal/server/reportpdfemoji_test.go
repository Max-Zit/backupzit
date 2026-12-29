package server

import (
	"strings"
	"testing"
)

// A character beyond U+FFFF (an emoji in a job or host name) once made the
// PDF library panic, in the background for scheduled reports.
func TestReportPDFEmoji(t *testing.T) {
	rep := &Report{Period: Period{Label: "December 🔥 2026"}}
	b, err := rep.PDF(t.Context(), languages[0], "https://console.example.com")
	if err != nil || !strings.HasPrefix(string(b), "%PDF") {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	for _, r := range pdfRuns("a🔥日本🔥") {
		if strings.ContainsFunc(r.text, func(c rune) bool { return c > 0xFFFF }) {
			t.Errorf("run %q", r.text)
		}
	}
}
