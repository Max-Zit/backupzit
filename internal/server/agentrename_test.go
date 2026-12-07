package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// 0.71 S25: Connect offers the backups of a removed agent to the current
// agent with the same name, a name the agent reports itself. A host name
// change is audited, the Agents page shows the name the agent enrolled
// with, and the Connect confirmation warns.
func TestAgentRenameAuditedAndConnectWarns(t *testing.T) {
	x := newRemoveEnv(t, "test")
	ctx := x.e.ctx
	if _, loc, _ := x.admin.do("POST", fmt.Sprintf("/agents/%d/delete", x.agentID), url.Values{"backups": {"keep"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	// Another computer enrolls under its own name, then reports the name of
	// the removed one.
	token, _, _ := x.e.store.CreateEnrollmentToken(ctx, time.Hour)
	var enrolled api.EnrollResponse
	post := func(p, auth string, body, out any) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", x.e.ts.URL+p, bytes.NewReader(b))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := x.e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
		if out != nil {
			json.NewDecoder(resp.Body).Decode(out)
		}
	}
	post(api.PathEnroll, "", api.EnrollRequest{Token: token, Hostname: "LAPTOP-9", OS: "Windows 11", Arch: "amd64", Version: "test"}, &enrolled)
	auth := enrolled.AgentUUID + ":" + enrolled.Secret
	post(api.PathPoll, auth, api.PollRequest{Hostname: "LAPTOP-9", OS: "Windows 11", Version: "test"}, nil)
	renames := func() []string {
		list, _ := x.e.store.ListAudit(ctx, 100)
		var out []string
		for _, a := range list {
			if a.Action == "agent.rename" && strings.Contains(a.Detail, "LAPTOP-9") {
				out = append(out, a.Detail)
			}
		}
		return out
	}
	if r := renames(); len(r) != 0 {
		t.Fatalf("rename audited without a change: %v", r)
	}
	_, _, page := x.admin.do("GET", "/agents", nil)
	if strings.Contains(page, "enrolled as") || strings.Contains(page, "/adopt") {
		t.Fatal("marked or offered before the name changed")
	}
	post(api.PathPoll, auth, api.PollRequest{Hostname: x.host, OS: "Windows 11", Version: "test"}, nil)
	post(api.PathPoll, auth, api.PollRequest{Hostname: x.host, OS: "Windows 11", Version: "test"}, nil)
	if r := renames(); len(r) != 1 || !strings.Contains(r[0], "reports the host name "+x.host+" (was LAPTOP-9, enrolled as LAPTOP-9)") {
		t.Fatalf("rename audit %v", r)
	}
	_, _, page = x.admin.do("GET", "/agents", nil)
	page = html.UnescapeString(page)
	for _, want := range []string{"/adopt", "enrolled as LAPTOP-9", "the current agent with this name enrolled as LAPTOP-9",
		"The current agent with that name enrolled as LAPTOP-9 and reports this name only since"} {
		if !strings.Contains(page, want) {
			t.Errorf("agents page lacks %q", want)
		}
	}
}
