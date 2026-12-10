package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// On network storage reachable by agents only, the backups a search found
// in an enrolled agent's folder are offered (and added) only when that
// agent searched: another agent of the site cannot add backups to it (0.73
// second review R73-3).
func TestAgentsOnlyScanEnrolledFolderOnlyByItsAgent(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	const nas = "smb://backup@10.0.0.20/Backups"
	id, err := e.store.CreateTarget(ctx, server.Target{Name: "site nas", Kind: "smb", URL: nas, SMBPassword: "nas-secret-2", AgentsOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	agentIDs := map[string]int64{}
	for _, dir := range []string{"pc-a_1a2b", "pc-b_3c4d"} {
		var aid int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, os, arch, version, last_seen_at)
			VALUES($1, 'x', $2, $1, 'linux', 'amd64', '0.73.0', now()) RETURNING id`, dir, strings.Split(dir, "_")[0]).Scan(&aid); err != nil {
			t.Fatal(err)
		}
		agentIDs[dir] = aid
	}
	sn, _ := json.Marshal(&repo.Snapshot{Time: time.Now().Add(-time.Hour), Hostname: "pc-a", Paths: []string{"/data"}, Tree: repo.Hash([]byte("tree"))})
	details, _ := json.Marshal(api.RepoScan{Base: nas, Repos: []api.FoundRepo{{Dir: "pc-a_1a2b", Snapshots: []api.FoundSnapshot{{ID: repo.Hash([]byte("sn")).String(), Snapshot: sn}}}}})
	scanBy := func(agentID int64) string {
		t.Helper()
		var run int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, status, trigger, repo_url, target_id, details, queued_at, started_at, finished_at, notified)
			VALUES($1, 'repo-scan', 'success', 'manual', '', $2, $3::jsonb, now(), now(), now(), true) RETURNING id`, agentID, id, string(details)).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(run)
	}
	scan := fmt.Sprintf("/targets/%d/scan", id)
	importForm := func(run string) url.Values {
		return url.Values{"agent_dir": {"pc-a_1a2b"}, "agent_id": {fmt.Sprint(agentIDs["pc-a_1a2b"])}, "run": {run}}
	}

	// Searched by another agent: not offered, and not added when posted.
	other := scanBy(agentIDs["pc-b_3c4d"])
	if _, _, b := admin.do("GET", scan+"?run="+other, nil); strings.Contains(b, `name="agent_dir"`) {
		t.Fatalf("folder of agent A offered from agent B's search:\n%s", b)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/import", id), importForm(other)); !strings.Contains(loc, "err=") {
		t.Fatalf("import from agent B's search: %s", loc)
	}
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE trigger='imported'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d backups added from another agent's search", n)
	}

	// Searched by the agent itself: offered and added.
	own := scanBy(agentIDs["pc-a_1a2b"])
	if _, _, b := admin.do("GET", scan+"?run="+own, nil); !strings.Contains(b, `name="agent_dir" value="pc-a_1a2b"`) {
		t.Fatalf("own folder not offered from its own search:\n%s", b)
	}
	if code, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/import", id), importForm(own)); code != 303 || !strings.Contains(loc, "restore+point+added") {
		t.Fatalf("import from its own search: %d %s", code, loc)
	}
}
