package repo

import (
	"context"
	"slices"
	"testing"
	"time"
)

// Two copy jobs of one source to one storage: each has its own copies, so the
// retention of one never takes those of the other.
func TestCopyJobsHaveTheirOwnCopies(t *testing.T) {
	ctx := context.Background()
	src, err := Init(ctx, newMemBackend(), Password("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := Init(ctx, newMemBackend(), Password("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	tree, err := src.SaveTree(ctx, &Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var sns []*Snapshot
	for i := range 2 {
		sn := &Snapshot{Time: time.Now().AddDate(0, 0, i-3), Tree: tree, Tags: []string{"job:1"}}
		if _, err := src.SaveSnapshot(ctx, sn); err != nil {
			t.Fatal(err)
		}
		sns = append(sns, sn)
	}
	run := func(tag string, foreign func(*Snapshot) bool) *CopyStats {
		t.Helper()
		st, _, err := Copy(ctx, src, dst, sns, []string{tag}, &CopyOptions{JobTag: tag, Foreign: foreign})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := run("job:8", nil); st.Snapshots != 2 || st.OtherCopies != 0 {
		t.Fatalf("first job: %+v", st)
	}
	if st := run("job:9", nil); st.Snapshots != 2 || st.OtherCopies != 2 || st.Blobs != 0 || !st.First {
		t.Errorf("second job: %+v", st)
	}
	if st := run("job:9", nil); st.Snapshots != 0 || st.Skipped != 2 {
		t.Errorf("second job again: %+v", st)
	}
	all, _ := dst.ListSnapshots(ctx)
	var eight []*Snapshot
	for _, sn := range all {
		if slices.Contains(sn.Tags, "job:8") {
			eight = append(eight, sn)
		}
	}
	for _, sn := range JobRetentionRemove(eight, RetentionPolicy{KeepLast: 1}) {
		if err := dst.RemoveSnapshot(ctx, sn.ID); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := dst.ListSnapshots(ctx); len(left) != 3 {
		t.Errorf("%d copies left, want 1 of the first job and 2 of the second", len(left))
	}
	// Copies of another console with the same job number are not the job's.
	if st := run("job:9", func(*Snapshot) bool { return true }); st.Snapshots != 2 {
		t.Errorf("beside another console's copies: %+v", st)
	}
}
