package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// #204: a reviewed amount of new data can be accepted as usual, only on
// request, only when it was why the backup was flagged, and with four-eyes
// approval as a request of its own.
func TestAcceptVolume(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	const gib = int64(1) << 30
	backup := func(added int64) int64 {
		id := x.done(t, job)
		x.exec(t, `UPDATE runs SET stats=jsonb_build_object('files',20000,'files_new',10,'bytes_added',$2::bigint,'bytes_stored',($2::bigint/2)) WHERE id=$1`, id, added)
		if err := x.store.CheckAnomalyForTest(x.ctx, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	path := fmt.Sprintf("/jobs/%d", job)
	held := func() bool {
		j, _ := x.store.GetJob(x.ctx, job)
		return j.RetentionHold
	}
	page := func() (string, string) {
		_, _, p := x.admin.do("GET", path, nil)
		m := reviewedField.FindStringSubmatch(p)
		if m == nil {
			t.Fatal("no form")
		}
		return p, m[1]
	}
	release := func(c *client, accept string) string {
		_, reviewed := page()
		_, loc, _ := c.do("POST", path+"/release-hold", url.Values{"reviewed": {reviewed}, "accept_volume": {accept}, "reauth_password": {"admin-pass-123"}})
		return unflash(loc)
	}
	for range 5 {
		backup(gib / 2)
	}
	if held() {
		t.Fatal("ordinary backups flagged")
	}
	// Reviewed without the choice: the next one is flagged again.
	for range 2 {
		backup(131 * gib)
		if !held() {
			t.Fatal("not flagged")
		}
		if p, _ := page(); !strings.Contains(p, `name="accept_volume"`) || strings.Contains(p, `name="accept_volume" value="1" checked`) {
			t.Error("the choice is missing or on by default")
		}
		if loc := release(x.admin, ""); !strings.Contains(loc, "Retention resumed") || held() {
			t.Fatalf("release: %s", loc)
		}
	}
	backup(131 * gib)
	if loc := release(x.admin, "1"); !strings.Contains(loc, "Retention resumed") {
		t.Fatalf("release: %s", loc)
	}
	backup(141 * gib)
	if held() {
		t.Error("flagged again although the amount was accepted")
	}
	backup(400 * gib)
	if !held() {
		t.Error("three times the accepted amount is not flagged")
	}
	admin, admin2 := fourEyesPair(t, x.env)
	if loc := release(admin, "1"); !strings.Contains(loc, "Waiting for approval") {
		t.Fatalf("request: %s", loc)
	}
	_, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, x.env, "job.release_hold_volume")), url.Values{})
	if held() {
		t.Fatalf("approved: %s", unflash(loc))
	}
	backup(410 * gib)
	if held() {
		t.Error("the approved amount is flagged")
	}
	// Flagged for something else: no choice.
	x.flag(t, job)
	if p, _ := page(); strings.Contains(p, `name="accept_volume"`) {
		t.Error("the choice is offered for a backup flagged for another reason")
	}
}
