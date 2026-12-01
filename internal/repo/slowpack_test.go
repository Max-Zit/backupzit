package repo

import (
	"context"
	"crypto/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

// slowPackBackend is an object store (4 uploads at once) whose n-th pack
// upload takes delay, like an S3 PUT that is retried after a 503 (#88: B2).
type slowPackBackend struct {
	*memBackend
	mu    sync.Mutex
	packs int
	slow  int
	delay time.Duration
}

func (s *slowPackBackend) Concurrency() int { return 4 }

func (s *slowPackBackend) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "data/") {
		s.mu.Lock()
		s.packs++
		n := s.packs
		s.mu.Unlock()
		if n == s.slow {
			time.Sleep(s.delay)
		}
	}
	return s.memBackend.Save(ctx, name, data)
}

// F11 (#88): one slow pack upload does not stop the backup. The other
// upload slots keep going, and the packs that finished meanwhile are
// indexed without waiting for the slow one (before, everything stopped
// once 16 packs waited behind it: the "stall after every large file").
func TestSlowPackUploadDoesNotStall(t *testing.T) {
	const delay = 3 * time.Second
	be := &slowPackBackend{memBackend: newMemBackend(), slow: 3, delay: delay}
	r := newTestRepo(t, be, 64<<10)
	ctx := context.Background()
	blob := make([]byte, 16<<10)
	start := time.Now()
	for range 60 * 4 { // 60 packs
		rand.Read(blob)
		if _, _, err := r.SaveBlob(ctx, DataBlob, blob); err != nil {
			t.Fatal(err)
		}
	}
	saving := time.Since(start)
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if saving > delay/2 {
		t.Errorf("saving 60 packs took %v behind one upload of %v: the backup stalled", saving.Round(time.Millisecond), delay)
	}
	// Everything is indexed and readable afterwards.
	if n := len(r.Index().Packs()); n < 60 {
		t.Errorf("%d packs indexed, want 60", n)
	}
}

// slowIndexBackend delays (or fails) index file writes.
type slowIndexBackend struct {
	*memBackend
	mu      sync.Mutex
	delay   time.Duration
	fail    bool
	indexes int
}

func (s *slowIndexBackend) Concurrency() int { return 4 }

func (s *slowIndexBackend) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "index/") {
		s.mu.Lock()
		s.indexes++
		s.mu.Unlock()
		time.Sleep(s.delay)
		if s.fail {
			return errUpload
		}
	}
	return s.memBackend.Save(ctx, name, data)
}

// F11: writing an index file (every 32 packs) does not hold the backup:
// the upload runs without the repository's lock.
func TestSlowIndexWriteDoesNotStall(t *testing.T) {
	const delay = 3 * time.Second
	be := &slowIndexBackend{memBackend: newMemBackend(), delay: delay}
	r := newTestRepo(t, be, 64<<10)
	ctx := context.Background()
	blob := make([]byte, 16<<10)
	start := time.Now()
	for range 100 * 4 { // 100 packs: index writes after 32, 64, 96
		rand.Read(blob)
		if _, _, err := r.SaveBlob(ctx, DataBlob, blob); err != nil {
			t.Fatal(err)
		}
	}
	if saving := time.Since(start); saving > delay/2 {
		t.Errorf("saving took %v behind an index write of %v", saving.Round(time.Millisecond), delay)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// Flush waited for the background writes: all packs are in index files.
	r2, err := Open(ctx, be.memBackend)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(r2.Index().Packs()); n < 100 {
		t.Errorf("%d packs in the index files, want 100", n)
	}
}

// F11: after a failed index write no later index file is written (it could
// name packs whose earlier packs are in no index file), and Flush fails.
func TestFailedIndexWriteStopsLaterOnes(t *testing.T) {
	be := &slowIndexBackend{memBackend: newMemBackend(), fail: true}
	r := newTestRepo(t, be, 64<<10)
	ctx := context.Background()
	blob := make([]byte, 16<<10)
	var err error
	for range 100 * 4 {
		rand.Read(blob)
		if _, _, err = r.SaveBlob(ctx, DataBlob, blob); err != nil {
			break
		}
	}
	if ferr := r.Flush(ctx); ferr == nil && err == nil {
		t.Fatal("no error after a failed index write")
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	if be.indexes != 1 {
		t.Errorf("%d index writes, want 1 (none after the failed one)", be.indexes)
	}
}
