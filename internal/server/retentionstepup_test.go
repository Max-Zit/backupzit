package server_test

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.78 S3: without four-eyes approval, an edit that shortens the retention
// of a job or of a job for several agents asks for the password (or the
// two-factor code); a longer retention and other edits ask nothing. With
// four-eyes approval the shorter retention waits for a second user as
// before, without a password.
func TestShorterRetentionNeedsStepUp(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	// Four-eyes approval needs a second administrator.
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create admin2: %s", loc)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	tid, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: filepath.Join(t.TempDir(), "nas")})
	src := t.TempDir()
	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: tid, Name: "docs", Paths: []string{src}, Enabled: true,
		Schedule: `{"kind":"manual"}`, Retention: repo.RetentionPolicy{KeepLast: 5, KeepDaily: 7}})
	if err != nil {
		t.Fatal(err)
	}
	edit := func(v url.Values) string {
		v.Set("name", "docs")
		v.Set("paths", src)
		v.Set("sched_kind", "manual")
		_, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), v)
		return loc
	}
	keep := func() repo.RetentionPolicy {
		j, _ := e.store.GetJob(ctx, jobID)
		return j.Retention
	}

	_, _, page := admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil)
	if !strings.Contains(page, `name="reauth_password"`) || !strings.Contains(page, "shorten the retention") {
		t.Error("the edit form has no confirmation field for a shorter retention")
	}
	if loc := edit(url.Values{"keep_last": {"2"}, "keep_daily": {"7"}}); !strings.Contains(loc, "err=") {
		t.Fatalf("shorter retention without the password: %s", loc)
	}
	if r := keep(); r.KeepLast != 5 {
		t.Fatalf("shorter retention saved without the password: %+v", r)
	}
	if loc := edit(url.Values{"keep_last": {"2"}, "keep_daily": {"7"}, "reauth_password": {"wrong-pass-1"}}); !strings.Contains(loc, "err=") {
		t.Fatalf("shorter retention with a wrong password: %s", loc)
	}
	if loc := edit(url.Values{"keep_last": {"2"}, "keep_daily": {"7"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("shorter retention with the password: %s", loc)
	}
	if r := keep(); r.KeepLast != 2 || r.KeepDaily != 7 {
		t.Fatalf("shorter retention not saved: %+v", r)
	}
	// Longer, or the same: nothing asked.
	if loc := edit(url.Values{"keep_last": {"9"}, "keep_daily": {"7"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("longer retention: %s", loc)
	}
	if loc := edit(url.Values{"keep_last": {"9"}, "keep_daily": {"7"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("same retention: %s", loc)
	}
	if r := keep(); r.KeepLast != 9 {
		t.Fatalf("longer retention not saved: %+v", r)
	}

	// A job for several agents.
	if _, loc, _ := admin.do("POST", "/jobs", url.Values{"name": {"Docs"}, "agent_id": {"group:all"}, "target_id": {fmt.Sprint(tid)},
		"kind": {"files"}, "paths": {"{users}/Documents"}, "keep_last": {"7"}, "sched_kind": {"manual"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create group: %s", loc)
	}
	groups, _ := e.store.ListJobGroups(ctx)
	gid := groups[0].ID
	editGroup := func(v url.Values) string {
		v.Set("name", "Docs")
		v.Set("scope", "all")
		v.Set("paths", "{users}/Documents")
		v.Set("sched_kind", "manual")
		_, loc, _ := admin.do("POST", fmt.Sprintf("/job-groups/%d/edit", gid), v)
		return loc
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/job-groups/%d/edit", gid), nil)
	if !strings.Contains(page, `name="reauth_password"`) || !strings.Contains(page, "shorten the retention") {
		t.Error("the group edit form has no confirmation field for a shorter retention")
	}
	if loc := editGroup(url.Values{"keep_last": {"3"}}); !strings.Contains(loc, "err=") {
		t.Fatalf("group: shorter retention without the password: %s", loc)
	}
	if g, _ := e.store.GetJobGroup(ctx, gid); g.Retention.KeepLast != 7 {
		t.Fatalf("group: shorter retention saved without the password: %+v", g.Retention)
	}
	if loc := editGroup(url.Values{"keep_last": {"3"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("group: shorter retention with the password: %s", loc)
	}
	if g, _ := e.store.GetJobGroup(ctx, gid); g.Retention.KeepLast != 3 {
		t.Fatalf("group: shorter retention not saved: %+v", g.Retention)
	}

	// Four-eyes approval: held for a second user, no password asked.
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	if loc := edit(url.Values{"keep_last": {"1"}, "keep_daily": {"7"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("four-eyes: shorter retention not held: %s", loc)
	}
	if r := keep(); r.KeepLast != 9 {
		t.Fatalf("four-eyes: shorter retention saved before approval: %+v", r)
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/jobs/%d/edit", jobID), nil)
	if strings.Contains(page, "shorten the retention") {
		t.Error("with four-eyes approval the form still asks for a password for a shorter retention")
	}
}
