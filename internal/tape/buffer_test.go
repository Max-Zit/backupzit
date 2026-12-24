package tape

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func randomPacks(n, size int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, size+i)
		_, _ = rand.Read(out[i])
	}
	return out
}

// The packs come back as they were put, the segments are freed as they
// empty, and a file cannot be found by name where the system allows it.
func TestDiskBufferSegments(t *testing.T) {
	defer UseSmallBuffer(10_000)()
	dir := t.TempDir()
	d, chunk, err := openDiskBuffer(dir, 1<<20)
	if err != nil || chunk != 1<<20 {
		t.Fatal(chunk, err)
	}
	packs := randomPacks(20, 3000)
	var at []*diskPack
	for _, p := range packs {
		q, err := d.put(p)
		if err != nil {
			t.Fatal(err)
		}
		at = append(at, q)
	}
	if len(d.open) != 5 {
		t.Errorf("%d segments for 20 packs of 3 kB, want 5", len(d.open))
	}
	for i, q := range at {
		b, err := d.get(q)
		if err != nil || !bytes.Equal(b, packs[i]) {
			t.Fatalf("pack %d: %v", i, err)
		}
	}
	if len(d.open) != 0 {
		t.Errorf("%d segments kept their space after all packs were read", len(d.open))
	}
	// One pack at a time: the segment starts over instead of growing.
	for _, p := range packs {
		q, err := d.put(p)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := d.get(q); err != nil || !bytes.Equal(b, p) {
			t.Fatal(err)
		}
	}
	if d.cur == nil || d.cur.size != 0 || len(d.open) != 1 {
		t.Error("an emptied segment did not start over")
	}
	d.close()
	if e, _ := os.ReadDir(dir); len(e) != 0 {
		t.Errorf("%d files left", len(e))
	}
}

// Data the disk changed must not reach the tape.
func TestDiskBufferDetectsDamage(t *testing.T) {
	defer UseSmallBuffer(1 << 20)()
	d, _, err := openDiskBuffer(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	q, err := d.put(randomPacks(1, 5000)[0])
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	_, _ = q.seg.f.ReadAt(b, 1234)
	b[0] ^= 1
	if _, err := q.seg.f.WriteAt(b, 1234); err != nil {
		t.Fatal(err)
	}
	if _, err := d.get(q); err == nil || !strings.Contains(err.Error(), "other data") {
		t.Fatalf("damaged pack: %v", err)
	}
}

func bufferWriter(t *testing.T) *Writer {
	t.Helper()
	tp := NewFakeTape("BZ0001L5", 64<<20, 256<<10)
	set := NewUUID()
	w, err := NewTapeWriter(context.Background(), WriterConfig{BlockSize: MinBlockSize, Pool: "weekly", SetID: set, Key: LabelKey("k", set), Session: 1, Full: true},
		NewFakeDrive(tp), "BZ0001L5", 1)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func packName(i int) string { return fmt.Sprintf("data/%02x/%02x%062x", i, i, i) }

// A folder that fails in the middle (full disk) does not fail the copy: the
// rest waits in memory, everything reaches the tape once and in order.
func TestSpoolFolderFailsInTheMiddle(t *testing.T) {
	defer UseSmallBuffer(10_000)()
	defer SetSpoolSizes(5_000, 10_000)()
	dir := filepath.Join(t.TempDir(), "b")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	w := bufferWriter(t)
	s := newSpool(ctx, w, BufferOptions{Dir: dir, Chunk: 200_000})
	if s.disk == nil {
		t.Fatal(s.note)
	}
	packs := randomPacks(30, 3000)
	for i, p := range packs {
		if i == 12 {
			s.disk.dir = filepath.Join(dir, "gone") // the next segment cannot be made
		}
		q := bytes.Clone(p)
		if err := s.add(ctx, packName(i), q); err != nil {
			t.Fatal(err)
		}
		clear(q) // the caller reuses its buffer
	}
	if err := s.drain(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.note, "not used any more") || strings.Contains(s.note, ".backupzit") {
		t.Errorf("note %q", s.note)
	}
	e := w.Entries()
	if len(e) != len(packs) {
		t.Fatalf("%d of %d packs on tape", len(e), len(packs))
	}
	for i, p := range packs {
		if e[i].Name != packName(i) || e[i].SHA256 != sha256Hex(p) {
			t.Fatalf("pack %d on tape is %s", i, e[i].Name)
		}
	}
}

// A folder that is not there (its disk is not mounted) is not created, and a
// folder without room is not used: the packs wait in memory.
func TestSpoolFolderNotUsable(t *testing.T) {
	defer UseSmallBuffer(1 << 20)()
	missing := filepath.Join(t.TempDir(), "missing")
	s := newSpool(context.Background(), bufferWriter(t), BufferOptions{Dir: missing, Chunk: 5 << 30})
	defer s.stop()
	if s.disk != nil || !strings.Contains(s.note, "not used") {
		t.Errorf("missing folder: %q", s.note)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("the missing folder was created")
	}
	bufferMargin = 1 << 60
	full := newSpool(context.Background(), bufferWriter(t), BufferOptions{Dir: t.TempDir(), Chunk: 5 << 30})
	defer full.stop()
	if full.disk != nil || !strings.Contains(full.note, "not enough free space") {
		t.Errorf("full folder: %q", full.note)
	}
}

// Stopping a copy with packs waiting ends it at once and frees the folder.
func TestSpoolFolderStop(t *testing.T) {
	defer UseSmallBuffer(10_000)()
	defer SetSpoolSizes(5_000, 10_000)()
	dir := t.TempDir()
	for round := range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		s := newSpool(ctx, bufferWriter(t), BufferOptions{Dir: dir, Chunk: 30_000})
		for i, p := range randomPacks(5+round*2, 3000) {
			if err := s.add(ctx, packName(i), p); err != nil {
				t.Fatal(err)
			}
		}
		cancel()
		done := make(chan struct{})
		go func() { s.stop(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("stop hangs")
		}
		if len(s.disk.open) != 0 {
			t.Fatal("segments left open")
		}
	}
	if e, _ := os.ReadDir(dir); len(e) != 0 {
		t.Errorf("%d files left", len(e))
	}
}
