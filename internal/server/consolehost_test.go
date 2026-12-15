package server_test

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.77 F1: whether a run is a backup of the console's own computer goes by
// the snapshot's host name too, by the source job's agent for a copy run,
// by a removed agent's last host name, and counts as the console's when
// the agent of the backup cannot be told.
func TestRunOnConsoleHost(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	defer server.UseConsoleHost("bz-console.lab", "192.0.2.10")()
	enroll := func(host string) server.Agent {
		t.Helper()
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: host, OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
			t.Fatal(err)
		}
		agents, _ := e.store.ListAgents(ctx)
		for _, a := range agents {
			if a.Hostname == host {
				return a
			}
		}
		t.Fatalf("agent %s not enrolled", host)
		return server.Agent{}
	}
	console, other, removed := enroll("bz-console"), enroll("db1"), enroll("old-console")
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	offsite, err := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	job := func(a server.Agent) int64 {
		t.Helper()
		id, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: targetID, Name: "pg " + a.Hostname, Paths: []string{"/var/lib/postgresql"}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	consoleJob, otherJob := job(console), job(other)
	// Copies made by the other agent: one of the console's backups, one of
	// its own.
	copyJob := func(src int64) int64 {
		t.Helper()
		id, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: other.ID, SourceJobID: &src, TargetID: offsite, Name: "copy"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	copyOfConsole, copyOfOther := copyJob(consoleJob), copyJob(otherJob)
	// old-console was the console's computer before it was renamed; its
	// agent was removed since.
	if err := e.store.TouchAgent(ctx, removed.ID, api.PollRequest{IPs: []string{"192.0.2.10"}}, "192.0.2.10"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET removed_at=now() WHERE id=$1`, removed.ID); err != nil {
		t.Fatal(err)
	}
	deleted := int64(1 << 40)
	for _, c := range []struct {
		name     string
		run      server.Run
		snapHost string
		want     bool
	}{
		{"backup of another computer", server.Run{AgentID: other.ID, Kind: api.KindBackup, ReportedHost: "db1"}, "db1", false},
		{"backup of the console", server.Run{AgentID: console.ID, Kind: api.KindBackup, ReportedHost: "bz-console"}, "", true},
		{"snapshot of the console by a renamed agent", server.Run{AgentID: other.ID, Kind: api.KindBackup, ReportedHost: "db1"}, "BZ-CONSOLE", true},
		{"copy of the console's backup by another agent", server.Run{AgentID: other.ID, JobID: &copyOfConsole, Kind: api.KindCopy, ReportedHost: "db1"}, "", true},
		{"copy of another computer's backup", server.Run{AgentID: other.ID, JobID: &copyOfOther, Kind: api.KindCopy, ReportedHost: "db1"}, "db1", false},
		{"copy by the console's agent of another computer", server.Run{AgentID: console.ID, JobID: &copyOfOther, Kind: api.KindCopy, ReportedHost: "bz-console"}, "db1", false},
		{"copy of a deleted copy job", server.Run{AgentID: other.ID, Kind: api.KindCopy, ReportedHost: "db1"}, "", true},
		{"removed agent of the console's address", server.Run{AgentID: removed.ID, Kind: api.KindBackup, ReportedHost: "old-console"}, "", true},
		{"run without an agent", server.Run{Kind: api.KindBackup}, "", true},
		{"agent no longer known", server.Run{AgentID: deleted, Kind: api.KindBackup}, "", true},
	} {
		if got := e.srv.RunOnConsoleHost(ctx, c.run, c.snapHost); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
