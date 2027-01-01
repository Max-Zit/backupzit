package server_test

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// G3: backups an earlier console made carry its tags job:N. After they are
// added (Find existing backups), new jobs get IDs past the highest such tag, and a
// backup into the folder names them to its agent, so that a job with a
// colliding ID never takes them for its own.
func TestImportedJobTagsNeverOwned(t *testing.T) {
	x := newRemoveEnv(t, "0.42.9")
	ctx := x.e.ctx
	targets, _ := x.e.store.ListTargets(ctx)
	tg := targets[0]
	jobs, _ := x.e.store.ListJobs(ctx)
	if len(jobs) != 1 || jobs[0].ID >= 40 {
		t.Fatalf("jobs: %+v", jobs)
	}
	job := jobs[0]
	collide := job.ID // the earlier console had a job with the same ID

	// The earlier console's backups in the agent's own folder: job:<collide>
	// and job:40.
	be, err := backend.Open(ctx, x.repoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	var foreign []string
	for i, tag := range []string{fmt.Sprintf("job:%d", collide), "job:40"} {
		os.WriteFile(filepath.Join(src, "old.txt"), []byte(fmt.Sprint("old ", i)), 0o644)
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Hostname: x.host, Tags: []string{tag}})
		if err != nil {
			t.Fatal(err)
		}
		foreign = append(foreign, sn.ID.String())
	}
	r.Close()

	// Before the import a new backup names nothing.
	if ar := x.claimBackup(t, job.ID); len(ar.ForeignSnapshots) != 0 {
		t.Fatalf("foreign before the import: %v", ar.ForeignSnapshots)
	}

	own, _ := url.Parse(x.repoURL)
	code, loc, _ := x.admin.do("POST", fmt.Sprintf("/targets/%d/import", tg.ID),
		url.Values{"agent_dir": {path.Base(own.Path)}, "agent_id": {fmt.Sprint(x.agentID)}})
	if code != 303 || !strings.Contains(loc, "restore+points+added") {
		t.Fatalf("import: %d %s", code, loc)
	}

	// (a) A new job gets an ID past job:40; the sequence never goes back.
	newID, err := x.e.store.CreateJob(ctx, server.Job{AgentID: x.agentID, TargetID: tg.ID, Name: "New", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if newID <= 40 {
		t.Fatalf("new job %d, want an ID past the imported tag job:40", newID)
	}

	// (b) The colliding job's next backup names the imported backups.
	ar := x.claimBackup(t, job.ID)
	for _, id := range foreign {
		if !slices.Contains(ar.ForeignSnapshots, id) {
			t.Fatalf("imported backup %s not named to the agent: %v", id, ar.ForeignSnapshots)
		}
	}
	if len(ar.ForeignSnapshots) != len(foreign) {
		t.Fatalf("named %v, want only the imported %v", ar.ForeignSnapshots, foreign)
	}
	if ar.ForeignCapped {
		t.Fatal("capped below the limit")
	}

	// X7: with more imported backups than a run names, the newest are named
	// and the agent is told (it logs it).
	defer server.SetMaxForeignSnapshots(1)()
	ar = x.claimBackup(t, job.ID)
	if !ar.ForeignCapped || !slices.Equal(ar.ForeignSnapshots, foreign[1:]) {
		t.Fatalf("over the limit: capped %v, named %v, want %v", ar.ForeignCapped, ar.ForeignSnapshots, foreign[1:])
	}
}

// claimBackup queues a backup of the job, takes it as the agent does and
// ends it.
func (x *removeEnv) claimBackup(t *testing.T, jobID int64) api.Run {
	t.Helper()
	runID, err := x.e.store.QueueBackup(x.e.ctx, jobID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	var resp api.PollResponse
	x.call("POST", api.PathPoll, api.PollRequest{Hostname: x.host, OS: "Windows 11", Arch: "amd64", Version: "0.42.9"}, &resp)
	if resp.Run == nil || resp.Run.ID != runID {
		t.Fatalf("poll: %+v", resp.Run)
	}
	if err := x.e.store.FinishRun(x.e.ctx, x.agentID, runID, api.RunResult{Status: api.StatusFailed, Message: "test"}); err != nil {
		t.Fatal(err)
	}
	return *resp.Run
}
