package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
)

// V3/V4: with four-eyes approval on, "Delete hidden old versions" and deleting a
// repository without restore points wait for a second user, like deleting
// restore points: the requester still confirms with password, the approver
// confirms too, and nothing is deleted before the approval.
func TestStorageFreeVersionsAndRepoDeleteNeedApproval(t *testing.T) {
	f := newS3Fixture(t, true)
	e, ctx := f.e, f.e.ctx
	const pw = "correct-horse-9"
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"}, "password": {pw}, "password2": {pw}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create admin2: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	admin2 := newClient(t, e)
	if !admin2.login("admin2", pw) {
		t.Fatal("login admin2")
	}
	pending := func() int64 {
		var id int64
		e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' ORDER BY id DESC LIMIT 1`).Scan(&id)
		return id
	}
	post := func(c *client, p string, v url.Values) string {
		t.Helper()
		_, loc, _ := c.do("POST", p, v)
		loc, _ = url.QueryUnescape(loc)
		return loc
	}
	hidden := f.prefix(t) + "data/zz/pruned"
	if _, err := f.mc.PutObject(ctx, "backups", hidden, strings.NewReader("old data"), 8, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.mc.RemoveObject(ctx, "backups", hidden, minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	before := f.versions(t)

	// Delete hidden old versions.
	versionsPath := fmt.Sprintf("/targets/%d/versions", f.targetID)
	if loc := post(admin, versionsPath, url.Values{"confirm": {"1"}, "reauth_password": {"wrong"}}); !strings.Contains(loc, "err=") || pending() != 0 {
		t.Fatalf("free with a wrong password: %s", loc)
	}
	if loc := post(admin, versionsPath, url.Values{"confirm": {"1"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("free not held for approval: %s", loc)
	}
	id := pending()
	if id == 0 || f.versions(t) != before {
		t.Fatalf("approval %d; versions %d, want %d", id, f.versions(t), before)
	}
	if loc := post(admin2, fmt.Sprintf("/approvals/%d/approve", id), url.Values{"unconfirmed": {"1"}}); !strings.Contains(loc, "err=") || f.versions(t) != before {
		t.Fatalf("approved without the approver's password: %s", loc)
	}
	if loc := post(admin2, fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=Approved") {
		t.Fatalf("approve: %s", loc)
	}
	if detail := waitAudit(t, e, "storage.free_versions", "freed 2 "); strings.Contains(detail, "problems") {
		t.Errorf("result %q", detail)
	}
	if n := f.versions(t); n != before-2 {
		t.Errorf("versions after the approval: %d, want %d", n, before-2)
	}

	// Delete the repository once it has no restore point left.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, f.runID); err != nil {
		t.Fatal(err)
	}
	r := f.openRepo(t, false)
	if err := r.RemoveSnapshot(ctx, f.snap); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	delPath := fmt.Sprintf("/targets/%d/repos/delete", f.targetID)
	if loc := post(admin, delPath, url.Values{"repo": {f.repoURL}, "reauth_password": {"wrong"}}); !strings.Contains(loc, "err=") || pending() != 0 {
		t.Fatalf("delete with a wrong password: %s", loc)
	}
	if loc := post(admin, delPath, url.Values{"repo": {f.repoURL}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("delete not held for approval: %s", loc)
	}
	id = pending()
	if id == 0 || f.versions(t) == 0 {
		t.Fatal("deleted before the approval")
	}
	if _, _, b := admin2.do("GET", "/approvals", nil); !strings.Contains(b, "Delete a repository without restore points") {
		t.Error("the approvals page does not name the request")
	}
	if loc := post(admin2, fmt.Sprintf("/approvals/%d/approve", id), url.Values{"reauth_password": {pw}}); !strings.Contains(loc, "msg=Approved") {
		t.Fatalf("approve: %s", loc)
	}
	waitAudit(t, e, "storage.repo_delete", "repository deleted")
	if n := f.versions(t); n != 0 {
		t.Errorf("%d versions left below the deleted repository", n)
	}
}
