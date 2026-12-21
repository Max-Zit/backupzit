package backend_test

import (
	"context"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/testutil"
)

// The upload count of an S3 target (#88) sets how many packs go up and how
// many blocks a restore reads at once (at least 3); 0 keeps 4, more than 16 is capped.
func TestS3UploadCount(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	for _, c := range []struct{ set, want int }{{0, 4}, {2, 2}, {8, 8}, {16, 16}, {40, 16}} {
		be, err := backend.Open(ctx, "s3://"+srv.Host+"/bkt/p?tls=false", backend.Options{S3AccessKey: "k", S3SecretKey: "s", Uploads: c.set})
		if err != nil {
			t.Fatal(err)
		}
		if got := backend.UploadConcurrency(be); got != c.want {
			t.Errorf("uploads %d: %d packs at once, want %d", c.set, got, c.want)
		}
		if got := backend.ReadConcurrency(be); got != max(c.want, 3) {
			t.Errorf("uploads %d: %d reads at once, want %d", c.set, got, max(c.want, 3))
		}
		// Agents wrap the storage with Throttle (S3 as a retainer): the
		// count stays the object store's.
		if got := backend.ReadConcurrency(backend.Throttle(be)); got != max(c.want, 3) {
			t.Errorf("uploads %d, throttled: %d reads at once, want %d", c.set, got, max(c.want, 3))
		}
		_ = be.Close()
	}
}
