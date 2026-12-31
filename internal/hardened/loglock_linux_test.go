package hardened

import (
	"testing"
	"time"
)

// Undelete in another process waits for a sweep that is under way.
func TestUndeleteWaitsForSweep(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenStore(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenStore(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	unlock := a.lockLog()
	done := make(chan struct{})
	go func() { _, _ = b.Undelete(time.Unix(0, 0)); close(done) }()
	select {
	case <-done:
		t.Fatal("undelete did not wait")
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("undelete still waits")
	}
}
