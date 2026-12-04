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

// #128: a restore test of a backup with large media files picked a file
// bigger than its size limit first and filled the temporary folder; the
// failure then read "no snapshot entries matched". Files that fit are
// picked now, and a failed write is reported as what it is.
func TestSampleVerifyLargeFiles(t *testing.T) {
	ctx := context.Background()
	be, _ := backend.OpenLocal(filepath.Join(tempDir(t), "repo"))
	r, err := repo.Init(ctx, be, repo.Password("x"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(tempDir(t), "Movies", "F9 The Fast Saga (2021) {edition-Director's Cut}")
	os.MkdirAll(src, 0o755)
	big := make([]byte, 8<<20)
	rand.New(rand.NewSource(3)).Read(big)
	os.WriteFile(filepath.Join(src, "F9 The Fast Saga (2021) {edition-Director's Cut}.mkv"), big, 0o600)
	os.WriteFile(filepath.Join(src, "F9 The Fast Saga (2021) {edition-Director's Cut}.en.sdh.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o600)
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{filepath.Dir(src)}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ { // the shuffle puts the large file first half of the time
		st, err := restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{Files: 20, MaxBytes: 1 << 20, TempDir: tempDir(t)})
		if err != nil || st.Files != 1 || st.Bytes > 1<<20 {
			t.Fatalf("a file over the size limit was picked or the test failed: %+v %v", st, err)
		}
	}
	// Only files over the limit: the smallest is tested anyway.
	os.Remove(filepath.Join(src, "F9 The Fast Saga (2021) {edition-Director's Cut}.en.sdh.srt"))
	sn, _ = archiver.Run(ctx, r, archiver.Options{Paths: []string{filepath.Dir(src)}})
	if st, err := restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{Files: 20, MaxBytes: 1 << 20, TempDir: tempDir(t)}); err != nil || st.Files != 1 {
		t.Fatalf("only large files: %+v %v", st, err)
	}
	// A write that fails is reported, not "nothing matched".
	_, err = restorer.SampleVerify(ctx, r, sn, restorer.SampleOptions{Files: 20, MaxBytes: 1 << 20, TempDir: filepath.Join(tempDir(t), "missing", "dir")})
	if err == nil || strings.Contains(err.Error(), "no snapshot entries matched") {
		t.Fatalf("a failed restore reads as: %v", err)
	}
}
