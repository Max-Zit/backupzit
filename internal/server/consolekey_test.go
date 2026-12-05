package server_test

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// A1: on a storage without encryption, a console backup from before 0.69
// held the console's secrets in plain form. The next console backup deletes
// it and makes an encrypted one with the console backup's own key.
func TestConsoleBackupOnUnencryptedStorage(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("plain")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "plain", Kind: "s3", URL: "s3://" + s3.Host + "/plain?tls=false", S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "s3://" + s3.Host + "/plain/backupzit-console?tls=false"
	be, _ := backend.Open(ctx, repoURL, backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	old, err := repo.Init(ctx, be) // no password: unencrypted, as before 0.69
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := old.SaveBlob(ctx, repo.DataBlob, []byte("secrets in plain form")); err != nil || old.Flush(ctx) != nil {
		t.Fatal(err)
	}
	old.Close()
	data := t.TempDir()
	mustWriteFile(t, filepath.Join(data, server.SecretKeyFile), "secret key bytes", 0o600)
	mustWriteFile(t, filepath.Join(data, "cert.pem"), "pinned certificate", 0o644)
	mustWriteFile(t, filepath.Join(data, "key.pem"), "certificate key", 0o600)
	e.srv.StartConsoleBackup(ctx, data)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/console", url.Values{"enabled": {"on"}, "target_id": {fmt.Sprint(targetID)}, "hour": {"3"}, "keep": {"2"}})
	if _, loc, _ := admin.do("POST", "/settings/console/run", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("backup: %s", loc)
	}
	be2, _ := backend.Open(ctx, repoURL, backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	if _, err := repo.Open(ctx, be2); !errors.Is(err, repo.ErrPasswordRequired) {
		t.Errorf("the console backup is not encrypted now: %v", err)
	}
	names, _ := be2.List(ctx, "data")
	for _, n := range names {
		b, _ := be2.Load(ctx, n)
		if strings.Contains(string(b), "secrets in plain form") {
			t.Errorf("the plain console backup data is still there: %s", n)
		}
	}
}

// 0.70 review R3: 0.69 gave a console backup made with the storage's
// recovery key a key file for the console backup key, but kept its master
// key, which every agent with the recovery key could read. The next console
// backup deletes that repository and makes a new one; later backups keep
// using the new one.
func TestConsoleBackupLeaves069Repository(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("company")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/company?tls=false", S3AccessKey: "k", S3SecretKey: "s", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	tgt, _ := e.store.GetTarget(ctx, targetID)
	const key = "console-backup-key-for-the-test-0123456789"
	if err := e.store.SetSetting(ctx, "console_backup_key", key); err != nil {
		t.Fatal(err)
	}
	repoURL := "s3://" + s3.Host + "/company/backupzit-console?tls=false"
	be, _ := backend.Open(ctx, repoURL, backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	old, err := repo.Init(ctx, be, repo.Password(tgt.RecoveryKey))
	if err != nil {
		t.Fatal(err)
	}
	oldID := old.Config().ID
	old.Close()
	if err := repo.ReplaceKey(ctx, be, tgt.RecoveryKey, key); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	mustWriteFile(t, filepath.Join(data, server.SecretKeyFile), "secret key bytes", 0o600)
	mustWriteFile(t, filepath.Join(data, "cert.pem"), "pinned certificate", 0o644)
	mustWriteFile(t, filepath.Join(data, "key.pem"), "certificate key", 0o600)
	e.srv.StartConsoleBackup(ctx, data)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/console", url.Values{"enabled": {"on"}, "target_id": {fmt.Sprint(targetID)}, "hour": {"3"}, "keep": {"5"}})
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		if _, loc, _ := admin.do("POST", "/settings/console/run", url.Values{}); !strings.Contains(loc, "msg=") {
			t.Fatalf("backup %d: %s", i+1, loc)
		}
		be2, _ := backend.Open(ctx, repoURL, backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
		r, err := repo.Open(ctx, be2, repo.Password(key))
		if err != nil {
			t.Fatal(err)
		}
		ids[r.Config().ID] = true
		if sns, _ := r.ListSnapshots(ctx); len(sns) != i+1 {
			t.Errorf("after backup %d: %d console backups", i+1, len(sns))
		}
		r.Close()
	}
	if ids[oldID] || len(ids) != 1 {
		t.Errorf("repository IDs %v, old %s: want one new repository kept", ids, oldID)
	}
}
