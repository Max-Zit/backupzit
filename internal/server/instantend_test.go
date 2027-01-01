package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// fixF is a console with one agent and a storage target.
type fixF struct {
	*env
	agentID, target int64
	cfg             *agent.Config
}

func newFixF(t *testing.T) *fixF {
	e := setup(t)
	token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
	cfg, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, "0.88.0")
	if err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(e.ctx)
	target, err := e.store.CreateTarget(e.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return &fixF{env: e, agentID: agents[0].ID, target: target, cfg: cfg}
}

// exec runs a statement of the test.
func (x *fixF) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := x.pool.Exec(x.ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

// id runs a statement that returns an ID.
func (x *fixF) id(t *testing.T, q string, args ...any) (id int64) {
	t.Helper()
	if err := x.pool.QueryRow(x.ctx, q, args...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A finished instant recovery is at its end also when the VM did not start
// again, and one whose agent can report nothing any more can be forgotten.
func TestInstantRecoveryEnds(t *testing.T) {
	x := newFixF(t)
	instant := func() int64 {
		return x.id(t, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at, details)
			VALUES($1,'vm-instant','manual','r',$2,'success','ab',now(),now(),'{"state":"running","instant_vmid":105,"name":"web","node":"n1"}') RETURNING id`, x.agentID, x.target)
	}
	state := func(id int64) (s string) {
		if err := x.pool.QueryRow(x.ctx, `SELECT details->>'state' FROM runs WHERE id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, c := range []struct{ status, want string }{{api.StatusFailed, "running"}, {api.StatusWarning, "finished"}, {api.StatusSuccess, "finished"}} {
		vm := instant()
		end := x.id(t, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, started_at, vm_restore)
			VALUES($1,'vm-instant-finish','manual','r',$2,'running',now(),jsonb_build_object('instant_run',$3::bigint)) RETURNING id`, x.agentID, x.target, vm)
		if err := x.store.FinishRun(x.ctx, x.agentID, end, api.RunResult{Status: c.status, Message: "m"}); err != nil {
			t.Fatal(err)
		}
		if got := state(vm); got != c.want {
			t.Errorf("after a finish with %s: %q, want %q", c.status, got, c.want)
		}
	}

	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	vm := instant()
	forget := func(pw string) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/instant-forget", vm), url.Values{"reauth_password": {pw}})
		return loc
	}
	if _, _, page := admin.do("GET", fmt.Sprintf("/runs/%d", vm), nil); !strings.Contains(page, "/instant-forget") {
		t.Error("the run page does not offer to forget the VM")
	}
	if loc := forget("wrong"); !strings.Contains(loc, "err=") || state(vm) != "running" {
		t.Errorf("forgotten without the password: %s", loc)
	}
	busy := x.id(t, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, vm_restore)
		VALUES($1,'vm-instant-finish','manual','r',$2,'queued',jsonb_build_object('instant_run',$3::bigint)) RETURNING id`, x.agentID, x.target, vm)
	if loc := forget("admin-pass-123"); !strings.Contains(loc, "err=") || state(vm) != "running" {
		t.Errorf("forgotten while a finish waits: %s", loc)
	}
	x.exec(t, `UPDATE runs SET status='failed', finished_at=now() WHERE id=$1`, busy)
	if loc := forget("admin-pass-123"); !strings.Contains(loc, "msg=") || state(vm) != "forgotten" {
		t.Errorf("not forgotten: %s, %s", loc, state(vm))
	}
	var n int
	if err := x.pool.QueryRow(x.ctx, `SELECT count(*) FROM audit_log WHERE action='restore.vm-instant-forget'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("audit entries: %d %v", n, err)
	}
}
