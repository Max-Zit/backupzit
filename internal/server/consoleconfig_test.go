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

// A file backup of the console host holds /etc/backupzit/server.env with
// the database password. Restore operators get neither the file (ticked,
// or a link to it) nor a restore that would bring it back (the file or a
// folder above it); a ZIP of the folder leaves it out. Administrators get
// it as before.
func TestFileBrowseConsoleConfigAdminOnly(t *testing.T) {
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
		tr.Sort()
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Node{Name: name, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &id}
	}
	link := repo.Node{Name: "env-link", Type: repo.NodeSymlink, Mode: 0o777 | uint32(os.ModeSymlink), LinkTarget: "/etc/backupzit/server.env"}
	etc := dir("etc", file("hosts", "127.0.0.1 localhost"), link, dir("backupzit",
		file("server.env", "BACKUPZIT_DB=postgres://bz:DBPASS@localhost/bz"), file("notes.txt", "hello")))
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{etc}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	snID, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now(), Hostname: "console", Paths: []string{"/etc"}, Tree: root})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: snID.String()}); err != nil {
		t.Fatal(err)
	}

	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("admin login")
	}
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"helpdesk"}, "role": {"restore"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create restore user: %s", loc)
	}
	helpdesk := newClient(t, e)
	if !helpdesk.login("helpdesk", "correct-horse-9") {
		t.Fatal("helpdesk login")
	}
	download := func(c *client, sel ...string) (*http.Response, []byte) {
		v := url.Values{"path": {"etc"}, "sel": sel}
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/runs/%d/files-download", e.ts.URL, runID), strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.ts.URL)
		resp, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	zipNames := func(resp *http.Response, body []byte) string {
		t.Helper()
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil || resp.Header.Get("Content-Type") != "application/zip" {
			t.Fatalf("zip: %v %s", err, resp.Header.Get("Content-Type"))
		}
		var names []string
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		return strings.Join(names, ",")
	}

	// Restore operator: downloads.
	for _, sel := range [][]string{{"etc/backupzit/server.env"}, {"etc/hosts", "etc/backupzit/server.env"}, {"etc/env-link"}} {
		resp, body := download(helpdesk, sel...)
		if bytes.Contains(body, []byte("DBPASS")) || resp.StatusCode != http.StatusSeeOther ||
			!strings.Contains(unflash(resp.Header.Get("Location")), "only by an administrator") {
			t.Errorf("helpdesk download %q: %d %s", sel, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	resp, body := download(helpdesk, "etc")
	if got := zipNames(resp, body); !strings.Contains(got, "etc/hosts") || !strings.Contains(got, "etc/backupzit/notes.txt") ||
		strings.Contains(got, "server.env") || strings.Contains(got, "env-link") || bytes.Contains(body, []byte("DBPASS")) {
		t.Errorf("helpdesk zip of etc: %s", got)
	}

	// Restore operator: restores.
	pick := func(c *client, sel ...string) string {
		_, loc, _ := c.do("POST", fmt.Sprintf("/runs/%d/files-pick-restore", runID), url.Values{"path": {"etc"},
			"sel": sel, "agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {"/tmp/r"}})
		return unflash(loc)
	}
	restore := func(c *client, includes string) string {
		_, loc, _ := c.do("POST", fmt.Sprintf("/runs/%d/restore", runID), url.Values{"includes": {includes},
			"agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {"/tmp/r"}})
		return unflash(loc)
	}
	if loc := pick(helpdesk, "etc/backupzit/server.env"); !strings.Contains(loc, "only by an administrator") {
		t.Errorf("helpdesk pick restore of server.env: %s", loc)
	}
	for _, sel := range []string{"etc", "etc/backupzit"} {
		if loc := pick(helpdesk, sel); !strings.Contains(loc, "only an administrator restores") {
			t.Errorf("helpdesk pick restore of %s: %s", sel, loc)
		}
	}
	for _, inc := range []string{"", "/", "/etc", "/etc/backupzit/"} {
		if loc := restore(helpdesk, inc); !strings.Contains(loc, "only an administrator restores") {
			t.Errorf("helpdesk restore of %q: %s", inc, loc)
		}
	}
	if loc := restore(helpdesk, "/etc/backupzit/server.env"); !strings.Contains(loc, "only by an administrator") {
		t.Errorf("helpdesk restore of server.env: %s", loc)
	}
	if loc := pick(helpdesk, "etc/hosts", "etc/backupzit/notes.txt"); !strings.Contains(loc, "Restore queued") {
		t.Errorf("helpdesk pick restore of other files: %s", loc)
	}

	// Administrator: everything as before.
	resp, body = download(admin, "etc/backupzit/server.env")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("DBPASS")) {
		t.Errorf("admin download of server.env: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body = download(admin, "etc")
	if got := zipNames(resp, body); !strings.Contains(got, "etc/backupzit/server.env") {
		t.Errorf("admin zip of etc: %s", got)
	}
	if loc := restore(admin, "/etc"); !strings.Contains(loc, "Restore queued") {
		t.Errorf("admin restore of /etc: %s", loc)
	}
}
