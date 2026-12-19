package server_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// X2: a backup of /etc made before 0.71 holds the agent's agent.json. The
// file browser never hands it out: ticked (or a link to it) it is refused,
// a ZIP of the folder leaves it out, and a restore of it is refused.
func TestFileBrowseRefusesAgentConfig(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/etc?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: targetID, Name: "etc", Paths: []string{"/etc"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
	run, err := e.store.ClaimRun(ctx, a.ID)
	if err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	be, err := backend.Open(ctx, run.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	file := func(name, content string) repo.Node {
		blob, _, err := r.SaveBlob(ctx, repo.DataBlob, []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o600, Size: uint64(len(content)), Content: []repo.ID{blob}}
	}
	dir := func(name string, nodes ...repo.Node) repo.Node {
		tr := &repo.Tree{Nodes: nodes}
		tr.Sort() // Find searches sorted names
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &id}
	}
	link := repo.Node{Name: "cfg-link", Type: repo.NodeSymlink, Mode: 0o777 | uint32(os.ModeSymlink), LinkTarget: "/etc/backupzit/agent.json"}
	etc := dir("etc", file("hosts", "127.0.0.1 localhost"), link, dir("backupzit",
		file("agent.json", `{"secret":"s3cr3t"}`), file("pending-enrollment.json", `{"Token":"t0k"}`), file("server.env", "BACKUPZIT_PUBLIC_URL=x")))
	// The agent in user mode keeps it in ~/.config/backupzit (0.78 S1).
	home := dir("home", dir("u", dir(".config",
		dir("backupzit", file("agent.json", `{"secret":"us3rs3cr3t"}`), file("agent.log", "log")),
		dir("other", file("agent.json", `{"other":"fine"}`)))))
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{etc, home}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	snID, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now(), Hostname: "web1", Paths: []string{"/etc"}, Tree: root})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: snID.String()}); err != nil {
		t.Fatal(err)
	}

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	download := func(sel ...string) (*http.Response, []byte) {
		v := url.Values{"path": {"etc"}, "sel": sel}
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/runs/%d/files-download", e.ts.URL, runID), strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.ts.URL)
		resp, err := admin.c.Do(req) // redirects are not followed
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	for _, sel := range [][]string{{"etc/backupzit/agent.json"}, {"etc/backupzit/pending-enrollment.json"}, {"etc/hosts", "etc/backupzit/agent.json"}, {"etc/cfg-link"}} {
		resp, body := download(sel...)
		if bytes.Contains(body, []byte("s3cr3t")) || bytes.Contains(body, []byte("t0k")) || resp.StatusCode != http.StatusSeeOther ||
			!strings.Contains(unflash(resp.Header.Get("Location")), "configuration of a BackupZit agent") {
			t.Errorf("download %q: %d %s", sel, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	resp, body := download("etc")
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil || resp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("zip: %v %s", err, resp.Header.Get("Content-Type"))
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	got := strings.Join(names, ",")
	if !strings.Contains(got, "etc/hosts") || !strings.Contains(got, "etc/backupzit/server.env") || strings.Contains(got, "agent.json") ||
		strings.Contains(got, "pending-enrollment") || strings.Contains(got, "cfg-link") {
		t.Errorf("zip of etc: %s", got)
	}

	for _, sel := range [][]string{{"home/u/.config/backupzit/agent.json"}, {"home/u/.config/other/agent.json", "home/u/.config/backupzit/agent.json"}} {
		resp, body := download(sel...)
		if bytes.Contains(body, []byte("us3rs3cr3t")) || resp.StatusCode != http.StatusSeeOther ||
			!strings.Contains(unflash(resp.Header.Get("Location")), "configuration of a BackupZit agent") {
			t.Errorf("download %q: %d %s", sel, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	if resp, body := download("home/u/.config/other/agent.json"); resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"other":"fine"`)) {
		t.Errorf("download of .config/other/agent.json: %d %s", resp.StatusCode, body)
	}
	resp, body = download("home")
	zr, err = zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("zip of home: %v", err)
	}
	names = names[:0]
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, ","); !strings.Contains(got, "home/u/.config/other/agent.json") || !strings.Contains(got, "home/u/.config/backupzit/agent.log") ||
		strings.Contains(got, "home/u/.config/backupzit/agent.json") || bytes.Contains(body, []byte("us3rs3cr3t")) {
		t.Errorf("zip of home: %s", got)
	}
	_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/files-pick-restore", runID), url.Values{"path": {"home/u/.config/backupzit"},
		"sel": {"home/u/.config/backupzit/agent.json"}, "agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {"/tmp/r"}})
	if !strings.Contains(unflash(loc), "configuration of a BackupZit agent") {
		t.Errorf("pick restore of user-mode agent.json: %s", loc)
	}

	_, loc, _ = admin.do("POST", fmt.Sprintf("/runs/%d/files-pick-restore", runID), url.Values{"path": {"etc/backupzit"},
		"sel": {"etc/backupzit/agent.json"}, "agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {"/tmp/r"}})
	if !strings.Contains(unflash(loc), "configuration of a BackupZit agent") {
		t.Errorf("pick restore of agent.json: %s", loc)
	}
}
