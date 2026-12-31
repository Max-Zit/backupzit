package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/update"
)

// New versions are installed by themselves only in the chosen hour, days after
// the release, and never while a job runs or is about to start.
func TestAutomaticUpdate(t *testing.T) {
	e, a, _, target := localStartEnv(t)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.srv.Version = "0.84.0"
	e.srv.StartUpdates(ctx, t.TempDir())
	e.srv.EnableUpdateHelper()
	now := time.Now()
	at := time.Date(now.Year(), now.Month(), now.Day(), 3, 20, 0, 0, time.Local)
	pkg := []byte("package")
	sum := sha256.Sum256(pkg)
	release := func(version string, age time.Duration) *update.Manifest {
		m := &update.Manifest{Product: "backupzit", Version: version, Released: at.Add(-age)}
		for _, format := range []string{"deb", "rpm"} {
			f := update.File{Name: "server-" + version + "." + format, Kind: "server", Format: format, Arch: "amd64", Size: int64(len(pkg)), SHA256: hex.EncodeToString(sum[:])}
			m.Files = append(m.Files, f)
			if err := os.WriteFile(filepath.Join(e.srv.UpdateDir(), f.Name), pkg, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	const day = 24 * time.Hour
	old := release("0.85.0", 10*day)
	try := func(what string, m *update.Manifest, when time.Time, want bool, why string) {
		t.Helper()
		got, reason := e.srv.AutoUpdateForTest(e.ctx, m, when)
		if got != want || why != "" && !strings.Contains(reason, why) {
			t.Errorf("%s: installed %v, reason %q", what, got, reason)
		}
		if got != e.store.StartsHeld() {
			t.Errorf("%s: starts held %v", what, e.store.StartsHeld())
		}
		if got {
			e.srv.ForgetUpdateRequest()
			if err := update.WriteJSON(filepath.Join(e.srv.UpdateDir(), "result.json"), update.Result{From: "0.84.0", Version: "0.0.1", Status: "failed", Finished: time.Now()}, 0o600); err != nil {
				t.Fatal(err)
			}
			e.srv.ReportUpdateResult(e.ctx) // releases the starts
		}
	}
	try("off by default", old, at, false, "")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	set := func(f url.Values) string {
		f.Set("auto_form", "1")
		f.Set("source", filepath.ToSlash(t.TempDir()))
		f.Set("reauth_password", "admin-pass-123")
		_, loc, _ := admin.do("POST", "/settings/updates", f)
		return loc
	}
	if loc := set(url.Values{"auto_install": {"on"}, "auto_hour": {"24"}, "auto_after_days": {"3"}}); !strings.Contains(loc, "0+to+23") {
		t.Errorf("hour 24: %s", loc)
	}
	set(url.Values{"auto_install": {"on"}, "auto_hour": {"3"}, "auto_after_days": {"3"}})
	try("another hour", old, at.Add(2*time.Hour), false, "")
	try("two days after the release", release("0.85.0", 2*day), at, false, "")
	try("not newer", release("0.84.0", 10*day), at, false, "")
	try("quiet", old, at, true, "")

	j := e.job(t, server.Job{AgentID: a, TargetID: target, Name: "nightly", Schedule: `{"kind":"daily","times":["03:29"]}`})
	try("a job in 9 minutes", old, at, false, "nightly")
	try("a job in 11 minutes", old, at.Add(-2*time.Minute), true, "")
	run, err := e.store.QueueBackup(e.ctx, j, "manual")
	if err != nil {
		t.Fatal(err)
	}
	quiet := at.Add(15 * time.Minute)
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET last_seen_at=now()`); err != nil {
		t.Fatal(err)
	}
	try("a run waits", old, quiet, false, "queued")
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET last_seen_at=now()-interval '2 days'`); err != nil {
		t.Fatal(err)
	}
	try("a run of a computer that is off", old, quiet, true, "")
	if _, err := e.pool.Exec(e.ctx, `UPDATE runs SET status='running' WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	try("a run is active", old, quiet, false, "running")
	e.end(t, a, run, api.RunResult{Status: api.StatusSuccess, SnapshotID: fmt.Sprintf("%064x", 1)})
	// The console's own backup counts too, and none begins before the restart.
	ended := e.srv.HoldConsoleBackup()
	try("the console is backed up", old, quiet, false, "backup of the console")
	ended()
	e.store.HoldStarts(time.Minute)
	if err := e.srv.BackupConsole(e.ctx); err == nil || !strings.Contains(err.Error(), "about to restart") {
		t.Errorf("a backup of the console before the restart: %v", err)
	}
	e.store.HoldStarts(-time.Second)
	e.job(t, server.Job{AgentID: a, TargetID: target, Name: "every quarter", Schedule: `{"kind":"interval","every_minutes":15}`})
	try("a job every 15 minutes", old, quiet, true, "")

	// While the helper works nothing is asked twice, also when it has taken the
	// request away. No answer at all counts as failed.
	twice := release("0.85.5", 10*day)
	if got, _ := e.srv.AutoUpdateForTest(e.ctx, twice, quiet); !got {
		t.Fatal("not installed")
	}
	e.srv.ForgetUpdateRequest()
	e.store.HoldStarts(-time.Second)
	if got, _ := e.srv.AutoUpdateForTest(e.ctx, twice, quiet); got {
		t.Error("asked for the same update again while it runs")
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE settings SET value=jsonb_set(value, '{at}', to_jsonb(now()-interval '2 hours')) WHERE key='update_auto_try'`); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.srv.AutoUpdateForTest(e.ctx, twice, quiet); got || e.val(t, `SELECT value #>> '{}' FROM settings WHERE key='update_failed'`) != "0.85.5" {
		t.Error("an update nobody answered for is tried again")
	}

	// A version that failed is not tried again, the next one is.
	if err := update.WriteJSON(filepath.Join(e.srv.UpdateDir(), "result.json"), update.Result{From: "0.84.0", Version: "0.85.0", Status: "rolled-back", Finished: time.Now().Add(time.Second)}, 0o600); err != nil {
		t.Fatal(err)
	}
	e.srv.ReportUpdateResult(e.ctx)
	try("rolled back before", old, quiet, false, "")
	try("the next version", release("0.86.0", 5*day), quiet, true, "")
}

// While the console waits for its restart no run is handed out.
func TestNoRunWhileUpdateBegins(t *testing.T) {
	e, a, _, target := localStartEnv(t)
	j := e.job(t, server.Job{AgentID: a, TargetID: target, Name: "docs", Schedule: `{"kind":"manual"}`})
	if _, err := e.store.QueueBackup(e.ctx, j, "manual"); err != nil {
		t.Fatal(err)
	}
	e.store.HoldStarts(time.Minute)
	if r, err := e.store.ClaimRun(e.ctx, a); err != nil || r != nil {
		t.Errorf("handed out: %v %v", r, err)
	}
	e.store.HoldStarts(-time.Second)
	if r, err := e.store.ClaimRun(e.ctx, a); err != nil || r == nil {
		t.Errorf("after the hold: %v %v", r, err)
	}
}
