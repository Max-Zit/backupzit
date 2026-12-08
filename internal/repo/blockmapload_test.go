package repo

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A block map of more map blobs than one read-ahead window loads in order,
// with one reader and with several; a map blob that cannot be read ends the
// load with its error instead of leaving it waiting (one reader failing
// while the next map was handed to it hung the parallel load of #147).
func TestLoadBlockMapWindows(t *testing.T) {
	ctx := context.Background()
	for _, readers := range []int{1, 8} {
		be := newMemBackend()
		r := newTestRepo(t, be, 1<<20)
		r.maxReads = readers
		// mapWindow+5 map blobs with a few entries each.
		var ids []ID
		var maps []ID
		for m := range mapWindow + 5 {
			part := []ID{{byte(m), 1}, {byte(m), 2}, {byte(m >> 8), byte(m), 3}}
			got, err := r.SaveBlockMap(ctx, part)
			if err != nil || len(got) != 1 {
				t.Fatalf("map %d: %v", m, err)
			}
			ids = append(ids, part...)
			maps = append(maps, got[0])
		}
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		p := &PartitionImage{Blocks: uint64(len(ids)), Maps: maps}
		got, err := r.LoadBlockMap(ctx, p)
		if err != nil || len(got) != len(ids) {
			t.Fatalf("readers=%d: %d entries, %v", readers, len(got), err)
		}
		for i := range ids {
			if got[i] != ids[i] {
				t.Fatalf("readers=%d: entry %d differs", readers, i)
			}
		}

		// The second map blob is gone: the load fails at once and names it.
		bad := *p
		bad.Maps = append([]ID(nil), maps...)
		bad.Maps[1] = ID{0xee}
		done := make(chan error, 1)
		go func() {
			_, err := r.LoadBlockMap(ctx, &bad)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "block map "+ID{0xee}.Short()) {
				t.Fatalf("readers=%d: got %v", readers, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("readers=%d: the load of a damaged block map does not end", readers)
		}
	}
}
