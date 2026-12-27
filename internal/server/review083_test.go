package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// A backup started on the computer that breaks off is not repeated as one of
// the console, and starts no job chained after a failure.
func TestFailedLocalStartHasNoFollowers(t *testing.T) {
	x := newSourceEnv(t)
	first := x.job(t, server.Job{Kind: server.JobFiles, Name: "first", Paths: []string{"/a"}, Enabled: true, Options: server.JobOptions{CatchUp: true}})
	x.job(t, server.Job{Kind: server.JobFiles, Name: "next", Paths: []string{"/b"}, Enabled: true, Schedule: fmt.Sprintf(`{"kind":"chain","after_job":%d,"after_any":true}`, first)})
	for trigger, want := range map[string]int{"agent": 0, "manual": 1} {
		id, err := x.store.QueueBackup(x.ctx, first, trigger)
		if err != nil {
			t.Fatal(err)
		}
		x.exec(t, `UPDATE runs SET status='failed', message='cut off', started_at=now(), finished_at=now() WHERE id=$1`, id)
		queued, err := x.store.ChainAfterRun(x.ctx, id)
		if err != nil || len(queued) != want {
			t.Errorf("%s: %d chained jobs, want %d (%v)", trigger, len(queued), want, err)
		}
		again, err := x.store.CatchUpForTest(x.ctx, id)
		if err != nil || (again != 0) != (want == 1) {
			t.Errorf("%s: repeated as run %d (%v)", trigger, again, err)
		}
		x.exec(t, `DELETE FROM runs WHERE status='queued'`)
	}
}

// The origins of a job outlive it (the clean-up after an agent was removed), and
// many log backups do not push the full ones out.
func TestOriginsOfRemovedJobAndLogs(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/a"}, Enabled: true})
	full := x.done(t, job)
	x.exec(t, `UPDATE runs SET snapshot_id=repeat('a',64) WHERE id=$1`, full)
	x.exec(t, `INSERT INTO runs(job_id, agent_id, target_id, repo_url, kind, status, trigger, snapshot_id, queued_at, started_at, finished_at)
		SELECT r.job_id, r.agent_id, r.target_id, r.repo_url, 'sql-log', 'success', 'schedule', lpad(to_hex(n), 64, '0'), now(), now(), now()
		FROM runs r, generate_series(1, $2::int) n WHERE r.id=$1`, full, api.MaxLogOrigins+500)
	sn := &repo.Snapshot{Time: time.Now(), Tags: []string{fmt.Sprintf("job:%d", job)}}
	var err error
	if sn.ID, err = repo.ParseID(strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	class := func(what string) {
		t.Helper()
		o, err := x.store.TagOriginsForTest(x.ctx, fmt.Sprintf("job:%d", job))
		if err != nil || o == nil {
			t.Fatalf("%s: no origins (%v)", what, err)
		}
		if c := o.Class(sn); c != repo.OriginRegular {
			t.Errorf("%s: class %d", what, c)
		}
	}
	class("with thousands of log backups")
	x.exec(t, `UPDATE runs SET job_ref=job_id WHERE job_id=$1`, job)
	x.exec(t, `DELETE FROM jobs WHERE id=$1`, job)
	class("after the job was deleted")
}

// An accepted amount of new data can be taken back on the job's page.
func TestAcceptedVolumeReset(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/a"}, Enabled: true})
	id := x.done(t, job)
	x.exec(t, `UPDATE runs SET volume_accepted=true, stats='{"files":1,"bytes_added":1099511627776}' WHERE id=$1`, id)
	path := fmt.Sprintf("/jobs/%d", job)
	if _, _, p := x.admin.do("GET", path, nil); !strings.Contains(p, "up to 2.0 TiB of new data") || !strings.Contains(p, path+"/volume-reset") {
		t.Fatal("the page does not show the accepted amount")
	}
	if code, _, _ := x.admin.do("POST", path+"/volume-reset", url.Values{}); code != 303 {
		t.Fatalf("reset: %d", code)
	}
	if _, _, p := x.admin.do("GET", path, nil); strings.Contains(p, "volume-reset") {
		t.Error("still accepted")
	}
}

// An installation script on a computer that was removed in the console: the
// agent can tell that its enrollment no longer works, and only then.
func TestUnknownToConsole(t *testing.T) {
	e := setup(t)
	token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
	cfg, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	if agent.UnknownToConsole(e.ctx, cfg) {
		t.Error("an enrolled agent counts as removed")
	}
	if err := e.store.ExecForTest(e.ctx, `UPDATE agents SET removed_at=now()`); err != nil {
		t.Fatal(err)
	}
	if !agent.UnknownToConsole(e.ctx, cfg) {
		t.Error("a removed agent counts as enrolled")
	}
	off := *cfg
	off.ServerURL = "https://127.0.0.1:1"
	if agent.UnknownToConsole(e.ctx, &off) {
		t.Error("no answer counts as removed")
	}
}

// The same app twice: a second click adds nothing, and removing the app locks
// the phone out.
func TestAppAddedOnce(t *testing.T) {
	x := newFactorEnv(t)
	secret := x.newSecret(t)
	setup := x.setup
	add := func() string {
		code := x.code(x.app1) // moves the clock
		return x.post(t, "/account/2fa/app", url.Values{"name": {"Phone"}, "setup": {setup}, "new_code": {server.TOTPCodeForTest(secret, x.at())}, "password": {x.pw}, "code": {code}})
	}
	add()
	n := len(x.factors(t))
	if n != 2 {
		t.Fatalf("%d factors after adding one", n)
	}
	if loc := add(); !strings.Contains(loc, "was added") {
		t.Errorf("second click: %s", loc)
	}
	var rows int
	if err := x.store.CountFactorsForTest(x.ctx, x.uid, &rows); err != nil || rows != 2 {
		t.Errorf("%d factors after a second click (%v)", rows, err)
	}
}
