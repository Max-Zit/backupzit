package server_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// S4: after "Reviewed, resume retention" the next backup is compared with
// the reviewed state, not with the one before it; a reviewed encryption
// does not make the next one look normal.
func TestReviewedBackupIsTheNewState(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "fs1", OS: "linux", Arch: "amd64", Version: "0.79.1"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	job, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "data", Paths: []string{"/srv"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	backup := func(st repo.SnapshotStats) (suspicious bool) {
		t.Helper()
		id, err := e.store.QueueBackup(ctx, job, "manual")
		if err != nil {
			t.Fatal(err)
		}
		if r, err := e.store.ClaimRun(ctx, agents[0].ID); err != nil || r == nil {
			t.Fatal(r, err)
		}
		raw, _ := json.Marshal(st)
		if err := e.store.FinishRun(ctx, agents[0].ID, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: "s", Stats: raw}); err != nil {
			t.Fatal(err)
		}
		r, _ := e.store.GetRun(ctx, id)
		return r.Anomaly != ""
	}
	review := func() {
		t.Helper()
		if err := e.store.ReleaseRetentionHold(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	const mb = 1 << 20
	normal := repo.SnapshotStats{Files: 1000, FilesChanged: 10, BytesAdded: 60 * mb, BytesStored: 30 * mb}
	for range 3 {
		if backup(normal) {
			t.Fatal("a normal backup is suspicious")
		}
	}
	fewer := normal
	fewer.Files, fewer.FilesChanged = 400, 4
	if !backup(fewer) {
		t.Fatal("600 of 1000 files gone is not suspicious")
	}
	if !backup(fewer) {
		t.Fatal("suspicious backups count before anyone reviewed them")
	}
	review()
	if backup(fewer) {
		t.Error("suspicious again although the deletion was reviewed")
	}
	fewest := fewer
	fewest.Files = 100
	if !backup(fewest) {
		t.Error("a further deletion is not noticed")
	}
	review()

	// Encryption, reviewed several times: the next one is still noticed.
	locked := repo.SnapshotStats{Files: 400, FilesChanged: 390, BytesAdded: 900 * mb, BytesStored: 899 * mb}
	for i := range 5 {
		if !backup(locked) {
			t.Fatalf("encryption %d is not noticed", i+1)
		}
		review()
	}
}
