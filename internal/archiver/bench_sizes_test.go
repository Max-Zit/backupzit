package archiver

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// remoteBE makes a local repository behave like a distant object store for
// benchmarks: every pack upload takes a fixed latency plus its size at a
// per-connection speed, with a few uploads at once (#88 P3/P4).
type remoteBE struct {
	backend.Backend
	latency time.Duration
	bps     float64 // bytes per second per upload
	uploads int
}

func (b *remoteBE) Concurrency() int { return b.uploads }

func (b *remoteBE) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "data/") {
		time.Sleep(b.latency + time.Duration(float64(len(data))/b.bps*float64(time.Second)))
	}
	return b.Backend.Save(ctx, name, data)
}

// sizeSource writes files of size bytes (total bytes in all) into folders
// of perDir files, all unique (nothing deduplicates): random, or text of 16
// symbols that compresses about 2:1, so that compression costs real CPU.
func sizeSource(b *testing.B, total, size, perDir int, random bool) string {
	b.Helper()
	src := b.TempDir()
	rng := rand.New(rand.NewPCG(21, 22))
	buf := make([]byte, size)
	for i := 0; i < total/size; i++ {
		for j := range buf {
			if random {
				buf[j] = byte(rng.Uint32())
			} else {
				buf[j] = 'a' + byte(rng.Uint32()&15)
			}
		}
		dir := filepath.Join(src, fmt.Sprintf("d%03d", i/perDir))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%05d", i)), buf, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	return src
}

// BenchmarkBackupSizes backs up 256 MiB as small, medium and large files,
// compressible (text) or not (random), into a local repository and into one
// behind remoteBE (4 uploads of 20 MB/s, 50 ms each), and reports how long
// at least one upload was in flight.
// Run: go test ./internal/archiver -run X -bench BackupSizes -benchtime 2x
func BenchmarkBackupSizes(b *testing.B) {
	const total = 256 << 20
	outer := b
	for _, kind := range []string{"text", "random"} {
		for _, c := range []struct {
			name         string
			size, perDir int
		}{
			{"1MiB", 1 << 20, 64},
			{"32MiB", 32 << 20, 8},
			{"128MiB", 128 << 20, 2},
			{"256MiB", 256 << 20, 1},
		} {
			src := ""
			for _, remote := range []bool{false, true} {
				where := "local"
				if remote {
					where = "remote"
				}
				b.Run(kind+"/"+c.name+"/"+where, func(b *testing.B) {
					if src == "" {
						src = sizeSource(outer, total, c.size, c.perDir, kind == "random")
					}
					b.SetBytes(total)
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						b.StopTimer()
						local, err := backend.OpenLocal(b.TempDir())
						if err != nil {
							b.Fatal(err)
						}
						var be backend.Backend = local
						if remote {
							be = &remoteBE{Backend: local, latency: 50 * time.Millisecond, bps: 20e6, uploads: 4}
						}
						r, err := repo.Init(context.Background(), be)
						if err != nil {
							b.Fatal(err)
						}
						b.StartTimer()
						if _, err := Run(context.Background(), r, Options{Paths: []string{src}, Hostname: "h", Version: "bench", NoParent: true}); err != nil {
							b.Fatal(err)
						}
						b.ReportMetric(r.Stats().UploadBusy.Seconds(), "upload-busy-s")
					}
				})
			}
		}
	}
}
