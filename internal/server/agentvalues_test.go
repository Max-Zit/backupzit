package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// Values one agent reports must not blind the console for the others.
func TestHostileAgentValues(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	var ids []int64
	for range 2 {
		if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := e.store.ListAgents(ctx)
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	run := func(a int64, kind, details string) int64 {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at, details, notified, chat_notified)
			VALUES($1::bigint,$2,'manual','repo'||$1::bigint::text,$3,'success','',now(),now(),$4::jsonb,true,true) RETURNING id`, a, kind, target, details).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	finish := func(a int64, res api.RunResult) server.Run {
		t.Helper()
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, started_at) VALUES($1::bigint,'backup','manual','repo'||$1::bigint::text,$2,'running',now()) RETURNING id`, a, target).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := e.store.FinishRun(ctx, a, id, res); err != nil {
			t.Fatal(err)
		}
		r, err := e.store.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// VMs running from a backup.
	run(ids[0], "vm-instant", `{"state":"running","instant_vmid":"99999999999999999999","name":"bad"}`)
	run(ids[0], "vm-instant", `{"state":"running","instant_vmid":"x","name":"bad"}`)
	run(ids[1], "vm-instant", `{"state":"running","instant_vmid":105,"name":"good"}`)
	vms, err := e.store.RunningInstantVMs(ctx)
	if err != nil || len(vms) != 3 || vms[2].VMID != 105 {
		t.Errorf("VMs running from a backup: %+v %v", vms, err)
	}
	// Data checks: missing backups of the other agent's repository.
	missing := run(ids[1], "backup", `{}`)
	run(ids[0], "repo-check", `{"missing_snapshots":1,"missing_runs":["x"]}`)
	run(ids[0], "repo-check", `{"missing_snapshots":1,"missing_runs":"5"}`)
	run(ids[1], "repo-check", fmt.Sprintf(`{"missing_snapshots":1,"missing_runs":[%d]}`, missing))
	// Leftovers.
	if _, err := e.pool.Exec(ctx, `UPDATE agents SET leftovers='null'::jsonb WHERE id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SaveLeftoversForTest(ctx, ids[1], `[{"platform":"proxmox","kind":"snapshot","vm":"100","name":"backupzit-x","created":"2026-01-01T00:00:00Z"}]`); err != nil {
		t.Fatal(err)
	}
	if n := e.store.CountLeftoversForTest(ctx); n != 1 {
		t.Errorf("%d leftovers listed, want the other agent's one", n)
	}
	if err := e.store.SaveLeftoversForTest(ctx, ids[0], `null`); err != nil {
		t.Fatal(err)
	}
	if n := e.store.CountLeftoversForTest(ctx); n != 1 {
		t.Errorf("%d leftovers after an agent sent null", n)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, body := admin.do("GET", "/", nil); !strings.Contains(body, "backups missing from the immutable storage: 1") {
		t.Error("the dashboard does not list the backups missing for the other agent")
	}
	// Sizes: the sum of a shared target.
	const gib = uint64(1) << 30
	finish(ids[1], api.RunResult{Status: api.StatusSuccess, SnapshotID: "ab", RepoBytes: 10 * gib, StorageTotal: 100 * gib, StorageFree: 60 * gib})
	finish(ids[0], api.RunResult{Status: api.StatusSuccess, SnapshotID: "cd", RepoBytes: 1<<63 + 5, StorageTotal: 1<<63 + 5, StorageFree: 1})
	finish(ids[0], api.RunResult{Status: api.StatusSuccess, SnapshotID: "ce", RepoBytes: 1, StorageTotal: gib, StorageFree: 2 * gib})
	if used, err := e.store.StorageUsageForTest(ctx, target); err != nil || used != 10*gib+1 {
		t.Errorf("used space %d %v", used, err)
	}
	// The message.
	r := finish(ids[0], api.RunResult{Status: api.StatusWarning, Message: strings.Repeat("\xff", 3<<20) + "\x00"})
	if len(r.Message) > 17<<10 || strings.Contains(r.Message, "\x00") {
		t.Errorf("message of %d bytes kept", len(r.Message))
	}
}

// A mail the server refuses for its content must not hold up the others.
func TestRefusedMailDoesNotBlockOthers(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	smtp, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtp.Close()
	smtp.RefuseData("virus-test")
	host, port, _ := net.SplitHostPort(smtp.Addr)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"b@example.com"}, "to": {"it@example.com"}, "on_failure": {"on"}})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	for i := range 130 { // more than one pass takes
		msg := "virus-test"
		if i >= 120 {
			msg = fmt.Sprintf("disk full %d", i)
		}
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, status, message, started_at, finished_at, notified, chat_notified)
			VALUES($1,'backup','schedule','r','failed',$2,now(),now()-make_interval(mins => 200-$3::int),false,true)`, agents[0].ID, msg, i); err != nil {
			t.Fatal(err)
		}
	}
	n := server.NewNotifier(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "https://b" })
	n.Pass(ctx, time.Now())
	n.Pass(ctx, time.Now())
	got := 0
	for _, m := range smtp.Messages() {
		if strings.Contains(m.Data, "disk full") {
			got++
		}
	}
	if got != 10 {
		t.Errorf("%d of 10 other alerts sent", got)
	}
	var open int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE NOT notified`).Scan(&open)
	if open != 120 {
		t.Errorf("%d refused alerts still open, want 120", open)
	}
}
