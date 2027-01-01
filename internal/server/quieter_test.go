package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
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
