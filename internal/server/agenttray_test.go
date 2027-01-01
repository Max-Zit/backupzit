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

	"github.com/max-zit/backupzit/internal/api"
)

// #146: the console's choice for a Windows agent's tray icon goes out with
// every poll; nil (no choice) leaves it to the installation (HIDETRAY).
// The agent's report is shown on its page, a change is audited, only
// Windows agents take it, viewers cannot change it, and new Windows agents
// hide the icon when the console says so.
func TestAgentTrayIcon(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	enroll := func(host, osName string) (int64, func(*bool) api.PollResponse) {
		t.Helper()
		creds, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: host, OS: osName, Arch: "amd64", Version: "0.72.0"})
		if err != nil {
			t.Fatal(err)
		}
		poll := func(hidden *bool) api.PollResponse {
			t.Helper()
			b, _ := json.Marshal(api.PollRequest{Hostname: host, OS: osName, Arch: "amd64", Version: "0.72.0", TrayHidden: hidden})
			req, _ := http.NewRequest("POST", e.ts.URL+api.PathPoll, bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+creds.AgentUUID+":"+creds.Secret)
			resp, err := e.ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out api.PollResponse
			if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
				t.Fatalf("poll: %d", resp.StatusCode)
			}
			return out
		}
		poll(nil)
		var id int64
		agents, _ := e.store.ListAgents(ctx)
		for _, a := range agents {
			if a.Hostname == host {
				id = a.ID
			}
		}
		return id, poll
	}
	yes := true
	win, poll := enroll("pc-01", "Windows 11 Pro")
	if r := poll(&yes); r.HideTray != nil { // installed with HIDETRAY=1
		t.Fatalf("a choice sent without one: %v", *r.HideTray)
	}
	a, _ := e.store.GetAgent(ctx, win)
	if a.HideTray != nil || a.TrayHidden == nil || !*a.TrayHidden {
		t.Fatalf("stored %v %v", a.HideTray, a.TrayHidden)
	}
	page := func(id int64) string {
		_, _, b := admin.do("GET", fmt.Sprint("/agents/", id), nil)
		return b
	}
	if b := page(win); !strings.Contains(b, `id="tray"`) || !strings.Contains(b, "The icon is hidden on the computer now.") || !strings.Contains(b, `value="installed" checked`) {
		t.Fatal("agent page without the tray state")
	}

	set := func(c *client, id int64, v string) int {
		code, _, _ := c.do("POST", fmt.Sprintf("/agents/%d/tray", id), url.Values{"tray": {v}})
		return code
	}
	set(admin, win, "show")
	if r := poll(&yes); r.HideTray == nil || *r.HideTray {
		t.Fatalf("show not sent: %v", r.HideTray)
	}
	set(admin, win, "nonsense")
	if a, _ := e.store.GetAgent(ctx, win); a.HideTray == nil || *a.HideTray {
		t.Fatal("an unknown choice changed the setting")
	}
	set(admin, win, "hide")
	if r := poll(&yes); r.HideTray == nil || !*r.HideTray {
		t.Fatal("hide not sent")
	}
	set(admin, win, "installed")
	if r := poll(&yes); r.HideTray != nil {
		t.Fatal("as installed still sends a choice")
	}
	audits := 0
	list, _ := e.store.ListAudit(ctx, 100)
	for _, x := range list {
		if x.Action == "agent.tray" {
			audits++
		}
	}
	if audits != 3 {
		t.Errorf("%d audit entries, want 3", audits)
	}

	// Linux has no tray icon: no panel, no change.
	lin, _ := enroll("srv-01", "Ubuntu 24.04.1 LTS")
	if strings.Contains(page(lin), `id="tray"`) {
		t.Error("tray panel on a Linux agent")
	}
	set(admin, lin, "hide")
	if a, _ := e.store.GetAgent(ctx, lin); a.HideTray != nil {
		t.Error("a Linux agent took a tray choice")
	}

	// Viewers cannot change it.
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"vera"}, "password": {"viewer-pass-123"}, "password2": {"viewer-pass-123"}, "role": {"viewer"}})
	viewer := newClient(t, e)
	viewer.login("vera", "viewer-pass-123")
	if code := set(viewer, win, "hide"); code != 403 {
		t.Errorf("viewer: %d", code)
	}
	if code, _, _ := viewer.do("POST", "/agents/tray-default", url.Values{"hide_tray": {"1"}}); code != 403 {
		t.Errorf("viewer default: %d", code)
	}

	// New Windows agents hide the icon when the console says so; other
	// systems get no choice.
	admin.do("POST", "/agents/tray-default", url.Values{"hide_tray": {"1"}})
	if _, _, b := admin.do("GET", "/agents/new", nil); !strings.Contains(b, `name="hide_tray" value="1" checked`) {
		t.Error("default not shown as on")
	}
	win2, poll2 := enroll("pc-02", "Windows 10 Enterprise")
	if r := poll2(nil); r.HideTray == nil || !*r.HideTray {
		t.Error("new Windows agent not hidden")
	}
	if a, _ := e.store.GetAgent(ctx, win2); a.HideTray == nil || !*a.HideTray {
		t.Error("new Windows agent stored without the choice")
	}
	lin2, _ := enroll("srv-02", "Debian GNU/Linux 13")
	if a, _ := e.store.GetAgent(ctx, lin2); a.HideTray != nil {
		t.Error("new Linux agent got a tray choice")
	}
	admin.do("POST", "/agents/tray-default", url.Values{})
	win3, _ := enroll("pc-03", "Windows 11 Pro")
	if a, _ := e.store.GetAgent(ctx, win3); a.HideTray != nil {
		t.Error("default off still hides")
	}
}
