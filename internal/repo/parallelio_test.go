package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// slowBackend answers Remove and the loading of index files after a pause and
// records how many run at once: a storage a round trip away.
type slowBackend struct {
	*memBackend
	pause   time.Duration
	failOn  string // Remove of a name containing this fails
	running atomic.Int32
	peakRem atomic.Int32
	peakIdx atomic.Int32
	idxRun  atomic.Int32
	removed atomic.Int32
}

var errRemoveFailed = errors.New("delete refused")

func (s *slowBackend) Remove(ctx context.Context, name string) error {
	n := s.running.Add(1)
	defer s.running.Add(-1)
	for {
		p := s.peakRem.Load()
		if n <= p || s.peakRem.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(s.pause)
	if s.failOn != "" && strings.Contains(name, s.failOn) {
		return errRemoveFailed
	}
	s.removed.Add(1)
	return s.memBackend.Remove(ctx, name)
}

func (s *slowBackend) Load(ctx context.Context, name string) ([]byte, error) {
	if strings.HasPrefix(name, "index/") {
		n := s.idxRun.Add(1)
		defer s.idxRun.Add(-1)
		for {
			p := s.peakIdx.Load()
			if n <= p || s.peakIdx.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(s.pause)
	}
	return s.memBackend.Load(ctx, name)
}

func fillObjects(m *memBackend, prefix string, n int) []string {
	var names []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("%s/%02x/obj%03d", prefix, i%7, i)
		_ = m.Save(context.Background(), name, []byte("x"))
		names = append(names, name)
	}
	return names
}

// Prune deletes objects several at a time: on a distant storage one request
// after another took longer than the rest of the prune.
func TestRemoveObjectsInParallel(t *testing.T) {
	mem := newMemBackend()
	sb := &slowBackend{memBackend: mem, pause: 10 * time.Millisecond}
	r := newTestRepo(t, sb, 64<<10)
	names := fillObjects(mem, "data", 60)

	start := time.Now()
	if err := r.removeObjects(context.Background(), names, func(n string, err error) error { return err }); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	if got := len(mem.objects("data/")); got != 0 {
		t.Errorf("%d objects left", got)
	}
	if sb.peakRem.Load() < 2 {
		t.Errorf("deleted one at a time (peak %d at once)", sb.peakRem.Load())
	}
	// 60 deletes of 10 ms one after another are 600 ms.
	if took > 450*time.Millisecond {
		t.Errorf("took %v for 60 deletes of 10 ms: not in parallel", took)
	}
}

func TestRemoveObjectsStopsOnError(t *testing.T) {
	mem := newMemBackend()
	sb := &slowBackend{memBackend: mem, pause: 2 * time.Millisecond, failOn: "obj010"}
	r := newTestRepo(t, sb, 64<<10)
	names := fillObjects(mem, "data", 400)
	err := r.removeObjects(context.Background(), names, func(n string, err error) error {
		return fmt.Errorf("remove %s: %w", n, err)
	})
	if !errors.Is(err, errRemoveFailed) || !strings.Contains(err.Error(), "obj010") {
		t.Fatalf("error %v", err)
	}
	if sb.removed.Load() >= 399 {
		t.Errorf("went on after the failure: %d of 400 deleted", sb.removed.Load())
	}
}

// A missing object is not an error, as before.
func TestRemoveObjectsMissingIsFine(t *testing.T) {
	mem := newMemBackend()
	r := newTestRepo(t, mem, 64<<10)
	names := fillObjects(mem, "data", 5)
	_ = mem.Remove(context.Background(), names[2])
	if err := r.removeObjects(context.Background(), names, func(n string, err error) error { return err }); err != nil {
		t.Fatal(err)
	}
	if err := r.removeObjects(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
}

// Storage that takes uploads one after another but answers reads at once
// (SFTP, SMB, local disks) gets its index files read several at a time.
func TestLoadIndexReadsSeveralAtOnce(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	sb := &slowBackend{memBackend: mem, pause: 20 * time.Millisecond}
	r := newTestRepo(t, sb, 64<<10)
	for i := 0; i < 8; i++ { // one index file per flush
		if _, _, err := r.SaveBlob(ctx, DataBlob, randBlob(int64(i)+900, 4<<10)); err != nil {
			t.Fatal(err)
		}
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if backend.Concurrency(sb) != 1 || backend.ReadConcurrency(sb) < 2 {
		t.Fatalf("the test needs storage with one upload and several reads at once")
	}
	sb.peakIdx.Store(0)
	r2, err := Open(ctx, sb)
	if err != nil {
		t.Fatal(err)
	}
	if peak := sb.peakIdx.Load(); peak < 2 {
		t.Errorf("index files read one at a time (peak %d)", peak)
	}
	// Every blob is found as before.
	if _, ok := r2.Index().Lookup(BlobHandle{Type: DataBlob, ID: Hash(randBlob(903, 4<<10))}); !ok {
		t.Error("a blob of a later index file is missing")
	}
}
