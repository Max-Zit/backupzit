package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #145: MySQL/MariaDB tables backed up without their data. They are kept
// in the job's excludes as database.table patterns, refused for other
// engines, with log backups and for agents before 0.72.0, sent to the
// agent with full backups and shown on the run and restore pages.
func TestSQLTablesWithoutData(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "local", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, p string, body any, out any) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, e.ts.URL+p, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil {
			json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	poll := func(version string) *api.Run {
		var pr api.PollResponse
		call("POST", api.PathPoll, api.PollRequest{Hostname: "db1", OS: "Debian GNU/Linux 12", Arch: "amd64", Version: version}, &pr)
		return pr.Run
	}
	poll("test")
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]
	form := url.Values{"name": {"my"}, "kind": {"sql"}, "sql_engine": {"mysql"}, "agent_id": {fmt.Sprint(a.ID)}, "target_id": {fmt.Sprint(target)},
		"sched_kind": {"manual"}, "keep_last": {"3"}}
	refused := func(what string, f url.Values) {
		t.Helper()
		if _, loc, _ := admin.do("POST", "/jobs", f); !strings.Contains(loc, "err=") {
			t.Errorf("%s accepted: %s", what, loc)
		}
	}
	bad := url.Values{}
	for k, v := range form {
		bad[k] = v
	}
	bad.Set("sql_nodata", "sessions")
	refused("pattern without database", bad)
	bad.Set("sql_nodata", "shop.sessions")
	bad.Set("sql_log_minutes", "15")
	refused("tables without data with log backups", bad)
	bad.Del("sql_log_minutes")
	bad.Set("sql_engine", "postgres")
	refused("tables without data for PostgreSQL", bad)

	form.Set("sql_nodata", "shop.sessions\r\n*.cache_*\r\n")
	if _, loc, _ := admin.do("POST", "/jobs", form); !strings.Contains(loc, "msg=") {
		t.Fatalf("create job: %s", loc)
	}
	jobs, _ := e.store.ListJobs(ctx)
	my := jobs[0]
	if !slices.Equal(my.Excludes, []string{"shop.sessions", "*.cache_*"}) {
		t.Fatalf("excludes %q", my.Excludes)
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d", my.ID), nil); !strings.Contains(body, "Tables without data") || !strings.Contains(body, "*.cache_*") {
		t.Error("job page without the tables without data")
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", my.ID), nil); !strings.Contains(body, `name="sql_nodata"`) || !strings.Contains(body, "shop.sessions\n*.cache_*") {
		t.Error("edit form without the tables without data")
	}

	full, _ := e.store.QueueBackup(ctx, my.ID, "manual")
	r := poll("test")
	if r == nil || r.ID != full || r.SQL == nil || !slices.Equal(r.SQL.NoData, my.Excludes) {
		t.Fatalf("backup run: %+v %+v", r, r.SQL)
	}
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	details := fmt.Sprintf(`{"sql":{"engine":"mysql","kind":"full","databases":[{"name":"shop","file":"/x/shop.sql","size":1000,"first_lsn":"mysql-bin.000003:157","last_lsn":"mysql-bin.000003:157","start":%q,"finish":%q,"data_excluded":["cache_page","sessions"]}]}}`,
		t0.Add(-time.Second).Format(time.RFC3339), t0.Format(time.RFC3339))
	if c := call("POST", fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, full), api.RunResult{Status: api.StatusSuccess, SnapshotID: strings.Repeat("c3", 32), Details: json.RawMessage(details)}, nil); c != 200 {
		t.Fatalf("finish: %d", c)
	}
	_, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", full), nil)
	if !strings.Contains(body, "without data:") || !strings.Contains(body, "restored without data:") || !strings.Contains(body, "cache_page, sessions") {
		t.Error("run page or restore form does not name the tables restored without data")
	}

	// An agent before 0.72.0 would dump the rows: no run, and no such job.
	poll("0.71.0")
	old, _ := e.store.QueueBackup(ctx, my.ID, "manual")
	if r := poll("0.71.0"); r != nil {
		t.Fatalf("old agent got the run: %+v", r)
	}
	if run, _ := e.store.GetRun(ctx, old); run.Status != api.StatusFailed || !strings.Contains(run.Message, "0.72.0") {
		t.Errorf("run for an old agent: %s %q", run.Status, run.Message)
	}
	form.Set("name", "my2")
	refused("tables without data for an old agent", form)
	form.Del("sql_nodata")
	if _, loc, _ := admin.do("POST", "/jobs", form); !strings.Contains(loc, "msg=") {
		t.Errorf("job without tables without data for an old agent refused: %s", loc)
	}
}
