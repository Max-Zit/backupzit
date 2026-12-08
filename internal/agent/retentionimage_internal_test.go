package agent

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Image backups of a disk with bad sectors do not push the newest complete
// image out (#141): keep 2 most recent with three damaged backups after a
// clean one keeps the clean one too; once a newer clean image exists, the
// policy applies as usual.
func TestRetentionKeepsTheNewestCleanImage(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 22, 0, 0, 0, time.UTC) }
	img := func(d int, unreadable uint64) *repo.Snapshot {
		sn := &repo.Snapshot{Time: day(d), Tags: []string{"image", "job:1"},
			Images: []repo.DiskImage{{Partitions: []repo.PartitionImage{{Number: 1, Included: true}, {Number: 2, Included: true, UnreadableBytes: unreadable}}}}}
		sn.ID[0] = byte(d)
		return sn
	}
	policy := repo.RetentionPolicy{KeepLast: 2}

	old, clean, bad1, bad2, bad3 := img(1, 0), img(2, 0), img(3, 4096), img(4, 4096), img(5, 1<<20)
	mine := []*repo.Snapshot{old, clean, bad1, bad2, bad3}
	remove := retentionRemove(mine, policy)
	out, kept := keepNewestCleanImage(mine, remove)
	if kept != clean {
		t.Fatalf("kept %v, want the clean image of day 2", kept)
	}
	if len(out) != 2 || out[0] == clean || out[1] == clean {
		t.Fatalf("removes %d backups: %v", len(out), out)
	}
	if len(remove) != 3 {
		t.Fatalf("the policy's own list was changed: %d", len(remove))
	}

	// A newer clean image: the old clean one goes as the policy says.
	good := img(6, 0)
	mine = append(mine, good)
	remove = retentionRemove(mine, policy)
	if out, kept := keepNewestCleanImage(mine, remove); kept != nil || len(out) != len(remove) {
		t.Fatalf("with a newer clean image: kept %v, %d of %d removed", kept, len(out), len(remove))
	}

	// No damaged backup at all, or only damaged ones: nothing changes.
	for _, mine := range [][]*repo.Snapshot{{img(1, 0), img(2, 0), img(3, 0)}, {img(1, 1), img(2, 1), img(3, 1)}} {
		remove := retentionRemove(mine, policy)
		if out, kept := keepNewestCleanImage(mine, remove); kept != nil || len(out) != 1 {
			t.Fatalf("kept %v, %d removed", kept, len(out))
		}
	}

	// File backups have no images and never count as clean images.
	files := []*repo.Snapshot{{Time: day(1)}, {Time: day(2)}, {Time: day(3)}}
	if out, kept := keepNewestCleanImage(files, files[:1]); kept != nil || len(out) != 1 {
		t.Fatalf("file backups: kept %v", kept)
	}
}
