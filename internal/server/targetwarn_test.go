package server_test

import (
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// 0.82: a storage target warns when its backups take more than the size an
// administrator set: on the dashboard, in the API and once by email.
func TestTargetSizeWarning(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	mail, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer mail.Close()
	host, port, _ := net.SplitHostPort(mail.Addr)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"backup@example.com"}, "to": {"it@example.com"}, "on_failure": {"on"}})
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)

	// Set while adding the target.
	_, loc, _ := admin.do("POST", "/targets", url.Values{"name": {"cloud"}, "kind": {"local"}, "url": {t.TempDir()}, "warn_size": {"1,5"}, "warn_unit": {"TiB"}})
	targets, _ := e.store.ListTargets(ctx)
	if len(targets) != 1 || targets[0].WarnBytes != 3<<39 {
		t.Fatalf("add with a warning size: %s %+v", loc, targets)
	}
	id := targets[0].ID
	set := func(size, unit string) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/warn-size", id), url.Values{"warn_size": {size}, "warn_unit": {unit}})
		return loc
	}
	for _, bad := range [][2]string{{"x", "GiB"}, {"-5", "GiB"}, {"0.5", "GiB"}, {"1e30", "TiB"}, {"NaN", "GiB"}, {"Inf", "GiB"}, {"5", "MiB"}, {"1.000,5", "GiB"}} {
		if loc := set(bad[0], bad[1]); !strings.Contains(loc, "err=") {
			t.Errorf("%v accepted", bad)
		}
	}
	if x, _ := e.store.GetTarget(ctx, id); x.WarnBytes != 3<<39 {
		t.Fatalf("a refused size changed the warning: %d", x.WarnBytes)
	}

	n := server.NewNotifier(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "https://backup.example" })
	const gib = int64(1) << 30
	report := func(repo string, bytes int64) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, status, snapshot_id, started_at, finished_at, repo_bytes)
			VALUES($1,'backup','manual',$2,$3,'success','abcd',now(),now(),$4)`, agents[0].ID, repo, id, bytes); err != nil {
			t.Fatal(err)
		}
	}
	mails := func() int {
		c := 0
		for _, m := range mail.Messages() {
			if strings.Contains(m.Data, "size warning") {
				c++
			}
		}
		return c
	}
	pass := func(want int, when string) {
		t.Helper()
		n.Pass(ctx, time.Now())
		n.Pass(ctx, time.Now())
		if got := mails(); got != want {
			t.Fatalf("%s: %d size warnings, want %d", when, got, want)
		}
	}
	if loc := set("100", "GiB"); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	pass(0, "without any report")
	report("a", 60*gib)
	pass(0, "below the size")
	report("b", 50*gib) // together 110 GiB
	pass(1, "two repositories together above it")
	last := mail.Messages()[len(mail.Messages())-1].Data
	if !strings.Contains(last, "110.0 GiB") || !strings.Contains(last, "100 GiB") || !strings.Contains(last, "https://backup.example/targets#usage") {
		t.Errorf("message: %s", last)
	}
	_, _, body := admin.do("GET", "/", nil)
	if !strings.Contains(html.UnescapeString(body), "the backups take 110.0 GiB, more than the 100 GiB set for the warning") {
		t.Error("the dashboard does not warn")
	}
	_, _, body = admin.do("GET", "/targets", nil)
	if body = html.UnescapeString(body); !strings.Contains(body, "110 % of the size warning (100 GiB)") || !strings.Contains(body, "above the size warning") || !strings.Contains(body, `class="uc-warn"`) && strings.Contains(body, "usage-chart") {
		t.Error("the storage page does not show the warning")
	}
	tok := apiToken(t, admin, "viewer")
	if _, body := apiCall(t, e, tok, "GET", "/api/v1/storage"); !strings.Contains(body, fmt.Sprintf(`"warn_bytes":%d`, 100*gib)) || !strings.Contains(body, `"over_warn_size":true`) {
		t.Errorf("API: %s", body)
	}
	if _, body := apiCall(t, e, tok, "GET", "/api/v1/metrics"); !strings.Contains(body, fmt.Sprintf(`target="cloud"} %d`, 100*gib)) {
		t.Error("metrics lack the warning size")
	}

	// Retention goes a little below and up again: no second message.
	report("b", 38*gib) // 98
	pass(1, "just below")
	report("b", 45*gib) // 105
	pass(1, "just above again")
	// Clearly below, then above: warned again.
	report("b", 10*gib)
	pass(1, "clearly below")
	report("b", 60*gib)
	pass(2, "above again")
	// Another size warns anew, a larger one does not, none is silent.
	set("110", "GiB")
	pass(3, "another size, still above")
	set("2", "TiB")
	pass(3, "a larger size")
	if loc := set("", "GiB"); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	pass(3, "switched off")
	if _, body := apiCall(t, e, tok, "GET", "/api/v1/storage"); strings.Contains(body, "warn_bytes") {
		t.Errorf("API without a warning: %s", body)
	}

	// Only who may change storage sets it.
	if _, err := e.store.CreateUser(ctx, server.User{Username: "ana", Role: "viewer"}, "ana-password-1"); err != nil {
		t.Fatal(err)
	}
	v := newClient(t, e)
	v.login("ana", "ana-password-1")
	if status, _, _ := v.do("POST", fmt.Sprintf("/targets/%d/warn-size", id), url.Values{"warn_size": {"5"}}); status != 403 {
		t.Errorf("a viewer set the size: %d", status)
	}
}
