package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// atOnce runs f n times at the same moment and returns how often it is true.
func atOnce(n int, f func(i int) bool) int {
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if f(i) {
				ok.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return int(ok.Load())
}

// What may happen once happens once, also when it is asked for many times at
// the same moment.
func TestOnceMeansOnce(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	const n, pw = 12, "correct-horse-9"

	// A single-use enrollment code.
	single, err := e.store.CreateSingleUseToken(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got := atOnce(n, func(int) bool { _, err := agent.Enroll(ctx, e.ts.URL, single, e.fp, "test"); return err == nil }); got != 1 {
		t.Errorf("a single-use code enrolled %d agents", got)
	}

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	time.Sleep(1100 * time.Millisecond)

	// A queued run of a job.
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	agents, _ := e.store.ListAgents(ctx)
	job, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, Name: "files", AgentID: agents[0].ID, TargetID: target, Paths: []string{"/etc"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := atOnce(n, func(int) bool { _, err := e.store.QueueBackup(ctx, job, "manual"); return err == nil }); got != 1 {
		t.Errorf("%d runs of one job queued at once", got)
	}

	// Finishing a VM that runs from its backup.
	var vm int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at, details)
		VALUES($1,'vm-instant','manual','r',$2,'success','ab',now(),now(),'{"state":"running","instant_vmid":105,"name":"x"}') RETURNING id`, agents[0].ID, target).Scan(&vm); err != nil {
		t.Fatal(err)
	}
	if got := atOnce(n, func(i int) bool { _, err := e.store.QueueInstantEnd(ctx, vm, i%2 == 0, "local"); return err == nil }); got != 1 {
		t.Errorf("a VM is finished or discarded %d times", got)
	}

	// An approval.
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"third"}, "role": {"admin"}, "password": {pw}, "password2": {pw}})
	var id int64
	if err := e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	b := newClient(t, e)
	b.login("admin2", pw)
	if got := atOnce(n, func(int) bool {
		_, loc, _ := b.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}})
		return strings.Contains(loc, "msg=")
	}); got != 1 {
		t.Errorf("one request was approved %d times", got)
	}
}
