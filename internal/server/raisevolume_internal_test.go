package server

import (
	"testing"

	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// What an agent before 0.83 gets to compare with after an accepted amount: no
// false alarm for data that never compressed (films, archives) because small
// backups did, and still the alarm for data that stops compressing.
func TestRaiseVolumeCompression(t *testing.T) {
	const mib, gib = uint64(1) << 20, uint64(1) << 30
	hist := func(big int) []repo.SnapshotStats {
		var out []repo.SnapshotStats
		for i := range 10 {
			st := repo.SnapshotStats{Files: 1000, BytesAdded: mib / 5, BytesStored: mib / 20}
			if i < big {
				st = repo.SnapshotStats{Files: 1000, BytesAdded: 50 * gib, BytesStored: 20 * gib}
			}
			out = append(out, st)
		}
		return out
	}
	film := repo.SnapshotStats{Files: 1000, BytesAdded: 100 * gib, BytesStored: 100 * gib}
	if r := anomaly.DetectWith(api.KindBackup, film, raiseVolume(hist(0), 100*gib), anomaly.Options{}); len(r) != 0 {
		t.Errorf("flagged: %v", r)
	}
	if r := anomaly.DetectWith(api.KindBackup, film, raiseVolume(hist(4), 100*gib), anomaly.Options{}); len(r) != 1 {
		t.Errorf("data that no longer compresses: %v", r)
	}
}
