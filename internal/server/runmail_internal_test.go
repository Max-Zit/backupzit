package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// #107: the email of a VM backup names its guests with size, new data and
// consistency; long lists are cut, the run page keeps all.
func TestRunMailListsGuests(t *testing.T) {
	n := &Notifier{publicURL: func() string { return "" }}
	en := languageByCode("en")
	guests := []vmGuestSummary{
		{VMID: 101, Type: "qemu", Name: "web01", Size: 32 << 30, Stored: 1 << 30, Consistency: "application-consistent (guest agent)"},
		{VMID: 102, Type: "lxc", Name: "dns", Size: 4 << 30, Stored: 10 << 20, Consistency: "crash-consistent: no guest agent"},
		{Name: "SQL01", Size: 100 << 30, Stored: 2 << 30, Consistency: "application-consistent (VSS in the guest)"},
	}
	det, _ := json.Marshal(vmBackupDetails{Guests: guests})
	now := time.Now()
	job := "VMs"
	r := Run{ID: 7, Kind: api.KindVMBackup, Status: api.StatusSuccess, Hostname: "pve1", JobName: &job, StartedAt: &now, FinishedAt: &now,
		Message: "Backed up 3 guests.", Details: det}
	_, body := n.runMessage(en, r)
	for _, want := range []string{"Virtual machines and containers (3):", "101 web01: disks 32.0 GiB, used 1.0 GiB — application-consistent (guest agent)",
		"102 dns: disks 4.0 GiB", "SQL01: disks 100.0 GiB, used 2.0 GiB — application-consistent (VSS in the guest)"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	// What the backup added (#221): of each guest when the agent tells, and of
	// the run.
	for i := range guests {
		guests[i].New = new(uint64(i) << 20)
	}
	added := r
	added.Details, _ = json.Marshal(vmBackupDetails{Guests: guests})
	added.Stats = json.RawMessage(`{"bytes_stored":3145728}`)
	_, body = n.runMessage(en, added)
	for _, want := range []string{"101 web01: disks 32.0 GiB, used 1.0 GiB, new data stored 0 B — ", "102 dns: disks 4.0 GiB, used 10.0 MiB, new data stored 1.0 MiB — ", "New data stored by this run: 3.0 MiB"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	// A copy takes the guests from the source: only its own total counts.
	added.Kind = api.KindCopy
	if _, body = n.runMessage(en, added); strings.Contains(body, "new data stored 1.0 MiB") || !strings.Contains(body, "102 dns: disks 4.0 GiB, used 10.0 MiB — ") || !strings.Contains(body, "New data stored by this run: 3.0 MiB") {
		t.Errorf("copy:\n%s", body)
	}
	var many []vmGuestSummary
	for i := range 60 {
		many = append(many, vmGuestSummary{Name: fmt.Sprintf("vm%02d", i), Consistency: "crash-consistent"})
	}
	r.Details, _ = json.Marshal(vmBackupDetails{Guests: many})
	_, body = n.runMessage(en, r)
	if !strings.Contains(body, "vm49:") || strings.Contains(body, "vm50:") || !strings.Contains(body, "... and 10 more") {
		t.Errorf("long list not cut after 50:\n%s", body)
	}
	// A files backup lists no guests.
	r.Kind, r.Details = api.KindBackup, nil
	if _, body = n.runMessage(en, r); strings.Contains(body, "Virtual machines") {
		t.Errorf("files backup lists guests:\n%s", body)
	}
	// Translated.
	if _, body = n.runMessage(languageByCode("de"), Run{Kind: api.KindVMBackup, Status: api.StatusSuccess, Details: det}); strings.Contains(body, "Virtual machines and containers") {
		t.Errorf("not translated:\n%s", body)
	}
}

// #107: the report's email text gives each job's protected size, upload
// and run time.
func TestReportTextJobFigures(t *testing.T) {
	rep := &Report{Jobs: []JobReport{{Name: "VMs", Hostname: "pve1", Runs: 7, Success: 7, ProtectedBytes: 150 << 30, BytesStored: 12 << 30, Duration: 3*time.Hour + 20*time.Minute + 15*time.Second}}}
	got := rep.Text(languageByCode("en"), "")
	if !strings.Contains(got, "protected 150.0 GiB, uploaded 12.0 GiB, run time 3h20m0s") {
		t.Errorf("job figures missing:\n%s", got)
	}
}
