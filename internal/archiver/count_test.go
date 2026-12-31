package archiver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// What is counted beside a first backup is what the backup stores.
func TestCountedMatchesBackup(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	for name, size := range map[string]int{"a.txt": 1000, "sub/b.bin": 70000, "sub/deep/c": 0, "skip/d.txt": 5000, "e.tmp": 300} {
		p := filepath.Join(src, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	be, err := backend.Open(ctx, filepath.Join(t.TempDir(), "repo"), backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	opts := Options{Paths: []string{filepath.Join(src, "sub"), src}, Excludes: []string{"*.tmp", "skip"}, NoParent: true}
	files, bytes, ok := countSource(ctx, Options{Paths: []string{src, filepath.Join(src, "sub")}, Excludes: opts.Excludes}, nil, systemSkips(opts.Paths))
	if !ok {
		t.Fatal("not counted")
	}
	opts.Paths = []string{src}
	calls := 0
	opts.Counted = func(f, b uint64) { calls++ }
	sn, err := Run(ctx, r, opts)
	if err != nil {
		t.Fatal(err)
	}
	if sn.Stats.Files != files || sn.Stats.Bytes != bytes || files != 3 || calls > 1 {
		t.Errorf("counted %d files, %d bytes (%d calls); backed up %d, %d", files, bytes, calls, sn.Stats.Files, sn.Stats.Bytes)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, ok := countSource(cctx, opts, nil, systemSkips(opts.Paths)); ok {
		t.Error("a cancelled count reported a result")
	}
}
