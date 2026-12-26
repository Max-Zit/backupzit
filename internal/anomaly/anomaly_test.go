package anomaly

import (
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// The numbers of #204: a job of 535 MiB a day that now adds 131 to 141 GiB.
func TestAcceptedVolume(t *testing.T) {
	const mib, gib = 1 << 20, 1 << 30
	st := func(added uint64, share float64) repo.SnapshotStats {
		return repo.SnapshotStats{Files: 20000, FilesNew: 40, BytesAdded: added, BytesStored: uint64(float64(added) * share)}
	}
	var hist []repo.SnapshotStats
	for range 10 {
		hist = append(hist, st(535*mib, 0.6))
	}
	const usual = 131 * gib
	if len(Detect(api.KindBackup, st(141*gib, 0.6), hist)) != 1 {
		t.Fatal("not flagged without the acceptance")
	}
	for _, c := range []struct {
		name string
		cur  repo.SnapshotStats
		want int
	}{
		{"as accepted", st(141*gib, 0.6), 0},
		{"far more", st(300*gib, 0.6), 1},
		{"encrypted", st(141*gib, 1), 1},
		{"encrypted files", repo.SnapshotStats{Files: 20000, FilesChanged: 18000, BytesAdded: 141 * gib, BytesStored: 141 * gib}, 2},
		{"deleted", repo.SnapshotStats{Files: 200, BytesAdded: 141 * gib, BytesStored: 80 * gib}, 1},
	} {
		if got := DetectWith(api.KindBackup, c.cur, hist, Options{UsualBytes: usual}); len(got) != c.want {
			t.Errorf("%s: %q, want %d reasons", c.name, got, c.want)
		}
	}
}
