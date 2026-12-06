package backend_test

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/testutil"
)

// Benchmarks of the number of requests a backend makes per operation. The
// S3 and SFTP test servers answer after benchRTT, so what counts is how many
// round trips an operation needs, not the speed of this computer:
//
//	go test ./internal/backend -run '^$' -bench 'Latency' -benchtime 5x -count 6
//
// The in-process servers keep everything in memory; the bandwidth of the
// loopback is far above any real link, so the MB/s shown are not a measure
// of a link, only of the time the round trips add.
const benchRTT = 10 * time.Millisecond

type benchTarget struct {
	name string
	open func(b *testing.B) backend.Backend
}

func latencyTargets() []benchTarget {
	ts := latencyTestServers()
	// A real SFTP server (an OpenSSH on another computer) when
	// BACKUPZIT_BENCH_SFTP names it: sftp://user@host/dir, with the private
	// key file in BACKUPZIT_BENCH_SFTP_KEY. The host key is not checked.
	if u := os.Getenv("BACKUPZIT_BENCH_SFTP"); u != "" {
		ts = append(ts, benchTarget{"sftp-real", func(b *testing.B) backend.Backend {
			be, err := backend.Open(context.Background(), u, backend.Options{SFTPKeyFile: os.Getenv("BACKUPZIT_BENCH_SFTP_KEY"), SFTPInsecure: true})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				ctx := context.Background()
				if names, err := be.List(ctx, ""); err == nil {
					for _, n := range names {
						_ = be.Remove(ctx, n)
					}
				}
				if dr, ok := be.(backend.DirRemover); ok {
					_ = dr.RemoveDirs(ctx)
				}
				_ = be.Close()
			})
			return be
		}})
	}
	return ts
}

func latencyTestServers() []benchTarget {
	return []benchTarget{
		{"s3", func(b *testing.B) backend.Backend {
			srv, err := testutil.StartS3Server("bkt")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(srv.Close)
			srv.SetLatency(benchRTT)
			be, err := backend.Open(context.Background(), "s3://"+srv.Host+"/bkt/p?tls=false", backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
			if err != nil {
				b.Fatal(err)
			}
			return be
		}},
		{"sftp", func(b *testing.B) backend.Backend {
			srv, err := testutil.StartSFTPServer("backup", "pw")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = srv.Close() })
			srv.SetLatency(benchRTT)
			be, err := backend.Open(context.Background(), srv.URL("repo"), backend.Options{SFTPPassword: "pw", SFTPHostKey: srv.Fingerprint})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = be.Close() })
			return be
		}},
	}
}

func randBytes(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func BenchmarkLatencyBackend(b *testing.B) {
	for _, tg := range latencyTargets() {
		b.Run(tg.name, func(b *testing.B) { benchOps(b, tg.open(b)) })
	}
}

// BenchmarkLocalBackend runs the same operations on a local folder (no
// latency): the cost of the file system calls of each operation.
func BenchmarkLocalBackend(b *testing.B) {
	be, err := backend.OpenLocal(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	benchOps(b, be)
}

func benchOps(b *testing.B, be backend.Backend) {
	ctx := context.Background()
	pack := randBytes(16<<20, 1)
	small := randBytes(8<<10, 2)

	b.Run("SaveSmall", func(b *testing.B) {
		b.SetBytes(int64(len(small)))
		for i := 0; i < b.N; i++ {
			if err := be.Save(ctx, fmt.Sprintf("index/%08d", i), small); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SavePack16MiB", func(b *testing.B) {
		b.SetBytes(int64(len(pack)))
		for i := 0; i < b.N; i++ {
			if err := be.Save(ctx, fmt.Sprintf("data/%02x/pack%06d", i%256, i), pack); err != nil {
				b.Fatal(err)
			}
		}
	})
	if err := be.Save(ctx, "data/aa/big", pack); err != nil {
		b.Fatal(err)
	}
	b.Run("LoadPack16MiB", func(b *testing.B) {
		b.SetBytes(int64(len(pack)))
		for i := 0; i < b.N; i++ {
			got, err := be.Load(ctx, "data/aa/big")
			if err != nil || len(got) != len(pack) {
				b.Fatalf("%d bytes, %v", len(got), err)
			}
		}
	})
	b.Run("LoadSmall", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := be.Load(ctx, "index/00000000"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("LoadRange256KiB", func(b *testing.B) {
		b.SetBytes(256 << 10)
		for i := 0; i < b.N; i++ {
			if _, err := be.LoadRange(ctx, "data/aa/big", int64(i%32)<<19, 256<<10); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Size", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := be.Size(ctx, "data/aa/big"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkLatencyList lists a repository of 2,000 packs in 256 folders.
func BenchmarkLatencyList(b *testing.B) {
	ctx := context.Background()
	for _, tg := range latencyTargets() {
		b.Run(tg.name, func(b *testing.B) {
			be := tg.open(b)
			tiny := []byte("x")
			for i := 0; i < 2000; i++ {
				if err := be.Save(ctx, fmt.Sprintf("data/%02x/p%05d", i%256, i), tiny); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				names, err := be.List(ctx, "data")
				if err != nil || len(names) != 2000 {
					b.Fatalf("%d names, %v", len(names), err)
				}
			}
		})
	}
}

// BenchmarkLatencyRemove removes 50 packs one after another, as prune does.
func BenchmarkLatencyRemove50(b *testing.B) {
	ctx := context.Background()
	for _, tg := range latencyTargets() {
		b.Run(tg.name, func(b *testing.B) {
			be := tg.open(b)
			tiny := []byte("x")
			for i := 0; i < b.N*50; i++ {
				if err := be.Save(ctx, fmt.Sprintf("data/%02x/p%06d", i%256, i), tiny); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N*50; i++ {
				if err := be.Remove(ctx, fmt.Sprintf("data/%02x/p%06d", i%256, i)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkLocalList(b *testing.B) {
	ctx := context.Background()
	be, err := backend.OpenLocal(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		if err := be.Save(ctx, fmt.Sprintf("data/%02x/p%05d", i%256, i), []byte("x")); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if names, err := be.List(ctx, "data"); err != nil || len(names) != 2000 {
			b.Fatalf("%d names, %v", len(names), err)
		}
	}
}

// BenchmarkLatencyRemoveQuiet50 is BenchmarkLatencyRemove50 without the
// request that asks first whether the object is there (what prune uses).
func BenchmarkLatencyRemoveQuiet50(b *testing.B) {
	ctx := context.Background()
	for _, tg := range latencyTargets() {
		b.Run(tg.name, func(b *testing.B) {
			be := tg.open(b)
			tiny := []byte("x")
			for i := 0; i < b.N*50; i++ {
				if err := be.Save(ctx, fmt.Sprintf("data/%02x/p%06d", i%256, i), tiny); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N*50; i++ {
				if err := backend.RemoveQuiet(ctx, be, fmt.Sprintf("data/%02x/p%06d", i%256, i)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
