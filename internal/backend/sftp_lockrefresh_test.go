package backend_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/testutil"
)

// A lock is refreshed by writing it again. On a server without posix-rename
// the old file was removed before the new one was renamed into place, so for
// a moment the repository showed no lock and another host's prune could start
// under a running backup. The lock file must exist, with complete content, at
// every moment of a refresh.
func TestSFTPLockRefreshNeverLeavesAGap(t *testing.T) {
	srv, err := testutil.StartSFTPServer("backup", "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.SetLegacyRename(true)
	open := func() backend.Backend {
		be, err := backend.Open(context.Background(), srv.URL("repo"), backend.Options{SFTPPassword: "pw", SFTPHostKey: srv.Fingerprint})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = be.Close() })
		return be
	}
	writer, reader := open(), open() // two hosts
	ctx := context.Background()
	type lockInfo struct {
		Time time.Time `json:"time"`
		Host string    `json:"hostname"`
	}
	put := func(i int) error {
		b, _ := json.Marshal(lockInfo{Time: time.Now().UTC().Add(time.Duration(i) * time.Nanosecond), Host: "host"})
		return writer.Save(ctx, "locks/abcd", b)
	}
	if err := put(0); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	var gaps, reads atomic.Int64
	var (
		errMu    sync.Mutex
		firstErr error
	)
	note := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			b, err := reader.Load(ctx, "locks/abcd")
			reads.Add(1)
			var li lockInfo
			switch {
			case errors.Is(err, backend.ErrNotFound):
				gaps.Add(1)
			case err != nil:
				note(err)
			case json.Unmarshal(b, &li) != nil:
				gaps.Add(1) // half a lock is no lock
				note(fmt.Errorf("incomplete lock content %q", b))
			}
		}
	}()
	for i := 1; i <= 60; i++ {
		if err := put(i); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("refresh %d: %v", i, err)
		}
	}
	stop.Store(true)
	wg.Wait()
	errMu.Lock()
	e := firstErr
	errMu.Unlock()
	if e != nil || gaps.Load() > 0 {
		t.Errorf("the lock was missing or incomplete in %d of %d reads during refreshes (first problem: %v)", gaps.Load(), reads.Load(), e)
	}
	// And it still holds the newest content.
	b, err := reader.Load(ctx, "locks/abcd")
	if err != nil {
		t.Fatal(err)
	}
	var li lockInfo
	if err := json.Unmarshal(b, &li); err != nil {
		t.Fatalf("final content: %v", err)
	}
}
