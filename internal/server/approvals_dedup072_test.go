package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// 0.72 review R2-3: two different new users can wait at the same time (the
// same one twice cannot), and a second weakening edit of a job while one
// waits is refused as a whole instead of being half saved.
func TestFourEyesSeparateRequests(t *testing.T) {
	e := setup(t)
	admin, _ := fourEyesPair(t, e)
	create := func(name string) string {
		_, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {name}, "role": {"admin"},
			"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
		return loc
	}
	if loc := create("carol"); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("carol: %s", loc)
	}
	if loc := create("dave"); !strings.Contains(loc, "msg=Waiting") {
		t.Errorf("dave blocked by carol's request: %s", loc)
	}
	if loc := create("carol"); !strings.Contains(loc, "err=") {
		t.Errorf("carol requested twice: %s", loc)
	}

	aid := enrollTestAgent(t, e, "files1")
	tid, _ := e.store.CreateTarget(e.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	a, b := t.TempDir(), t.TempDir()
	jobID, err := e.store.CreateJob(e.ctx, server.Job{AgentID: aid, TargetID: tid, Name: "docs", Paths: []string{a, b}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	edit := func(name, paths string) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/jobs/%d/edit", jobID), url.Values{"name": {name}, "paths": {paths}, "sched_kind": {"manual"}})
		return loc
	}
	if loc := edit("docs", a); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("first weakening: %s", loc)
	}
	if loc := edit("renamed", b); !strings.Contains(loc, "err=") {
		t.Errorf("second weakening accepted: %s", loc)
	}
	if j, _ := e.store.GetJob(e.ctx, jobID); j.Name != "docs" {
		t.Errorf("half saved: name %q", j.Name)
	}
}
