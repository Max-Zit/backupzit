package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.77 F3: an agent in user mode gets no restore tests of jobs it can no
// longer run (they need root): the schedule skips them, a manual test is
// refused with the reason; a restore test it can run has no boot test.
func TestUserModeRestoreTests(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	const host, osName = "seedbox", "Ubuntu 24.04.1 LTS"
	creds, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: host, OS: osName, Arch: "amd64", Version: "0.76.0"})
	if err != nil {
		t.Fatal(err)
	}
	poll := func(userMode bool) *api.Run {
		t.Helper()
		b, _ := json.Marshal(api.PollRequest{Hostname: host, OS: osName, Arch: "amd64", Version: "0.76.0", UserMode: userMode})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+creds.AgentUUID+":"+creds.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out api.PollResponse
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
			t.Fatalf("poll: %d", resp.StatusCode)
		}
		return out.Run
	}
	poll(false)
	agents, _ := e.store.ListAgents(ctx)
	id := agents[0].ID
	// A files job and a Linux system job, made while the agent ran as
	// root, each with a backup.
	files, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: id, TargetID: target, Name: "home", Paths: []string{"/home/u"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	system, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobSystem, AgentID: id, TargetID: target, Name: "system", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []struct {
		job  int64
		kind string
		snap string
	}{{files, api.KindBackup, strings.Repeat("a", 64)}, {system, api.KindSystemBackup, strings.Repeat("b", 64)}} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, status, repo_url, target_id, snapshot_id, finished_at)
			VALUES ($1,$2,$3,'manual','success','local:/x',$4,$5,now())`, id, b.job, b.kind, target, b.snap); err != nil {
			t.Fatal(err)
		}
	}
	x := server.RestoreTestSettings{Enabled: true, Every: "weekly", Files: 10, MaxMB: 100, Blocks: 100, BootVMs: true, BootMinutes: 5, CheckEvery: "monthly"}
	if err := e.store.SetSetting(ctx, "restore_tests", x); err != nil {
		t.Fatal(err)
	}
	// As root: the boot test is asked for.
	rid, err := e.store.QueueRestoreTest(ctx, system, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if r := poll(false); r == nil || r.ID != rid || r.VerifyBootSeconds != 300 {
		t.Fatalf("restore test as root: %+v", r)
	}
	if err := e.store.FinishRun(ctx, id, rid, api.RunResult{Status: api.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM runs WHERE kind='verify'`); err != nil {
		t.Fatal(err)
	}

	// In user mode.
	poll(true)
	if _, err := e.store.QueueRestoreTest(ctx, system, "manual"); err == nil || !strings.Contains(err.Error(), "user mode") {
		t.Errorf("manual restore test of a system job in user mode: %v", err)
	}
	sch := server.NewScheduler(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sch.Tick(ctx, time.Now())
	var onFiles, onSystem int
	e.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE job_id=$1), count(*) FILTER (WHERE job_id=$2) FROM runs WHERE kind='verify'`, files, system).Scan(&onFiles, &onSystem)
	if onFiles != 1 || onSystem != 0 {
		t.Fatalf("scheduled restore tests in user mode: files %d, system %d", onFiles, onSystem)
	}
	if r := poll(true); r == nil || r.Kind != api.KindVerify || r.VerifyBootSeconds != 0 {
		t.Errorf("restore test in user mode: %+v", r)
	}
}
