package server_test

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// What ends a warning asks for the password, also of an operator, who confirms
// with their own.
func TestWarningsEndWithPassword(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir(), WarnBytes: 5 << 30})
	if err != nil {
		t.Fatal(err)
	}
	addUser(t, e, "olga", "operator")
	op, admin := newClient(t, e), newClient(t, e)
	op.login("olga", "correct-horse-9")
	admin.login("admin", "admin-pass-123")

	missing := func(v url.Values) (string, string) {
		v.Set("unconfirmed", "1")
		_, loc, page := op.do("POST", fmt.Sprintf("/agents/%d/missing", agents[0].ID), v)
		return unflash(loc), page
	}
	after := func() int {
		a, err := e.store.GetAgent(ctx, agents[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		return a.MissingAfter
	}
	if got, _ := missing(url.Values{"missing": {"days"}, "missing_days": {"2"}}); got != "Saved." {
		t.Fatalf("two days: %s", got)
	}
	if _, page := missing(url.Values{"missing": {"never"}}); after() != 2880 || !strings.Contains(page, `name="reauth_password"`) || !strings.Contains(page, `name="missing" value="never"`) {
		t.Errorf("never, not confirmed: %d", after())
	}
	if got, _ := missing(url.Values{"missing": {"never"}, "confirm": {"1"}, "reauth_password": {"wrong-pass-1"}}); after() != 2880 || !strings.Contains(got, "password is wrong") {
		t.Errorf("never, wrong password: %d %s", after(), got)
	}
	if got, _ := missing(url.Values{"missing": {"never"}, "confirm": {"1"}, "reauth_password": {"correct-horse-9"}}); after() != -1 {
		t.Errorf("never, confirmed by the operator: %d %s", after(), got)
	}
	if got, _ := missing(url.Values{"missing": {"never"}}); got != "Saved." {
		t.Errorf("never again: %s", got)
	}

	size := func(v url.Values) string {
		v.Set("unconfirmed", "1")
		_, _, page := admin.do("POST", fmt.Sprintf("/targets/%d/warn-size", tid), v)
		return page
	}
	bytes := func() int64 {
		x, err := e.store.GetTarget(ctx, tid)
		if err != nil {
			t.Fatal(err)
		}
		return int64(x.WarnBytes)
	}
	if size(url.Values{"warn_size": {"6"}, "warn_unit": {"GiB"}}); bytes() != 6<<30 {
		t.Errorf("another size: %d", bytes())
	}
	if page := size(url.Values{"warn_size": {""}, "warn_unit": {"GiB"}}); bytes() != 6<<30 || !strings.Contains(page, `name="reauth_password"`) {
		t.Errorf("off, not confirmed: %d", bytes())
	}
	if size(url.Values{"warn_size": {""}, "warn_unit": {"GiB"}, "confirm": {"1"}, "reauth_password": {"admin-pass-123"}}); bytes() != 0 {
		t.Errorf("off, confirmed: %d", bytes())
	}
}

// A block is lifted after a confirmation, also the one of an IPv6 network as
// the page lists it.
func TestUnblockFromPage(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	const v6 = "2001:db8:1:2::/64"
	for _, ip := range []string{v6, "203.0.113.9"} {
		if _, err := e.pool.Exec(e.ctx, `INSERT INTO login_blocks(ip, until) VALUES($1, now()+interval '1 hour')`, ip); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (s string) {
		if err := e.pool.QueryRow(e.ctx, `SELECT COALESCE(string_agg(ip, ' ' ORDER BY ip),'') FROM login_blocks`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	both := left()
	if _, _, page := admin.do("GET", "/settings/security", nil); !strings.Contains(page, `name="ip" value="`+v6+`"`) {
		t.Fatal("the page does not list the network")
	}
	for _, ip := range []string{v6, "all"} {
		if _, _, page := admin.do("POST", "/settings/unblock", url.Values{"ip": {ip}, "unconfirmed": {"1"}}); left() != both || !strings.Contains(page, `name="reauth_password"`) {
			t.Errorf("%s: lifted without a confirmation: %s", ip, left())
		}
	}
	if _, loc, _ := admin.do("POST", "/settings/unblock", url.Values{"ip": {"nonsense/64"}}); !strings.Contains(unflash(loc), "invalid address") {
		t.Errorf("nonsense: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/unblock", url.Values{"ip": {v6}}); left() != "203.0.113.9" {
		t.Errorf("IPv6 network not lifted: %s, %s", left(), unflash(loc))
	}
	if admin.do("POST", "/settings/unblock", url.Values{"ip": {"all"}}); left() != "" {
		t.Errorf("left: %s", left())
	}
	// From a blocked address nothing is lifted; the page names the ways out.
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO login_blocks(ip, until) VALUES('127.0.0.1', now()+interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", "/settings/unblock", url.Values{"ip": {"all"}}); left() != "127.0.0.1" || !strings.Contains(unflash(loc), "another address") || !strings.Contains(unflash(loc), "--unblock-ip") {
		t.Errorf("from the blocked address: %s, %s", left(), unflash(loc))
	}
}

// The mail about a block names the ways to lift it.
func TestBlockMailNamesTheWayOut(t *testing.T) {
	e := setup(t)
	smtp, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtp.Close()
	host, port, _ := net.SplitHostPort(smtp.Addr)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"backup@example.com"}, "to": {"it@example.com"}, "on_failure": {"on"}})
	e.srv.NotifyBlock("2001:db8:1:2::/64")
	msgs := smtp.Messages()
	if len(msgs) != 1 || !strings.Contains(strings.ReplaceAll(msgs[0].Data, "=\r\n", ""), "backupzit-server --unblock-ip 2001:db8:1:2::/64") {
		t.Errorf("mail: %+v", msgs)
	}
}
