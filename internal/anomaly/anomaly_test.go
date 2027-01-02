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

// #231: moved files do not count, a number of files can be accepted as usual,
// and neither hides what encryption looks like.
func TestMovedAndAcceptedFiles(t *testing.T) {
	var hist []repo.SnapshotStats
	for range 5 {
		hist = append(hist, repo.SnapshotStats{Files: 180, FilesNew: 6})
	}
	one := func(cur repo.SnapshotStats, usual ...repo.FileCounts) int {
		return len(DetectWith(api.KindBackup, cur, hist, Options{UsualFiles: usual}))
	}
	// The numbers of his OneDrive backup: 166 files added.
	added := repo.SnapshotStats{Files: 346, FilesNew: 166}
	usual := CountsOf(added, 180)
	if usual != (repo.FileCounts{New: 166}) {
		t.Fatalf("counts %+v", usual)
	}
	for _, c := range []struct {
		name  string
		cur   repo.SnapshotStats
		usual []repo.FileCounts
		want  int
	}{
		{"added", added, nil, 1},
		{"moved", repo.SnapshotStats{Files: 180, FilesNew: 156, FilesMoved: 150}, nil, 0},
		{"added, accepted", added, []repo.FileCounts{usual}, 0},
		{"twice as many, accepted", repo.SnapshotStats{Files: 500, FilesNew: 332}, []repo.FileCounts{usual}, 0},
		{"more than twice", repo.SnapshotStats{Files: 513, FilesNew: 333}, []repo.FileCounts{usual}, 1},
		{"changed in place", repo.SnapshotStats{Files: 180, FilesChanged: 150}, []repo.FileCounts{usual}, 1},
		{"encrypted under new names", repo.SnapshotStats{Files: 180, FilesNew: 150}, []repo.FileCounts{usual}, 1},
		{"covered by none alone", repo.SnapshotStats{Files: 346, FilesNew: 166, FilesChanged: 150}, []repo.FileCounts{usual, {Changed: 150}}, 1},
		{"deleted", repo.SnapshotStats{Files: 20, FilesNew: 0}, []repo.FileCounts{usual}, 1},
		// Accepted or not: what encryption looks like.
		{"new names, accepted", repo.SnapshotStats{Files: 180, FilesNew: 170}, []repo.FileCounts{{New: 200, Gone: 200}}, 1},
		{"most changed, accepted", repo.SnapshotStats{Files: 180, FilesChanged: 120}, []repo.FileCounts{{Changed: 160}}, 1},
		{"less than half changed, accepted", repo.SnapshotStats{Files: 300, FilesNew: 20, FilesChanged: 110}, []repo.FileCounts{{New: 130, Changed: 100}}, 0},
		// Copies of a file that was there do not hide the changed ones.
		{"changed among copies", repo.SnapshotStats{Files: 180 + 800, FilesNew: 800, FilesMoved: 800, FilesChanged: 179}, nil, 1},
		{"more moved than new", repo.SnapshotStats{Files: 180, FilesNew: 1, FilesMoved: 9, FilesChanged: 150}, nil, 1},
	} {
		if c.name == "deleted" {
			hist[0].Files = 180
		}
		if got := one(c.cur, c.usual...); got != c.want {
			t.Errorf("%s: %d reasons, want %d", c.name, got, c.want)
		}
	}
}
