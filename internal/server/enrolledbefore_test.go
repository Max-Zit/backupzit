package server_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
)

// #121, #122: the Agents page showed "enrolled before" with a zero date and
// a link to /agents/remove/0 on every agent. Only a computer whose older
// entry is offline gets it, and the link names that older entry.
func TestEnrolledBeforeOnlyForARealOlderEntry(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	for i := 0; i < 3; i++ {
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := e.store.ListAgents(ctx)
	if len(agents) != 3 {
		t.Fatalf("%d agents", len(agents))
	}
	set := func(id int64, host string, seen, enrolled time.Time) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `UPDATE agents SET hostname=$2, last_seen_at=$3, enrolled_at=$4 WHERE id=$1`, id, host, seen, enrolled); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	a, b, c := agents[0], agents[1], agents[2]
	set(a.ID, "PC-A", now, now.Add(-48*time.Hour))
	set(b.ID, "PC-B", now, now.Add(-24*time.Hour))
	set(c.ID, "PC-C", now, now.Add(-1*time.Hour))
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, page := admin.do("GET", "/agents", nil)
	if strings.Contains(page, "enrolled before") || strings.Contains(page, "/agents/remove/0") {
		t.Fatal("the Agents page warns about an older entry although every computer has one entry")
	}
	// PC-A enrolled again: its old entry (a) is offline, the new one (c) online.
	set(a.ID, "PC-A", now.Add(-72*time.Hour), now.Add(-48*time.Hour))
	set(c.ID, "PC-A", now, now.Add(-1*time.Hour))
	_, _, page = admin.do("GET", "/agents", nil)
	if n := strings.Count(page, ">enrolled before<"); n != 1 {
		t.Errorf("%d warnings, want one (on the new entry of PC-A)", n)
	}
	if !strings.Contains(page, fmt.Sprintf(`href="/agents/remove/%d"`, a.ID)) || strings.Contains(page, "/agents/remove/0") {
		t.Error("the warning does not link to the removal of the old entry")
	}
	if strings.Contains(page, "0000-") || strings.Contains(page, "0001-") {
		t.Error("a zero date is shown")
	}
}
