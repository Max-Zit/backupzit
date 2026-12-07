package repo

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// slowSnapshots delays each read of a snapshot file, like a storage with
// some latency, and counts them.
type slowSnapshots struct {
	*memBackend
	delay time.Duration
	loads atomic.Int64
	fail  string
}

func (s *slowSnapshots) Load(ctx context.Context, name string) ([]byte, error) {
	if strings.HasPrefix(name, "snapshots/") {
		s.loads.Add(1)
		time.Sleep(s.delay)
		if s.fail != "" && strings.Contains(name, s.fail) {
			return nil, errors.New("storage unavailable")
		}
	}
	return s.memBackend.Load(ctx, name)
}

func saveSnapshots(t *testing.T, r *Repository, n int) {
	t.Helper()
	for i := range n {
		// 0.71 refuses a snapshot file without a tree, so each gets one.
		sn := &Snapshot{Time: time.Unix(int64(1000+i), 0).UTC(), Tree: ID{1}, Hostname: "h", Paths: []string{"/x"}}
		if _, err := r.SaveSnapshot(context.Background(), sn); err != nil {
			t.Fatal(err)
		}
	}
}

// The snapshot list is read in parallel and each file only once per
// repository; the result is the same, sorted by time.
func TestListSnapshotsParallelAndCached(t *testing.T) {
	be := &slowSnapshots{memBackend: newMemBackend(), delay: 25 * time.Millisecond}
	r := newTestRepo(t, be, 1<<20)
	const n = 40
	saveSnapshots(t, r, n)
	be.loads.Store(0)
	start := time.Now()
	sns, err := r.ListSnapshots(context.Background())
	took := time.Since(start)
	if err != nil || len(sns) != n {
		t.Fatalf("%d snapshots, %v", len(sns), err)
	}
	for i := 1; i < n; i++ {
		if sns[i].Time.Before(sns[i-1].Time) {
			t.Fatal("not sorted by time")
		}
	}
	t.Logf("listing %d snapshots with 25 ms latency each took %v (one after another: %v)", n, took, n*25*time.Millisecond)
	// One after another this takes n*25 ms = 1 s.
	if took > 500*time.Millisecond {
		t.Errorf("listing %d snapshots took %v: not read in parallel", n, took)
	}
	if got := be.loads.Load(); got != n {
		t.Errorf("%d reads for %d snapshots", got, n)
	}
	// Again: from the cache, and callers get their own copies.
	sns[0].Hostname = "changed"
	again, err := r.ListSnapshots(context.Background())
	if err != nil || len(again) != n || again[0].Hostname != "h" {
		t.Fatalf("second listing: %d %v", len(again), err)
	}
	if got := be.loads.Load(); got != n {
		t.Errorf("second listing read the storage again: %d reads", got)
	}
}

func TestListSnapshotsError(t *testing.T) {
	be := &slowSnapshots{memBackend: newMemBackend()}
	r := newTestRepo(t, be, 1<<20)
	saveSnapshots(t, r, 12)
	names, _ := be.List(context.Background(), "snapshots")
	be.fail = names[7][strings.LastIndex(names[7], "/")+1:][:12]
	if _, err := r.ListSnapshots(context.Background()); err == nil || !strings.Contains(err.Error(), "storage unavailable") {
		t.Fatalf("error not reported: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	be.fail = ""
	if _, err := r.ListSnapshots(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled listing: %v", err)
	}
	_ = backend.ErrNotFound
}
