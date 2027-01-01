package server_test

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// #230: a folder copied by hand to another storage is offered while the old
// storage is still in the console; a storage added with another recovery key
// says so; the old storage names the jobs that use it.
func TestMoveToAnotherStorage(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	// the old and the new storage are added with the form, as he does
	add := func(name, prefix, key string) server.Target {
		_, loc, _ := admin.do("POST", "/targets", url.Values{"name": {name}, "kind": {"s3"}, "s3_endpoint": {s3.Host}, "s3_bucket": {"backups"}, "s3_prefix": {prefix}, "s3_http": {"on"},
			"s3_access_key": {"AK"}, "s3_secret_key": {"SK"}, "encrypted": {"on"}, "recovery_key": {key}, "s3_uploads": {"4"}, "reauth_password": {"admin-pass-123"}})
		ts, _ := e.store.ListTargets(ctx)
		for _, x := range ts {
			if x.Name == name {
				full, err := e.store.GetTarget(ctx, x.ID)
				if err != nil {
					t.Fatal(err)
				}
				return full
			}
		}
		t.Fatal("not added: ", unflash(loc))
		return server.Target{}
	}
	old := add("old", "files", "")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.87.1"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	o := backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"}
	src := t.TempDir()
	backup := func(target int64, name string, key string, runs int) (int64, string) {
		job, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: target, Name: name, Paths: []string{src}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		var u string
		for i := range runs {
			_ = os.WriteFile(filepath.Join(src, "f.txt"), []byte(fmt.Sprint("version ", i)), 0o600)
			id, _ := e.store.QueueBackup(ctx, job, "manual")
			run, err := e.store.ClaimRun(ctx, a.ID)
			if err != nil || run == nil {
				t.Fatal(err)
			}
			u = run.RepoURL
			be, err := backend.Open(ctx, u, o)
			if err != nil {
				t.Fatal(err)
			}
			r, err := repo.Open(ctx, be, repo.Password(key))
			if err != nil && name == "old job" && i == 0 {
				r, err = repo.Init(ctx, be, repo.Password(key))
			}
			if err != nil {
				t.Logf("%s: the backup cannot open the repository: %v", name, err)
				_ = e.store.FinishRun(ctx, a.ID, id, api.RunResult{Status: api.StatusFailed, Message: err.Error()})
				return job, u
			}
			sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Hostname: a.Hostname, Tags: []string{fmt.Sprintf("job:%d", job)}})
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
			if err := e.store.FinishRun(ctx, a.ID, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: json.RawMessage(`{"files":1}`)}); err != nil {
				t.Fatal(err)
			}
		}
		return job, u
	}
	oldJob, oldURL := backup(old.ID, "old job", old.RecoveryKey, 3)
	rsync := func(to string) {
		from, _ := backend.Open(ctx, oldURL, o)
		dst, err := backend.Open(ctx, to, o)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"config", "data", "index", "snapshots", "keys"} {
			names := []string{d}
			if d != "config" {
				names, _ = from.List(ctx, d)
			}
			for _, f := range names {
				b, err := from.Load(ctx, f)
				if err != nil {
					t.Fatal(err)
				}
				if err := dst.Save(ctx, f, b); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	moved := strings.Replace(oldURL, "/backups/files/", "/backups/moved/", 1)
	rsync(moved)
	rsync(strings.Replace(oldURL, "/backups/files/", "/backups/wrong/", 1))
	scan := func(id int64) string {
		_, _, b := admin.do("GET", fmt.Sprintf("/targets/%d/scan", id), nil)
		return html.UnescapeString(b)
	}
	want := func(step, got string, texts ...string) {
		t.Helper()
		for _, x := range texts {
			if !strings.Contains(got, x) {
				t.Errorf("%s: %q is missing in\n%s", step, x, got)
			}
		}
	}
	wrong := add("wrong key", "wrong", "")
	want("another recovery key", scan(wrong.ID), "Folders of enrolled agents that cannot be read", "encrypted with another recovery key", "add the storage again with the recovery key")
	nw := add("new", "moved", old.RecoveryKey)
	newJob, _ := backup(nw.ID, "new job", nw.RecoveryKey, 1)
	page := scan(nw.ID)
	want("old storage still there", page, "The console knows these backups from old.", "Add 3 restore points to ", `name="is_copy"`)
	u, _ := url.Parse(moved)
	form := url.Values{"agent_dir": {path.Base(u.Path)}, "agent_id": {fmt.Sprint(a.ID)}, "copied": {"1"}}
	_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/import", nw.ID), form)
	want("not confirmed", unflash(loc), "Confirm that the folder is a copy")
	imported := func() (out []server.Run) {
		runs, err := e.store.ListRuns(ctx, server.RunFilter{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range runs {
			if x.Trigger == "imported" {
				out = append(out, x)
			}
		}
		return out
	}
	// Without "copied" only backups no storage lists are added: none.
	_, loc, _ = admin.do("POST", fmt.Sprintf("/targets/%d/import", nw.ID), url.Values{"agent_dir": form["agent_dir"], "agent_id": form["agent_id"]})
	want("not as copied", unflash(loc), "No backups were added")
	if n := len(imported()); n != 0 {
		t.Fatalf("%d backups added without the confirmation", n)
	}
	form.Set("is_copy", "1")
	_, loc, _ = admin.do("POST", fmt.Sprintf("/targets/%d/import", nw.ID), form)
	want("added", unflash(loc), "3 restore points added")
	want("added once", scan(nw.ID), "already in the console: 1.")
	if _, loc, _ = admin.do("POST", fmt.Sprintf("/targets/%d/import", nw.ID), form); len(imported()) != 3 {
		t.Fatalf("added twice: %s", unflash(loc))
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d", newJob), nil)
	want("page of the new job", page, "3 more of this computer on this storage are not of this job")
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d", oldJob), nil)
	if strings.Contains(page, "are not of this job") {
		t.Error("the old job speaks of restore points on another storage")
	}

	// The old storage names its job, and the store refuses too.
	_, loc, _ = admin.do("POST", fmt.Sprintf("/targets/%d/delete", old.ID), url.Values{"reauth_password": {"admin-pass-123"}, "confirm": {"1"}})
	want("storage in use", unflash(loc), "The storage is used by jobs: old job.")
	if err := e.store.DeleteTarget(ctx, old.ID); err == nil || err.Error() != "target is used by jobs; delete them first" {
		t.Fatalf("delete a storage in use: %v", err)
	}
	admin.do("POST", fmt.Sprintf("/jobs/%d/delete", oldJob), url.Values{})
	_, loc, _ = admin.do("POST", fmt.Sprintf("/targets/%d/delete", old.ID), url.Values{"reauth_password": {"admin-pass-123"}, "confirm": {"1"}})
	want("old storage removed", unflash(loc), "Storage target removed")
	want("still listed once", scan(nw.ID), "already in the console: 1.")

	be, err := backend.Open(ctx, moved, o)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password(nw.RecoveryKey))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, x := range imported() {
		if _, err := e.store.QueueRestore(ctx, x.ID, a.ID, t.TempDir(), nil, false); err != nil {
			t.Errorf("restore of an old backup: %v", err)
		}
		if _, err := r.LoadSnapshot(ctx, x.SnapshotID); err != nil {
			t.Error(err)
		}
	}
}

// The storage list has a button for a new target; the form is a page of its own
// that only those who may add one see, and a mistake leads back to it.
func TestNewStoragePage(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, b := admin.do("GET", "/targets", nil); !strings.Contains(b, `href="/targets/new"`) || strings.Contains(b, `name="s3_bucket"`) {
		t.Error("the list has no button, or still the form")
	}
	if code, _, b := admin.do("GET", "/targets/new", nil); code != 200 || !strings.Contains(b, `name="s3_bucket"`) {
		t.Errorf("the form: %d", code)
	}
	if _, loc, _ := admin.do("POST", "/targets", url.Values{"name": {"x"}, "kind": {"s3"}}); !strings.HasPrefix(loc, "/targets/new?err=") && !strings.Contains(loc, "/targets/new?err=") {
		t.Errorf("a mistake leads to %s", loc)
	}
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"vera"}, "role": {"viewer"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	vera := newClient(t, e)
	vera.login("vera", "correct-horse-9")
	if _, _, b := vera.do("GET", "/targets", nil); strings.Contains(b, "/targets/new") {
		t.Error("a viewer gets the button")
	}
	if code, _, b := vera.do("GET", "/targets/new", nil); code == 200 && strings.Contains(b, `name="s3_bucket"`) {
		t.Error("a viewer gets the form")
	}
}

// Jobs, agents and users have their forms on pages of their own too.
func TestNewPages(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"vera"}, "role": {"viewer"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	vera := newClient(t, e)
	vera.login("vera", "correct-horse-9")
	for _, c := range []struct{ list, form, viewer string }{
		{"/jobs", "New backup job", ""},
		{"/agents", `action="/agents/token"`, "Downloads"},
		{"/users", `name="password2"`, ""},
	} {
		if _, _, b := admin.do("GET", c.list, nil); !strings.Contains(b, `href="`+c.list+`/new"`) || (c.list != "/jobs" && strings.Contains(b, c.form)) {
			t.Errorf("%s: no button, or still the form", c.list)
		}
		if code, _, b := admin.do("GET", c.list+"/new", nil); code != 200 || !strings.Contains(b, c.form) {
			t.Errorf("%s/new: %d", c.list, code)
		}
		code, _, b := vera.do("GET", c.list+"/new", nil)
		if c.viewer == "" && code == 200 || c.viewer != "" && (code != 200 || !strings.Contains(b, c.viewer) || strings.Contains(b, c.form)) {
			t.Errorf("%s/new as a viewer: %d", c.list, code)
		}
	}
	if _, loc, _ := admin.do("POST", "/users", url.Values{"password": {"a"}, "password2": {"b"}}); !strings.Contains(loc, "/users/new?err=") {
		t.Errorf("a mistake with a user leads to %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/jobs", url.Values{"name": {"x"}, "kind": {"files"}}); !strings.Contains(loc, "/jobs/new?err=") {
		t.Errorf("a mistake with a job leads to %s", loc)
	}
}
