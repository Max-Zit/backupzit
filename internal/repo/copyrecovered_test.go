package repo

import (
	"context"
	"slices"
	"testing"
	"time"
)

// The copy of a recovered restore point stays marked as one: otherwise it
// counted as a complete backup in the copy job's retention and took the
// slot of a complete copy (S5).
func TestCopyKeepsRecoveredMark(t *testing.T) {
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
	when := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)
	full := &Snapshot{Time: when, Tree: tree, Tags: []string{"job:1"}}
	part := &Snapshot{Time: when.AddDate(0, 0, 1), Tree: tree, Tags: append([]string{"job:1"}, RecoveredTags...), RecoveredTrees: []ID{tree}}
	for _, sn := range []*Snapshot{full, part} {
		if _, err := src.SaveSnapshot(ctx, sn); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := Copy(ctx, src, dst, []*Snapshot{full, part}, []string{"job:9"}, nil); err != nil {
		t.Fatal(err)
	}
	copies, err := dst.ListSnapshots(ctx)
	if err != nil || len(copies) != 2 {
		t.Fatalf("%d copies, %v", len(copies), err)
	}
	if copies[0].Recovered() || !slices.Contains(copies[1].Tags, RecoveredTags[0]) || !slices.Contains(copies[1].Tags, RecoveredTags[1]) {
		t.Errorf("tags of the copies: %v and %v", copies[0].Tags, copies[1].Tags)
	}
	if rm := JobRetentionRemove(copies, RetentionPolicy{KeepLast: 1}); len(rm) != 0 {
		t.Errorf("retention removes %d copies, the complete one among them", len(rm))
	}
	// A copy made before 0.80 has no tag but still names its folders.
	copies[1].Tags = []string{"job:9"}
	if rm := JobRetentionRemove(copies, RetentionPolicy{KeepLast: 1}); len(rm) != 0 {
		t.Errorf("an untagged copy of a recovered point pushes %d copies out", len(rm))
	}
}
