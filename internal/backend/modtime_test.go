package backend_test

import (
	"context"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/testutil"
)

func TestModTime(t *testing.T) {
	ctx := context.Background()
	local, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := testutil.StartSFTPServer("backup", "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	sftp, err := backend.Open(ctx, srv.URL("repo"), backend.Options{SFTPPassword: "pw", SFTPHostKey: srv.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	defer sftp.Close()
	s3srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer s3srv.Close()
	s3, err := backend.Open(ctx, "s3://"+s3srv.Host+"/bkt/p?tls=false", backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	for name, be := range map[string]backend.Backend{"local": local, "sftp": sftp} {
		if err := be.Save(ctx, "locks/x", []byte("{}")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		mt, ok := backend.ModTime(ctx, be, "locks/x")
		if !ok || time.Since(mt) > time.Minute || time.Until(mt) > time.Minute {
			t.Errorf("%s: ModTime %v, %v", name, mt, ok)
		}
		if _, ok := backend.ModTime(ctx, be, "locks/missing"); ok {
			t.Errorf("%s: a missing object has a time", name)
		}
	}
	// Object stores enforce the clock themselves and give no time.
	if err := s3.Save(ctx, "locks/x", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if _, ok := backend.ModTime(ctx, s3, "locks/x"); ok {
		t.Error("s3 should not claim a ModTime")
	}
}
