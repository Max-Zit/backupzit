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
	// Restores onto the console's own computer are refused before (U3).
	defer server.UseConsoleHost("console-1")()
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

// 0.76 F1: the folder of the system PostgreSQL is the console's only in a
// backup of the console's host (one that also holds its configuration or
// data folder). A restore operator restores and downloads /var/lib of an
// ordinary PostgreSQL server, or the whole backup; on the console's host
// it stays refused and left out of a ZIP.
func TestFileBrowseSystemPostgreSQLOnlyOnConsoleHost(t *testing.T) {
	e := setup(t)
	// The test agent runs on the same computer: the console is elsewhere.
	defer server.UseConsoleHost("console-elsewhere")()
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/pg?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: targetID, Name: "var", Paths: []string{"/var/lib"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// backup stores a run of the job with /var/lib holding the system
	// PostgreSQL and, for the console's host, its data folder.
	backup := func(consoleHost bool) int64 {
		t.Helper()
		runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
		run, err := e.store.ClaimRun(ctx, a.ID)
		if err != nil || run == nil || run.ID != runID {
			t.Fatalf("claim: %+v %v", run, err)
		}
		be, err := backend.Open(ctx, run.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := repo.Open(ctx, be, repo.Password(""))
		if err != nil {
			if r, err = repo.Init(ctx, be, repo.Password("")); err != nil {
				t.Fatal(err)
			}
		}
		defer r.Close()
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
		lib := []repo.Node{dir("postgresql", dir("17", dir("main", file("PG_VERSION", "PGDATA17")))), dir("misc", file("note.txt", "hello"))}
		if consoleHost {
			lib = append(lib, dir("backupzit", file("secrets.key", "KEY")))
		}
		root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{dir("var", dir("lib", lib...))}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		snID, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now(), Hostname: "db", Paths: []string{"/var/lib"}, Tree: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: snID.String()}); err != nil {
			t.Fatal(err)
		}
		return runID
	}
	pgServer, consoleHost := backup(false), backup(true)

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
	download := func(runID int64, sel ...string) (*http.Response, []byte) {
		v := url.Values{"path": {"var/lib"}, "sel": sel}
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/runs/%d/files-download", e.ts.URL, runID), strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.ts.URL)
		resp, err := helpdesk.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	restore := func(runID int64, includes string) string {
		_, loc, _ := helpdesk.do("POST", fmt.Sprintf("/runs/%d/restore", runID), url.Values{"includes": {includes},
			"agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {"/tmp/r"}})
		return unflash(loc)
	}

	// An ordinary PostgreSQL server.
	for _, inc := range []string{"", "/var", "/var/lib", "/var/lib/postgresql/17/main/PG_VERSION"} {
		if loc := restore(pgServer, inc); !strings.Contains(loc, "Restore queued") {
			t.Errorf("restore of %q of a PostgreSQL server: %s", inc, loc)
		}
	}
	resp, body := download(pgServer, "var/lib")
	if resp.Header.Get("Content-Type") != "application/zip" || !bytes.Contains(body, []byte("PG_VERSION")) {
		t.Errorf("ZIP of /var/lib of a PostgreSQL server: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, body := download(pgServer, "var/lib/postgresql/17/main/PG_VERSION"); resp.StatusCode != http.StatusOK || string(body) != "PGDATA17" {
		t.Errorf("download of PG_VERSION of a PostgreSQL server: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// The console's host.
	for _, inc := range []string{"", "/var/lib"} {
		if loc := restore(consoleHost, inc); !strings.Contains(loc, "only an administrator restores") {
			t.Errorf("restore of %q of the console host: %s", inc, loc)
		}
	}
	for _, inc := range []string{"/var/lib/postgresql", "/var/lib/postgresql/17/main/PG_VERSION"} {
		if loc := restore(consoleHost, inc); !strings.Contains(loc, "only by an administrator") {
			t.Errorf("restore of %q of the console host: %s", inc, loc)
		}
	}
	if loc := restore(consoleHost, "/var/lib/misc"); !strings.Contains(loc, "Restore queued") {
		t.Errorf("restore of another folder of the console host: %s", loc)
	}
	resp, body = download(consoleHost, "var/lib")
	if resp.Header.Get("Content-Type") != "application/zip" || bytes.Contains(body, []byte("PG_VERSION")) || !bytes.Contains(body, []byte("note.txt")) {
		t.Errorf("ZIP of /var/lib of the console host: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, _ := download(consoleHost, "var/lib/postgresql/17/main/PG_VERSION"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("download of PG_VERSION of the console host: %d", resp.StatusCode)
	}

	// 0.76 M2: a backup of only /var/lib/postgresql by the console's own
	// computer (its host name, or one of its addresses) holds the console's
	// database too.
	for _, own := range []func() func(){
		func() func() { return server.UseConsoleHost(strings.ToUpper(a.Hostname) + ".example.lan") },
		func() func() {
			if err := e.store.TouchAgent(ctx, a.ID, api.PollRequest{IPs: []string{"192.0.2.7"}}, "192.0.2.7"); err != nil {
				t.Fatal(err)
			}
			return server.UseConsoleHost("console-elsewhere", "198.51.100.1", "192.0.2.7")
		},
	} {
		undo := own()
		for _, inc := range []string{"/var/lib/postgresql", "/var/lib/postgresql/17/main/PG_VERSION"} {
			if loc := restore(pgServer, inc); !strings.Contains(loc, "the console runs on are for administrators") {
				t.Errorf("restore of %q of the console's own computer: %s", inc, loc)
			}
		}
		if loc := restore(pgServer, "/var/lib"); !strings.Contains(loc, "the console runs on are for administrators") {
			t.Errorf("restore of /var/lib of the console's own computer: %s", loc)
		}
		if loc := restore(pgServer, "/var/lib/misc"); !strings.Contains(loc, "the console runs on are for administrators") {
			t.Errorf("restore of another folder of the console's own computer: %s", loc)
		}
		if resp, _ := download(pgServer, "var/lib/postgresql/17/main/PG_VERSION"); resp.StatusCode != http.StatusSeeOther {
			t.Errorf("download of PG_VERSION of the console's own computer: %d", resp.StatusCode)
		}
		undo()
	}
}
