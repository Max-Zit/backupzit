package server_test

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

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
	server.AgeRepository(t, be)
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

// S13: Backup now while a console backup runs is refused (they would share
// the staging folder). S14: the result of a backup changes only the fields
// the backup owns, so settings an admin saved during the run stay.
func TestConsoleBackupOneAtATimeKeepsSettings(t *testing.T) {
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
	data := t.TempDir()
	mustWriteFile(t, filepath.Join(data, server.SecretKeyFile), "secret key bytes", 0o600)
	e.srv.StartConsoleBackup(ctx, data)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/console", url.Values{"enabled": {"on"}, "target_id": {fmt.Sprint(targetID)}, "hour": {"3"}, "keep": {"2"}})

	release := e.srv.HoldConsoleBackup()
	if _, loc, _ := admin.do("POST", "/settings/console/run", url.Values{}); !strings.Contains(loc, "err=") || !strings.Contains(loc, "running+already") {
		t.Errorf("second console backup at once: %s", loc)
	}
	release()
	if _, loc, _ := admin.do("POST", "/settings/console/run", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("backup: %s", loc)
	}
	var done server.ConsoleBackupSettings
	if err := e.store.GetSetting(ctx, "console_backup", &done); err != nil || done.LastSnapshot == "" || done.LastError != "" {
		t.Fatalf("after the backup: %+v %v", done, err)
	}

	// An admin changes the settings while a (stale) backup run finishes:
	// its result does not bring back the old hour, keep or target.
	admin.do("POST", "/settings/console", url.Values{"target_id": {fmt.Sprint(targetID)}, "hour": {"5"}, "keep": {"9"}, "reauth_password": {"admin-pass-123"}})
	stale := done // what the run read when it started
	// Later than the good run in any case (the clock may tick coarsely).
	stale.LastAt, stale.LastError = done.LastAt.Add(time.Second), "storage gone"
	if err := e.srv.SaveConsoleBackupResult(ctx, stale, false); err != nil {
		t.Fatal(err)
	}
	var got server.ConsoleBackupSettings
	_ = e.store.GetSetting(ctx, "console_backup", &got)
	if got.Enabled || got.Hour != 5 || got.Keep != 9 || got.TargetID != targetID {
		t.Errorf("the backup result undid the admin's change: %+v", got)
	}
	if got.LastError != "storage gone" || got.LastSnapshot != done.LastSnapshot || !got.LastAt.After(done.LastAt) {
		t.Errorf("result not stored, or a failed run replaced the last good snapshot: %+v", got)
	}
	ok := got
	ok.Hour, ok.LastAt, ok.LastError, ok.LastSnapshot = 1, time.Now().UTC(), "", "abc"
	if err := e.srv.SaveConsoleBackupResult(ctx, ok, true); err != nil {
		t.Fatal(err)
	}
	_ = e.store.GetSetting(ctx, "console_backup", &got)
	if got.LastError != "" || got.LastSnapshot != "abc" || got.Hour != 5 {
		t.Errorf("after a good run: %+v", got)
	}
}

// 0.72 review R2-5: a console backup key that cannot be read is never
// replaced by a new one (the backup stays encrypted with the stored key);
// a missing key is made once, and every caller gets the same one.
func TestConsoleBackupKeyNotReplaced(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	show := func() string {
		_, _, page := admin.do("POST", "/settings/console/key", url.Values{"reauth_password": {"admin-pass-123"}})
		if m := regexp.MustCompile(`<dd class="mono key">([^<]+)</dd>`).FindStringSubmatch(page); m != nil {
			return m[1]
		}
		return ""
	}
	first := show()
	if len(first) < 32 {
		t.Fatalf("no key made: %q", first)
	}
	if again := show(); again != first {
		t.Fatalf("second call: another key")
	}
	// A value that does not decrypt (e.g. a damaged setting).
	const bad = `"enc:v1:not-decryptable"`
	if _, err := e.pool.Exec(ctx, `UPDATE settings SET value=$1 WHERE key='console_backup_key'`, []byte(bad)); err != nil {
		t.Fatal(err)
	}
	if k := show(); k != "" {
		t.Error("a new key was shown over one that could not be read")
	}
	var v []byte
	if err := e.pool.QueryRow(ctx, `SELECT value FROM settings WHERE key='console_backup_key'`).Scan(&v); err != nil || string(v) != bad {
		t.Errorf("stored key replaced: %s %v", v, err)
	}
}
