package recovery

import (
	"fmt"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// A restore warns about the partitions it writes that the disk could not
// read completely when they were backed up (#141); others get none.
func TestUnreadableWarnings(t *testing.T) {
	img := &repo.DiskImage{Partitions: []repo.PartitionImage{
		{Number: 1, Included: true},
		{Number: 2, Included: true, UnreadableBytes: 4096, UnreadableCount: 1},
		{Number: 3, Included: true, UnreadableBytes: 100, UnreadableCount: 1},
		{Number: 4, Included: false, UnreadableBytes: 4096}, // layout only: not written
	}}
	for _, tc := range []struct {
		only []int
		want []string
	}{
		{nil, []string{fmt.Sprintf(WarnUnreadable, 2, 4), fmt.Sprintf(WarnUnreadable, 3, 1)}},
		{[]int{1}, nil},
		{[]int{3}, []string{fmt.Sprintf(WarnUnreadable, 3, 1)}},
	} {
		if got := UnreadableWarnings(img, tc.only); !slices.Equal(got, tc.want) {
			t.Errorf("only %v: %q, want %q", tc.only, got, tc.want)
		}
	}
	j := Job{Snapshot: &repo.Snapshot{Images: []repo.DiskImage{*img}}, Into: &PartitionTarget{Partition: 2}}
	if got := j.Unreadable(); len(got) != 1 || got[0].Number != 2 {
		t.Fatalf("job into partition 2: %v", got)
	}
	if got := (Job{}).Unreadable(); got != nil {
		t.Fatalf("job without snapshot: %v", got)
	}
}
