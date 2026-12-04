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
