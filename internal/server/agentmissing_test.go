package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// Agents that are not always on (#84): a laptop away for less than its own
// threshold is not under Needs attention, does not make status.ok false and
// does not mark the daily report; agents_online stays the factual count and
// the metrics carry always_on.
func TestAgentNotAlwaysOn(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	smtpSrv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtpSrv.Close()
	host, port, _ := net.SplitHostPort(smtpSrv.Addr)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"backup@example.com"}, "to": {"it@example.com"}, "daily_report": {"on"}, "daily_hour": {"8"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("email settings: %s", loc)
	}
	for i := 0; i < 2; i++ {
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := e.store.ListAgents(ctx)
	laptop, srv := agents[0], agents[1]
	e.store.SetAgentLabels(ctx, laptop.ID, "Laptop", nil)
	e.store.SetAgentLabels(ctx, srv.ID, "Server", nil)
	setSeen := func(id int64, at time.Time) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `UPDATE agents SET last_seen_at=$2 WHERE id=$1`, id, at); err != nil {
			t.Fatal(err)
		}
	}
	setSeen(laptop.ID, time.Now().Add(-72*time.Hour))
	setSeen(srv.ID, time.Now())

	view := apiToken(t, admin, "viewer")
	status := func() map[string]any {
		t.Helper()
		code, body := apiCall(t, e, view, "GET", "/api/v1/status")
		var st map[string]any
		if code != 200 || json.Unmarshal([]byte(body), &st) != nil {
			t.Fatalf("status: %d %s", code, body)
		}
		return st
	}
	check := func(when string, ok bool, missing float64) {
		t.Helper()
		st := status()
		if st["ok"] != ok || st["agents_missing"] != missing || st["agents_online"] != float64(1) || st["agents"] != float64(2) {
			t.Errorf("%s: status %v", when, st)
		}
		_, _, dash := admin.do("GET", "/", nil)
		if listed := strings.Contains(dash, fmt.Sprintf(`/agents/%d#missing`, laptop.ID)); listed != (missing > 0) {
			t.Errorf("%s: laptop under Needs attention: %v", when, listed)
		}
	}
	setMissing := func(form url.Values) string {
		t.Helper()
		_, loc, _ := admin.do("POST", fmt.Sprintf("/agents/%d/missing", laptop.ID), form)
		return loc
	}

	// Default: away 3 days, so it is missing everywhere.
	check("default", false, 1)
	if _, _, dash := admin.do("GET", "/", nil); !strings.Contains(dash, "agent offline for 3 days") {
		t.Error("dashboard does not say how long the agent is offline")
	}

	// Not always on: never missing, but still offline.
	if loc := setMissing(url.Values{"missing": {"never"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("never: %s", loc)
	}
	check("never", true, 0)
	_, _, page := admin.do("GET", "/agents", nil)
	if !strings.Contains(page, "not always on") {
		t.Error("Agents page does not show the setting")
	}
	_, body := apiCall(t, e, view, "GET", "/api/v1/metrics")
	for _, want := range []string{
		fmt.Sprintf(`backupzit_agent_online{agent_id="%d",agent=%q,version=%q,always_on="false"} 0`, laptop.ID, laptop.Hostname, laptop.Version),
		fmt.Sprintf(`backupzit_agent_online{agent_id="%d",agent=%q,version=%q,always_on="true"} 1`, srv.ID, srv.Hostname, srv.Version),
		fmt.Sprintf(`backupzit_agent_last_seen_timestamp_seconds{agent_id="%d",agent=%q,always_on="false"} `, laptop.ID, laptop.Hostname),
		`backupzit_agents{state="online"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	if _, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/agents/%d", laptop.ID)); !strings.Contains(body, `"online":false`) ||
		!strings.Contains(body, `"missing":false,"missing_after_minutes":0`) {
		t.Errorf("agent: %s", body)
	}
	entries, _ := e.store.ListAudit(ctx, 20)
	audited := false
	for _, x := range entries {
		audited = audited || x.Action == "agent.missing_after" && strings.Contains(x.Detail, "after 15 minutes (default) → never (not always on)")
	}
	if !audited {
		t.Error("change not in the audit log")
	}

	// Its own threshold in days: 2 days is past, 4 days is not.
	setMissing(url.Values{"missing": {"days"}, "missing_days": {"2"}, "missing_hours": {"8"}})
	check("2 days", false, 1)
	if _, body := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/agents/%d", laptop.ID)); !strings.Contains(body, `"missing":true,"missing_after_minutes":2880`) {
		t.Errorf("agent: %s", body)
	}
	setMissing(url.Values{"missing": {"days"}, "missing_days": {"4"}})
	check("4 days", true, 0)
	_, _, page = admin.do("GET", fmt.Sprintf("/agents/%d", laptop.ID), nil)
	if !strings.Contains(page, `value="days" checked`) || !strings.Contains(page, `name="missing_days" min="1" max="365" value="4"`) {
		t.Error("agent page does not show the saved setting")
	}

	// Invalid values are refused and change nothing; a viewer cannot change it.
	for _, v := range []url.Values{{"missing": {"hours"}, "missing_hours": {"0"}}, {"missing": {"days"}, "missing_days": {"400"}}, {"missing": {"weeks"}}} {
		if loc := setMissing(v); !strings.Contains(loc, "err=") {
			t.Errorf("accepted %v", v)
		}
	}
	if a, _ := e.store.GetAgent(ctx, laptop.ID); a.MissingAfter != 4*1440 {
		t.Errorf("setting changed to %d", a.MissingAfter)
	}
	if _, err := e.store.CreateUser(ctx, server.User{Username: "vera", DisplayName: "Vera", Role: "viewer"}, "vera-password-1"); err != nil {
		t.Fatal(err)
	}
	viewer := newClient(t, e)
	viewer.login("vera", "vera-password-1")
	if code, _, _ := viewer.do("POST", fmt.Sprintf("/agents/%d/missing", laptop.ID), url.Values{"missing": {"never"}}); code != http.StatusForbidden {
		t.Errorf("viewer changed the setting: %d", code)
	}
	if code, _, page := viewer.do("GET", fmt.Sprintf("/agents/%d", laptop.ID), nil); code != http.StatusOK || !strings.Contains(page, "missing after 4 days") || strings.Contains(page, `name="missing"`) {
		t.Errorf("viewer page: %d", code)
	}

	// Daily report: the laptop away for 3 of its 4 days is no problem; the
	// server away for 20 minutes is.
	n := server.NewNotifier(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "" })
	day := time.Date(2030, 1, 10, 8, 0, 0, 0, time.Local)
	setSeen(laptop.ID, day.Add(-72*time.Hour))
	setSeen(srv.ID, day.Add(-time.Minute))
	before := len(smtpSrv.Messages())
	n.Pass(ctx, day)
	msgs := smtpSrv.Messages()
	if len(msgs) != before+1 || !strings.Contains(msgs[before].Data, "Daily report 2030-01-10: OK") || strings.Contains(msgs[before].Data, "Laptop") {
		t.Fatalf("daily report with the laptop away: %d messages: %q", len(msgs)-before, msgs[len(msgs)-1].Data)
	}
	day = day.Add(24 * time.Hour)
	setSeen(srv.ID, day.Add(-20*time.Minute))
	n.Pass(ctx, day)
	msgs = smtpSrv.Messages()
	if len(msgs) != before+2 || !strings.Contains(msgs[before+1].Data, "Daily report 2030-01-11: ATTENTION") ||
		!strings.Contains(msgs[before+1].Data, "Agents not seen for too long: Server (20 min)") || strings.Contains(msgs[before+1].Data, "Laptop") {
		t.Fatalf("daily report with the server away: %q", msgs[len(msgs)-1].Data)
	}
}
