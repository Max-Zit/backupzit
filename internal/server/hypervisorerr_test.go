package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
)

// #197: an agent that cannot read its host's VM list says why; the pages
// show it, the last good list stays, and the next good one clears it.
func TestHypervisorErrorShown(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "0.80.0"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	id := agents[len(agents)-1].ID
	poll := func(inv string, errText *string) {
		t.Helper()
		req := api.PollRequest{Hostname: "hv1", OS: "Windows Server 2025", Version: "0.80.0", HypervisorError: errText}
		if inv != "" {
			req.Hypervisor = json.RawMessage(inv)
		}
		if err := e.store.TouchAgent(ctx, id, req, ""); err != nil {
			t.Fatal(err)
		}
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	page := func(p string) string {
		_, _, body := admin.do("GET", p, nil)
		return body
	}
	bad, none := "timed out <b>after</b> 10 minutes", ""
	poll(`{"platform":"hyperv","node":"hv1","guests":[{"vmid":1,"name":"web","node":"hv1"}]}`, &none)
	if strings.Contains(page("/agents"), "VM list failed") {
		t.Fatal("marked without an error")
	}
	poll("", &bad)
	poll("", nil) // the polls in between do not change it
	a, _ := e.store.GetAgent(ctx, id)
	if a.PVE() == nil || len(a.PVE().Guests) != 1 || a.HypervisorError != bad {
		t.Fatalf("list %+v, error %q", a.PVE(), a.HypervisorError)
	}
	for _, p := range []string{"/agents", "/agents/" + itoa(id)} {
		if b := page(p); !strings.Contains(b, "timed out &lt;b&gt;after") {
			t.Errorf("%s does not show the error", p)
		}
	}
	poll(`{"platform":"hyperv","node":"hv1","guests":[]}`, &none)
	if strings.Contains(page("/agents"), "VM list failed") {
		t.Error("still marked after a good list")
	}
}
