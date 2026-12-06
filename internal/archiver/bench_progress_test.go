package archiver

import (
	"fmt"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// progressLocked runs for every file walked. With many unreadable files the
// error list is long, and it used to be copied on every call: a backup of
// 100 000 small files with 1 000 errors copied 100 million strings in all.
func benchProgress(b *testing.B, errs int) {
	a := &Archiver{inflight: map[*curFile]struct{}{}}
	a.opts.Progress = func(string, *repo.SnapshotStats) {}
	for i := 0; i < errs; i++ {
		a.stats.Errors = append(a.stats.Errors, fmt.Sprintf("/data/dir%d/file%d: permission denied", i%50, i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.progressLocked("/data/x")
	}
}

func BenchmarkProgressNoErrors(b *testing.B)  { benchProgress(b, 0) }
func BenchmarkProgress1kErrors(b *testing.B)  { benchProgress(b, 1000) }
func BenchmarkProgress20kErrors(b *testing.B) { benchProgress(b, 20000) }
