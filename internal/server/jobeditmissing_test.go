package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// A ticked VM that the host does not list right now (migrated to another
// node, not reported yet) stays ticked in the job form: saving the form for
// another change must not drop it from the job.
func TestJobEditKeepsVMsTheHostDoesNotList(t *testing.T) {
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
	poll := func(inv string) {
		b, _ := json.Marshal(api.PollRequest{Hostname: "pve", Version: "test", Hypervisor: json.RawMessage(inv)})
		req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	poll(`{"node":"pve","guests":[{"vmid":100,"name":"web","type":"qemu","node":"pve"},{"vmid":101,"name":"db","type":"qemu","node":"pve"}]}`)
	agents, _ := e.store.ListAgents(ctx)
	form := url.Values{"name": {"vms"}, "kind": {"vm"}, "agent_id": {fmt.Sprint(agents[0].ID)}, "target_id": {fmt.Sprint(target)},
		"vm_mode": {"selected"}, "vms": {"100", "101"}, "sched_kind": {"manual"}}
	if _, loc, _ := admin.do("POST", "/jobs", form); !strings.Contains(loc, "msg=") {
		t.Fatalf("create job: %s", loc)
	}
	jobs, _ := e.store.ListJobs(ctx)
	// VM 101 moved to another node: this host lists only 100 now.
	poll(`{"node":"pve","guests":[{"vmid":100,"name":"web","type":"qemu","node":"pve"}]}`)
	code, _, body := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobs[0].ID), nil)
	if code != 200 || !strings.Contains(body, `name="vms" value="101" checked`) || !strings.Contains(body, "not on the host now") {
		t.Fatalf("the edit form drops VM 101 the host does not list (%d)", code)
	}
}
