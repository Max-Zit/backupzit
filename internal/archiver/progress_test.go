package archiver

import (
	"context"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// progressCall is one Progress call as the test saw it.
type progressCall struct {
	path                    string
	files, bytes, bytesRead uint64
	at                      time.Time
}

// progressDir writes a.txt, big.bin (size bytes of random data) and z.txt.
func progressDir(t *testing.T, size int) (dir, big string) {
	t.Helper()
	dir = t.TempDir()
	data := make([]byte, size)
	rng := rand.New(rand.NewPCG(5, 6))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	big = filepath.Join(dir, "big.bin")
	for name, b := range map[string][]byte{"a.txt": []byte("small file a"), "big.bin": data, "z.txt": []byte("small file z")} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, big
}

// recordProgress returns a Progress func and the calls it saw.
func recordProgress() (func(string, *repo.SnapshotStats), func() []progressCall) {
	var mu sync.Mutex
	var calls []progressCall
	return func(p string, s *repo.SnapshotStats) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, progressCall{p, s.Files, s.Bytes, s.BytesRead, time.Now()})
		}, func() []progressCall {
			mu.Lock()
			defer mu.Unlock()
			return append([]progressCall(nil), calls...)
		}
}

// checkMonotonic fails when a count goes down between two calls: the
// console's speed and the Proxmox volume progress take differences.
func checkMonotonic(t *testing.T, calls []progressCall) {
	t.Helper()
	for i := 1; i < len(calls); i++ {
		a, b := calls[i-1], calls[i]
		if b.files < a.files || b.bytes < a.bytes || b.bytesRead < a.bytesRead {
			t.Fatalf("progress went down from %+v to %+v", a, b)
		}
	}
}

// #88: the progress moves while one large file is read (bytes read and
// processed), the file counts as a file only once it is done, and nothing
// goes down.
func TestProgressInsideALargeFile(t *testing.T) {
	old := progressEvery
	progressEvery = 0 // every chunk
	t.Cleanup(func() { progressEvery = old })
	const size = 24 << 20
	dir, big := progressDir(t, size)
	progress, calls := recordProgress()
	r := testRepo(t)
	sn, err := Run(context.Background(), r, Options{Paths: []string{dir}, Version: "test", NoParent: true, Progress: progress, FileReaders: 1})
	if err != nil {
		t.Fatal(err)
	}
	all := calls()
	checkMonotonic(t, all)
	var inBig []progressCall
	for _, c := range all {
		if c.path == big {
			inBig = append(inBig, c)
		}
	}
	// Chunks are at most 8 MiB: at least three reports while it is read.
	if len(inBig) < 4 {
		t.Fatalf("%d progress calls for the large file, want one per chunk: %+v", len(inBig), all)
	}
	before := inBig[0]
	if before.files != 1 || before.bytesRead != uint64(len("small file a")) {
		t.Errorf("when the large file starts: %+v (want only a.txt counted)", before)
	}
	for _, c := range inBig[1:] {
		if c.files != before.files {
			t.Errorf("the file in progress counts as done: %+v", c)
		}
		if c.bytes > before.bytes+size || c.bytes-before.bytes != c.bytesRead-before.bytesRead {
			t.Errorf("bytes processed %d and read %d do not follow the read of the file (start %+v)", c.bytes, c.bytesRead, before)
		}
	}
	if last := inBig[len(inBig)-1]; last.bytesRead <= before.bytesRead {
		t.Errorf("bytes read did not move inside the large file: %+v", inBig)
	}
	var after progressCall // z.txt starts: the large file is done
	for _, c := range all {
		if filepath.Base(c.path) == "z.txt" {
			after = c
			break
		}
	}
	if after.files != 2 || after.bytes != before.bytes+size || after.bytesRead != before.bytesRead+size {
		t.Errorf("after the large file: %+v", after)
	}
	st := sn.Stats
	if st.Files != 3 || st.BytesRead != uint64(size+2*len("small file a")) || st.Bytes != st.BytesRead {
		t.Errorf("snapshot stats: files %d, bytes %d, read %d", st.Files, st.Bytes, st.BytesRead)
	}
}

// A large file whose read fails part-way: the bytes read count (nothing
// goes down), and the file counts as done afterwards, as in the stats.
func TestProgressOfAFileThatFailsPartWay(t *testing.T) {
	old := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = old })
	dir, big := progressDir(t, 24<<20)
	failing := true
	failReads(t, 20<<20, &failing)
	progress, calls := recordProgress()
	r := testRepo(t)
	sn, err := Run(context.Background(), r, Options{Paths: []string{dir}, Version: "test", NoParent: true, Progress: progress, FileReaders: 1})
	if err != nil {
		t.Fatal(err)
	}
	all := calls()
	checkMonotonic(t, all)
	if len(sn.Stats.Errors) != 1 { // only the large file reaches 20 MiB
		t.Fatalf("errors %v", sn.Stats.Errors)
	}
	var after progressCall // when z.txt starts (the last call is the run's end)
	for _, c := range all {
		if strings.HasSuffix(c.path, "z.txt") {
			after = c
		}
	}
	if after.path == big || after.files != 2 {
		t.Errorf("after the failed file: %+v", after)
	}
	if sn.Stats.BytesRead < after.bytesRead {
		t.Errorf("the stats read %d bytes, less than the progress showed (%d)", sn.Stats.BytesRead, after.bytesRead)
	}
}

// slowReader delays every read, like a slow disk.
type slowReader struct {
	io.ReadCloser
	pause time.Duration
}

func (s *slowReader) Read(b []byte) (int, error) {
	time.Sleep(s.pause)
	return s.ReadCloser.Read(b)
}

// The calls inside a file are throttled to progressEvery: the hot path
// does not report every chunk.
func TestProgressIsThrottled(t *testing.T) {
	old := progressEvery
	progressEvery = 100 * time.Millisecond
	t.Cleanup(func() { progressEvery = old })
	dir, big := progressDir(t, 16<<20)
	oldOpen := openSource
	t.Cleanup(func() { openSource = oldOpen })
	openSource = func(p string) (io.ReadCloser, error) {
		f, err := oldOpen(p)
		if err != nil || p != big {
			return f, err
		}
		return &slowReader{ReadCloser: f, pause: 10 * time.Millisecond}, nil
	}
	progress, calls := recordProgress()
	r := testRepo(t)
	if _, err := Run(context.Background(), r, Options{Paths: []string{dir}, Version: "test", NoParent: true, Progress: progress, FileReaders: 1}); err != nil {
		t.Fatal(err)
	}
	var inBig []progressCall
	for _, c := range calls() {
		if c.path == big {
			inBig = append(inBig, c)
		}
	}
	if len(inBig) < 2 {
		t.Fatalf("no progress while the slow file was read: %+v", inBig)
	}
	for i := 1; i < len(inBig); i++ {
		// The test takes its time a moment after the archiver: a little
		// leeway.
		if d := inBig[i].at.Sub(inBig[i-1].at); d < progressEvery-5*time.Millisecond {
			t.Errorf("two calls %v apart inside the file, want at least %v", d, progressEvery)
		}
	}
}
