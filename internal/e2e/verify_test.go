package e2e

import (
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

func TestSampleVerify(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(tempDir(t), "repo")
	be, _ := backend.OpenLocal(dir)
	r, err := repo.Init(ctx, be, repo.Password("x"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(tempDir(t), "src")
	makeSource(t, src, rand.New(rand.NewSource(9)))
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{Files: 20, MaxBytes: 20 << 20, TempDir: tempDir(t)})
	if err != nil || len(st.Errors) > 0 || st.Files == 0 || st.Files > 20 || st.Bytes > 20<<20+30<<20 {
		t.Fatalf("sample verify: %+v %v", st, err)
	}
	t.Logf("verified %d of %d files, %d bytes", st.Files, st.Candidates, st.Bytes)

	// Damage every pack: the test must notice.
	packs, _ := filepath.Glob(filepath.Join(dir, "data", "*", "*"))
	for _, p := range packs {
		b, _ := os.ReadFile(p)
		for i := 100; i < len(b)-100; i += 4096 {
			b[i] ^= 0xff
		}
		os.WriteFile(p, b, 0o600)
	}
	r.Close()
	be, _ = backend.OpenLocal(dir)
	r, _ = repo.Open(ctx, be, repo.Password("x"))
	st, err = restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{Files: 20, MaxBytes: 20 << 20, TempDir: tempDir(t)})
	if err == nil && len(st.Errors) == 0 {
		t.Fatalf("corruption not detected: %+v", st)
	}
}

// #128: the restore test failed with "no snapshot entries matched the
// include paths" when it picked a file whose name holds a backslash (such
// names come to Linux agents from NAS shares written by Mac/Linux clients):
// the joined path was split again at the backslash.
func TestSampleVerifyOddNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot hold a backslash")
	}
	ctx := context.Background()
	be, _ := backend.OpenLocal(filepath.Join(tempDir(t), "repo"))
	r, err := repo.Init(ctx, be, repo.Password("x"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(tempDir(t), "Media")
	names := []string{`Movie\Part 1.mkv`, `Movie [1080p] (2020).mkv`, `Movie.en.srt`, `name with trailing dot.`, `ending in space `, `..hidden`, `star*?.srt`}
	if err := os.MkdirAll(filepath.Join(src, `Films\2020`), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, n := range names {
		for _, d := range []string{src, filepath.Join(src, `Films\2020`)} {
			if err := os.WriteFile(filepath.Join(d, n), []byte(strings.Repeat("x", 100+i)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ { // random picks: all files fit, so every one is picked
		st, err := restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{Files: 50, MaxBytes: 1 << 20, TempDir: tempDir(t)})
		if err != nil || len(st.Errors) > 0 || st.Files != 2*len(names) {
			t.Fatalf("restore test with odd names: %+v %v", st, err)
		}
	}
}
