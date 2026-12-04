package backend

import (
	"context"
	"testing"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

// versionsOf lists every version and delete marker of key in the bucket.
func versionsOf(t *testing.T, s *S3, key string) int {
	t.Helper()
	n := 0
	for obj := range s.client.ListObjects(context.Background(), s.bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true}) {
		if obj.Err != nil {
			t.Fatal(obj.Err)
		}
		if obj.Key == key {
			n++
		}
	}
	return n
}

// #126: on a versioned bucket (Backblaze B2 always versions) a delete only
// added a delete marker, so pruned data kept its space. Without Object
// Lock every version is removed now; on an unversioned bucket nothing
// changes.
func TestS3RemoveOnVersionedBucket(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	open := func() *S3 {
		be, err := Open(ctx, "s3://"+srv.Host+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		return be.(*S3)
	}

	// Unversioned: a plain delete, nothing left.
	s := open()
	if err := s.Save(ctx, "data/aa/one", []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatal(err)
	}
	if s.versioned || versionsOf(t, s, s.key("data/aa/one")) != 0 {
		t.Fatalf("unversioned bucket: versioned=%v, %d versions left", s.versioned, versionsOf(t, s, s.key("data/aa/one")))
	}

	// Versioned: two versions of the same key, and a key that shares its
	// prefix and must stay.
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	s = open()
	for _, v := range []string{"v1", "v2"} {
		if err := s.Save(ctx, "data/bb/two", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save(ctx, "data/bb/two-keep", []byte("other")); err != nil {
		t.Fatal(err)
	}
	if n := versionsOf(t, s, s.key("data/bb/two")); n < 2 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	if err := s.Remove(ctx, "data/bb/two"); err != nil {
		t.Fatal(err)
	}
	if !s.versioned {
		t.Error("versioning not noticed")
	}
	if n := versionsOf(t, s, s.key("data/bb/two")); n != 0 {
		t.Errorf("%d versions or delete markers left after the delete", n)
	}
	if _, err := s.Load(ctx, "data/bb/two-keep"); err != nil {
		t.Errorf("a key with the same prefix was removed: %v", err)
	}
	if err := s.Remove(ctx, "data/bb/two"); err == nil {
		t.Error("removing a missing object did not report it")
	}
}
