package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

func openVersionedS3(t *testing.T) (*S3, func() *S3) {
	t.Helper()
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	ctx := context.Background()
	open := func() *S3 {
		be, err := Open(ctx, "s3://"+srv.Host+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		return be.(*S3)
	}
	s := open()
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	return open(), open
}

// #130: a delete marker an earlier delete (or the provider) left on top hides
// the old versions. Remove asked for the object first, found it "missing"
// and never removed the versions below, which kept their space.
func TestS3RemoveCleansVersionsHiddenByDeleteMarker(t *testing.T) {
	ctx := context.Background()
	s, _ := openVersionedS3(t)
	key := s.key("data/cc/hidden")
	for _, v := range []string{"v1", "v2"} {
		if err := s.Save(ctx, "data/cc/hidden", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if n := versionsOf(t, s, key); n < 2 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	// A plain delete only adds a marker.
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Size(ctx, "data/cc/hidden"); err == nil {
		t.Skip("the test S3 server does not hide the object behind a delete marker")
	}
	if err := s.Remove(ctx, "data/cc/hidden"); err != nil {
		t.Fatalf("Remove of an object with hidden versions: %v", err)
	}
	if n := versionsOf(t, s, key); n != 0 {
		t.Errorf("%d hidden versions or markers left", n)
	}
	// Nothing left at all is still reported as missing.
	if err := s.Remove(ctx, "data/cc/hidden"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Remove: %v, want ErrNotFound", err)
	}
}

// #130: an answer error of GetBucketVersioning (a key without the right to
// read bucket settings, a hiccup) counted as "not versioned" for the whole
// life of the backend; the next prune then only added delete markers.
func TestS3VersioningProbeErrorIsNotCached(t *testing.T) {
	s, _ := openVersionedS3(t)
	calls := 0
	s.probeVersioning = func(ctx context.Context) (bool, error) {
		calls++
		if calls == 1 {
			return false, errors.New("access denied")
		}
		return true, nil
	}
	if s.keepsVersions(context.Background()) {
		t.Fatal("a failed probe must not say versioned")
	}
	if !s.keepsVersions(context.Background()) {
		t.Error("the failed answer was cached: the next call did not ask again")
	}
	if !s.keepsVersions(context.Background()) || calls != 2 {
		t.Errorf("a good answer must be cached: %d calls", calls)
	}
}
