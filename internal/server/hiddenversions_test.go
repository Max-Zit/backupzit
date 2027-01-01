package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
)

// #130 V3: "Delete hidden old versions" on an S3 target counts the old versions
// of files without a current version below its repositories and deletes
// them after the administrator confirms; repositories in use, other
// folders and immutable targets stay untouched.
func TestFreeHiddenVersions(t *testing.T) {
	f := newS3Fixture(t, true)
	e, ctx := f.e, f.e.ctx
	hide := func(key string) {
		t.Helper()
		if _, err := f.mc.PutObject(ctx, "backups", key, strings.NewReader("old data"), 8, minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := f.mc.RemoveObject(ctx, "backups", key, minio.RemoveObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	versionsBelow := func(prefix string) int {
		t.Helper()
		n := 0
		for obj := range f.mc.ListObjects(ctx, "backups", minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: true}) {
			if obj.Err != nil {
				t.Fatal(obj.Err)
			}
			n++
		}
		return n
	}
	hide(f.prefix(t) + "data/zz/pruned") // a delete before 0.71
	hide("files/unknown/data/x")         // a folder no repository of the console uses
	hide("elsewhere/data/x")             // outside the target's folder
	inRepo := f.versions(t)

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	path := fmt.Sprintf("/targets/%d/versions", f.targetID)
	if _, _, b := admin.do("GET", "/targets", nil); !strings.Contains(b, `href="`+path+`"`) {
		t.Fatal("the storage list does not link the page")
	}
	if code, _, b := admin.do("GET", path, nil); code != 200 || !strings.Contains(b, "Count hidden versions") {
		t.Fatalf("page: %d", code)
	}
	code, _, b := admin.do("POST", path, url.Values{})
	if code != 200 || !strings.Contains(b, "Found: 2 old versions and delete markers of 1 files") || !strings.Contains(b, `name="confirm"`) {
		t.Fatalf("preview: %d %s", code, b)
	}
	if f.versions(t) != inRepo {
		t.Fatal("the preview deleted something")
	}
	free := func(pw string) string {
		t.Helper()
		_, loc, _ := admin.do("POST", path, url.Values{"confirm": {"1"}, "reauth_password": {pw}})
		loc, _ = url.QueryUnescape(loc)
		return loc
	}
	if loc := free("wrong"); !strings.Contains(loc, "err=") {
		t.Fatalf("free with a wrong password: %s", loc)
	}
	if loc := free("admin-pass-123"); !strings.Contains(loc, "msg=") {
		t.Fatalf("free: %s", loc)
	}
	detail := waitAudit(t, e, "storage.free_versions", "freed ")
	if !strings.Contains(detail, "freed 2 old versions and delete markers") || strings.Contains(detail, "problems") {
		t.Errorf("result %q", detail)
	}
	if n := f.versions(t); n != inRepo-2 {
		t.Errorf("%d versions below the repository, want %d", n, inRepo-2)
	}
	if versionsBelow("files/unknown/") != 2 || versionsBelow("elsewhere/") != 2 {
		t.Error("versions outside the console's repositories were deleted")
	}
	r := f.openRepo(t, false) // the repository itself is untouched
	if sns, err := r.ListSnapshots(ctx); err != nil || len(sns) != 1 {
		t.Errorf("snapshots after freeing: %d %v", len(sns), err)
	}
	_ = r.Close()

	// A viewer cannot use it; an immutable target does not offer it.
	if _, err := e.store.CreateUser(ctx, server.User{Username: "viewer1", DisplayName: "Viewer", Role: "viewer"}, "viewer-pass-123"); err != nil {
		t.Fatal(err)
	}
	viewer := newClient(t, e)
	viewer.login("viewer1", "viewer-pass-123")
	if code, _, _ := viewer.do("POST", path, url.Values{}); code != 403 {
		t.Errorf("viewer: %d", code)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE storage_targets SET s3_lock_days=30 WHERE id=$1`, f.targetID); err != nil {
		t.Fatal(err)
	}
	if _, _, b := admin.do("GET", path, nil); !strings.Contains(b, "Not available on this storage") || strings.Contains(b, "Count hidden versions") {
		t.Error("an immutable target offers freeing hidden versions")
	}
	if _, loc, _ := admin.do("POST", path, url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("immutable target: %s", loc)
	}
}

// V3: the console backup repository opens with the console backup key
// (0.70), not with the storage's recovery key: freeing used to fail there.
// A console without that key skips the repository with a note.
func TestFreeHiddenVersionsConsoleRepo(t *testing.T) {
	f := newS3Fixture(t, true)
	e, ctx := f.e, f.e.ctx
	const key = "console-backup-key-for-the-test-0123456789"
	be, err := backend.Open(ctx, "s3://"+f.s3.Host+"/backups/files/backupzit-console?tls=false", backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(key))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	const hidden = "files/backupzit-console/data/zz/pruned"
	if _, err := f.mc.PutObject(ctx, "backups", hidden, strings.NewReader("old data"), 8, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.mc.RemoveObject(ctx, "backups", hidden, minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	versions := func() int {
		n := 0
		for obj := range f.mc.ListObjects(ctx, "backups", minio.ListObjectsOptions{Prefix: hidden, WithVersions: true}) {
			if obj.Err != nil {
				t.Fatal(obj.Err)
			}
			n++
		}
		return n
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	path := fmt.Sprintf("/targets/%d/versions", f.targetID)
	free := func() {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			_, loc, _ := admin.do("POST", path, url.Values{"confirm": {"1"}, "reauth_password": {"admin-pass-123"}})
			loc, _ = url.QueryUnescape(loc)
			if strings.Contains(loc, "msg=") {
				return
			}
			if !strings.Contains(loc, "already being freed") || time.Now().After(deadline) {
				t.Fatalf("free: %s", loc)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	free()
	detail := waitAudit(t, e, "storage.free_versions", "freed ")
	if !strings.Contains(detail, "backupzit-console?tls=false: skipped: the console backup key is not set") || strings.Contains(detail, "problems") {
		t.Errorf("without the console backup key: %q", detail)
	}
	if versions() != 2 {
		t.Error("the skipped console backup repository was changed")
	}

	if err := e.store.SetSetting(ctx, "console_backup_key", key); err != nil {
		t.Fatal(err)
	}
	free()
	detail = waitAudit(t, e, "storage.free_versions", "freed 2 ")
	if strings.Contains(detail, "problems") || strings.Contains(detail, "skipped") {
		t.Errorf("with the console backup key: %q", detail)
	}
	if n := versions(); n != 0 {
		t.Errorf("%d hidden versions left in the console backup repository", n)
	}
}
