package e2e

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// crashBackend refuses to write objects below one folder once armed, the way
// a process that ends (power cut, killed service, lost connection) between
// two of the writes of a backup does.
type crashBackend struct {
	backend.Backend
	prefix string
	armed  atomic.Bool
}

var errCrash = errors.New("simulated crash")

func (c *crashBackend) Save(ctx context.Context, name string, data []byte) error {
	if c.armed.Load() && strings.HasPrefix(name, c.prefix) {
		return errCrash
	}
	return c.Backend.Save(ctx, name, data)
}

// A backup that ends after its data packs are written but before its index
// or its snapshot is, leaves a repository that still checks, still restores
// every earlier snapshot, takes the next backup, and loses nothing when it
// is pruned afterwards (what the unreferenced packs of the failed run are
// for the prune is the case a bug could turn into data loss).
func TestCrashDuringBackupLeavesRepositoryConsistent(t *testing.T) {
	for _, crashAt := range []string{"index/", "snapshots/"} {
		for _, encrypted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s encrypted=%v", strings.TrimSuffix(crashAt, "/"), encrypted), func(t *testing.T) {
				ctx := context.Background()
				repoDir := filepath.Join(tempDir(t), "repo")
				local, err := backend.OpenLocal(repoDir)
				if err != nil {
					t.Fatal(err)
				}
				be := &crashBackend{Backend: local, prefix: crashAt}
				var opts []repo.Option
				if encrypted {
					opts = append(opts, repo.Password("crash-test"))
				}
				r, err := repo.Init(ctx, be, opts...)
				if err != nil {
					t.Fatal(err)
				}
				rng := rand.New(rand.NewSource(9))
				src := filepath.Join(tempDir(t), "src")
				for i := 0; i < 4; i++ {
					writeFile(t, filepath.Join(src, fmt.Sprintf("f%d.bin", i)), randBytes(rng, 2*mib))
				}
				want1 := manifest(t, src)
				sn1, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test"})
				if err != nil {
					t.Fatal(err)
				}

				// The source changes and the next backup dies half way.
				writeFile(t, filepath.Join(src, "new.bin"), randBytes(rng, 3*mib))
				os.Remove(filepath.Join(src, "f0.bin"))
				want2 := manifest(t, src)
				be.armed.Store(true)
				if _, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Parent: sn1, Version: "test"}); err == nil {
					t.Fatal("the backup did not fail although the storage refused writes")
				}
				be.armed.Store(false)
				r.Close()

				verify := func(stage string, r *repo.Repository, sn *repo.Snapshot, want map[string]entry, snapshots int) {
					t.Helper()
					res, err := checker.Run(ctx, r, checker.Options{ReadData: true})
					if err != nil || !res.OK() || res.Snapshots != snapshots {
						t.Fatalf("%s: check: %v %+v", stage, err, res)
					}
					tgt := filepath.Join(tempDir(t), "out")
					if st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: tgt, Verify: true}); err != nil || len(st.Errors) > 0 {
						t.Fatalf("%s: restore: %v %v", stage, err, st)
					}
					compareManifests(t, want, manifest(t, restoredRoot(t, tgt, src)))
				}

				r2, err := repo.Open(ctx, be, opts...)
				if err != nil {
					t.Fatalf("open after the crash: %v", err)
				}
				verify("after the crash", r2, sn1, want1, 1)

				// A prune now sees packs (and maybe index files) no snapshot uses.
				lock, err := r2.Lock(ctx, true, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r2.Prune(ctx, repo.PruneOptions{}); err != nil {
					t.Fatalf("prune after the crash: %v", err)
				}
				lock.Unlock()
				r2.Close()
				r3, err := repo.Open(ctx, be, opts...)
				if err != nil {
					t.Fatal(err)
				}
				verify("after the prune", r3, sn1, want1, 1)

				// The next backup works and is complete.
				sn2, err := archiver.Run(ctx, r3, archiver.Options{Paths: []string{src}, Parent: sn1, Version: "test"})
				if err != nil {
					t.Fatalf("backup after the crash: %v", err)
				}
				verify("next backup", r3, sn2, want2, 2)
				r3.Close()
				r4, err := repo.Open(ctx, be, opts...)
				if err != nil {
					t.Fatal(err)
				}
				defer r4.Close()
				verify("reopened", r4, sn2, want2, 2)
			})
		}
	}
}
