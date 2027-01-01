package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// Numbers with an exponent count as long as the database writes them.
func TestDetailsCountAsWritten(t *testing.T) {
	if n := writtenSize([]byte(`{"a":1e30,"b":"1e30","c":-2E-10}`)); n != 32+30+10 {
		t.Errorf("size %d", n)
	}
	raw := []byte(`[` + strings.Repeat(`1e30,`, 200000) + `1]`) // 1 MB, 6 MiB written out
	for kind, kept := range map[string]bool{api.KindBackup: false, api.KindVMBackup: false} {
		res := api.RunResult{Details: append(json.RawMessage(nil), raw...), Stats: json.RawMessage(`{"x":1e30}`)}
		if kind == api.KindVMBackup {
			res.Details = []byte(`[` + strings.Repeat(`1e30,`, 300000) + `1]`)
		}
		capDetails(kind, &res)
		if (res.Details != nil) != kept || len(res.Errors) != 1 {
			t.Errorf("%s: %d bytes kept, %q", kind, len(res.Details), res.Errors)
		}
	}
	res := api.RunResult{Stats: []byte(`[` + strings.Repeat(`1e30,`, 20000) + `1]`)}
	if capResult(&res); res.Stats != nil {
		t.Error("statistics that grow beyond the limit are kept")
	}
}

// A backup with very many guests makes neither a huge report nor a huge email,
// and both say what is missing.
func TestReportOfManyGuests(t *testing.T) {
	type g struct {
		Name string `json:"name"`
	}
	many := make([]g, 50000)
	for i := range many {
		many[i].Name = strings.Repeat("v", 300)
	}
	details, _ := json.Marshal(map[string]any{"guests": many})
	now := time.Now()
	job := "vms"
	r := Run{ID: 7, Kind: api.KindVMBackup, Status: api.StatusSuccess, JobName: &job, Hostname: "pve", QueuedAt: now, StartedAt: &now, FinishedAt: &now, Details: details}
	rep := runReport(r)
	if len(rep.VMs) != maxRunGuests || rep.VMsLeftOut != 50000-maxRunGuests || len(rep.VMs[0].VM) > maxGuestName {
		t.Fatalf("%d lines, %d left out", len(rep.VMs), rep.VMsLeftOut)
	}
	l := languageByCode("en")
	text := rep.Text(l, "")
	if !strings.Contains(text, "48000 lines of virtual machines are left out") || !strings.Contains(text, "... and 49500 more") || strings.Count(text, "\n") > 600 {
		t.Errorf("text of %d lines", strings.Count(text, "\n"))
	}
	defer func(n int) { maxReportAttachments = n }(maxReportAttachments)
	maxReportAttachments = 300 << 10
	atts, note := reportAttachments(context.Background(), rep, l, "")
	size := 0
	for _, a := range atts {
		size += len(a.Data)
	}
	if size > maxReportAttachments || !strings.Contains(note, "Not attached because of their size: "+rep.VMFileName()+".") {
		t.Errorf("%d files, %d bytes, note %q", len(atts), size, note)
	}
}
