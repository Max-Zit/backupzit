package archiver

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// benchSource writes files files of size bytes each (random, so that nothing
// deduplicates or compresses away) into 20 folders.
func benchSource(b *testing.B, files, size int) string {
	b.Helper()
	src := b.TempDir()
	rng := rand.New(rand.NewPCG(11, 12))
	buf := make([]byte, size)
	for i := 0; i < files; i++ {
		for j := range buf {
			buf[j] = byte(rng.Uint32())
		}
		dir := filepath.Join(src, fmt.Sprintf("d%02d", i%20))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%05d.bin", i)), buf, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	return src
}

func benchRepo(b *testing.B) *repo.Repository {
	b.Helper()
	be, err := backend.OpenLocal(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	r, err := repo.Init(context.Background(), be)
	if err != nil {
		b.Fatal(err)
	}
	return r
}

func benchBackup(b *testing.B, files, size int) {
	src := benchSource(b, files, size)
	b.SetBytes(int64(files) * int64(size))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		r := benchRepo(b)
		b.StartTimer()
		if _, err := Run(context.Background(), r, Options{Paths: []string{src}, Hostname: "h", Version: "bench"}); err != nil {
			b.Fatal(err)
		}
	}
}

// 2 000 small files: the per-file cost (walk, tree, index lookups).
func BenchmarkBackupSmallFiles(b *testing.B) { benchBackup(b, 2000, 2<<10) }

// One 64 MiB file: chunking, hashing, compressing and writing packs.
func BenchmarkBackupLargeFile(b *testing.B) { benchBackup(b, 1, 64<<20) }

// The second backup of an unchanged source: everything is matched against
// the parent and nothing is read again, the usual night of a file server.
func BenchmarkBackupUnchanged(b *testing.B) {
	src := benchSource(b, 2000, 2<<10)
	ctx := context.Background()
	r := benchRepo(b)
	opts := Options{Paths: []string{src}, Hostname: "h", Version: "bench"}
	first, err := Run(ctx, r, opts)
	if err != nil {
		b.Fatal(err)
	}
	opts.Parent = first
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sn, err := Run(ctx, r, opts)
		if err != nil {
			b.Fatal(err)
		}
		if sn.Stats.FilesSkipped != 2000 {
			b.Fatalf("not unchanged: %+v", sn.Stats)
		}
	}
}
