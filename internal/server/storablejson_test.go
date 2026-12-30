package server_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"

	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// wildNumbers is JSON that takes 9 bytes a number and is written out by
// PostgreSQL with 100,000 digits each.
func wildNumbers(before, after string) json.RawMessage {
	return json.RawMessage(before + strings.TrimSuffix(strings.Repeat("1e100000,", 20), ",") + after)
}

// What an agent reports is stored without numbers PostgreSQL would write
// out with thousands of digits, in every column it can fill.
func TestAgentReportsWithHugeNumbers(t *testing.T) {
	x := newRemoveEnv(t, "0.85.0")
	ctx := x.e.ctx
	poll := func(disks, hv json.RawMessage) {
		t.Helper()
		if code := x.call("POST", api.PathPoll, api.PollRequest{Hostname: "PC-17", OS: "Windows 11", Version: "0.85.0", Disks: disks, Hypervisor: hv}, nil); code != 200 {
			t.Fatalf("poll: %d", code)
		}
	}
	poll(json.RawMessage(`[{"number":0,"size":1000,"partitions":[],"new_field":7}]`), json.RawMessage(`{"node":"pve1","guests":[{"vmid":100,"name":"web"}],"storage":["local"]}`))
	a, _ := x.e.store.GetAgent(ctx, x.agentID)
	if len(a.Disks()) != 1 || a.PVE() == nil || a.PVE().Guests[0].Name != "web" {
		t.Fatalf("ordinary lists not stored: %s %s", a.Inventory, a.Hypervisor)
	}
	poll(wildNumbers(`[{"number":0,"size":2000,"partitions":[],"x":[`, `]}]`), wildNumbers(`{"node":"pve2","guests":[],"storage":[],"x":[`, `]}`))
	a, _ = x.e.store.GetAgent(ctx, x.agentID)
	if len(a.Inventory) > 1000 || len(a.Hypervisor) > 1000 || a.Disks()[0].Size != 2000 || a.PVE().Node != "pve2" {
		t.Errorf("lists with other fields: %d and %d bytes stored", len(a.Inventory), len(a.Hypervisor))
	}
	poll(json.RawMessage(`[{"number":0,"size":1e100000}]`), json.RawMessage(`[1e100000]`))
	if b, _ := x.e.store.GetAgent(ctx, x.agentID); string(b.Inventory) != string(a.Inventory) || string(b.Hypervisor) != string(a.Hypervisor) {
		t.Error("a list that cannot be decoded replaced the stored one")
	}

	jobs, _ := x.e.store.ListJobs(ctx)
	runID, _ := x.e.store.QueueBackup(ctx, jobs[0].ID, "manual")
	if _, err := x.e.store.ClaimRun(ctx, x.agentID); err != nil {
		t.Fatal(err)
	}
	if err := x.e.store.FinishRun(ctx, x.agentID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: "abc",
		Stats: wildNumbers(`{"files":[`, `]}`), Details: wildNumbers(`{"guests":[],"x":[`, `]}`)}); err != nil {
		t.Fatal(err)
	}
	run, err := x.e.store.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Stats) != 0 || len(run.Details) != 0 || len(run.Errors) != 2 || run.SnapshotID != "abc" {
		t.Errorf("run: %d bytes of statistics, %d of details, errors %q", len(run.Stats), len(run.Details), run.Errors)
	}
}

// Rows stored by an earlier version are cleaned when the console starts.
func TestStoredHugeNumbersAreDropped(t *testing.T) {
	x := newRemoveEnv(t, "0.85.0")
	ctx := x.e.ctx
	wild, fine := string(wildNumbers(`{"a":{"b":[`, `]}}`)), `{"a":[1.5e-7,18446744073709551615,-3,"1e100000"],"b":0}`
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := x.e.pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	runs, err := x.e.store.ListRuns(ctx, server.RunFilter{})
	if err != nil || len(runs) < 3 {
		t.Fatalf("%d runs, %v", len(runs), err)
	}
	host, err := x.e.store.CreateVMwareHost(ctx, server.VMwareHost{Name: "esx", Address: "10.9.9.9", Username: "root", Password: "x"})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE agents SET inventory=$1::text::jsonb, hypervisor='[0e-16000]'`, wild)
	exec(`UPDATE vmware_hosts SET inventory=$1::text::jsonb`, wild)
	exec(`UPDATE runs SET stats=$1::text::jsonb, details=$1::text::jsonb`, fine)
	exec(`UPDATE runs SET stats=$2::text::jsonb, details=$2::text::jsonb WHERE id=$1`, runs[0].ID, wild)
	exec(`DELETE FROM schema_migrations WHERE name='115_json_numbers.sql'`)
	pool, err := server.OpenDB(ctx, x.e.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	a, err := x.e.store.GetAgent(ctx, x.agentID)
	if err != nil || len(a.Inventory) != 0 || len(a.Hypervisor) != 0 {
		t.Errorf("agent: %d and %d bytes, %v", len(a.Inventory), len(a.Hypervisor), err)
	}
	if h, err := x.e.store.GetVMwareHost(ctx, host); err != nil || len(h.Inventory) != 0 {
		t.Errorf("VMware connection: %d bytes, %v", len(h.Inventory), err)
	}
	// The runs are left to the background, newest first: the start does not
	// wait for them.
	if n := x.e.count(t, `SELECT count(*) FROM runs WHERE pg_column_size(stats) > 0 AND stats @? '$.a.b[*] ? (@ > 1e50)'`); n != 1 {
		t.Errorf("%d unreadable runs after the migration, want 1", n)
	}
	exec(`INSERT INTO runs(id, agent_id, kind, status, trigger, repo_url, stats) SELECT 5000, id, 'backup', 'success', 'manual', '', $1::text::jsonb FROM agents`, wild)
	exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id < 5000 AND NEW.stats IS NULL THEN RAISE 'stop'; END IF; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER refuse BEFORE UPDATE ON runs FOR EACH ROW EXECUTE FUNCTION refuse()`)
	below, done, err := x.e.store.CleanRunNumbersForTest(ctx, 2)
	if err == nil || done || below != runs[0].ID+1 {
		t.Errorf("stopped at %d, done %v, %v; want %d", below, done, err, runs[0].ID+1)
	}
	if n := x.e.count(t, `SELECT count(*) FROM runs WHERE id=5000 AND stats IS NULL`); n != 1 {
		t.Error("the newest run was not the first")
	}
	exec(`DROP TRIGGER refuse ON runs`)
	if _, done, err = x.e.store.CleanRunNumbersForTest(ctx, 2); err != nil || !done {
		t.Errorf("going on: done %v, %v", done, err)
	}
	bad, _ := x.e.store.GetRun(ctx, runs[0].ID)
	if len(bad.Stats) != 0 || len(bad.Details) != 0 || len(bad.Errors) != 2 {
		t.Errorf("run: %d and %d bytes, errors %q", len(bad.Stats), len(bad.Details), bad.Errors)
	}
	if good, _ := x.e.store.GetRun(ctx, runs[1].ID); len(good.Stats) == 0 || len(good.Details) == 0 || len(good.Errors) != 0 {
		t.Errorf("an ordinary run was changed: %s %s %q", good.Stats, good.Details, good.Errors)
	}
}

// Runs the console cannot read wait; the alerts of the others go out.
func TestAlertsPassUnreadableRuns(t *testing.T) {
	x := newRemoveEnv(t, "0.85.0")
	ctx := x.e.ctx

	exec := func(q string) {
		t.Helper()
		if _, err := x.e.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE runs SET notified=true, chat_notified=true`)
	exec(`INSERT INTO runs(agent_id, kind, status, trigger, repo_url, queued_at, finished_at) SELECT id, 'backup', 'failed', 'manual', '', 'infinity', now() - interval '1 hour' FROM agents, generate_series(1, 100)`)
	exec(`INSERT INTO runs(agent_id, kind, status, trigger, repo_url, finished_at, message) SELECT id, 'backup', 'failed', 'manual', '', now(), 'the readable one' FROM agents`)
	n := server.NewNotifier(x.e.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "https://b" })
	for range 2 {
		c, cancel := context.WithTimeout(ctx, time.Minute)
		n.Alerts(c, time.Now())
		cancel()
	}
	var left int
	if err := x.e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE NOT notified AND message='the readable one'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("the failed run behind 100 unreadable ones was not reported (%v)", err)
	}
}
