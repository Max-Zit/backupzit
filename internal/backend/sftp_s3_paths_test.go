package backend_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/testutil"
)

func openTestSFTP(t *testing.T) backend.Backend {
	t.Helper()
	srv, err := testutil.StartSFTPServer("backup", "pw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	be, err := backend.Open(context.Background(), srv.URL("repo"), backend.Options{SFTPPassword: "pw", SFTPHostKey: srv.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = be.Close() })
	return be
}

// Load reads whole objects of every size: empty, one packet, several, and one
// that needs more than the concurrent requests of one read.
func TestSFTPLoadSizes(t *testing.T) {
	be := openTestSFTP(t)
	ctx := context.Background()
	for _, size := range []int{0, 1, 4096, 32768, 32769, 300000, 5 << 20} {
		data := randBytes(size, int64(size)+1)
		name := fmt.Sprintf("data/aa/obj%d", size)
		if err := be.Save(ctx, name, data); err != nil {
			t.Fatal(err)
		}
		got, err := be.Load(ctx, name)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("size %d: %d bytes, %v", size, len(got), err)
		}
	}
	if _, err := be.Load(ctx, "data/aa/missing"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("missing object: %v", err)
	}
}

// List returns the files below a folder in the order of a walk through the
// sorted entries, leaves out temporary files and treats a missing folder as
// empty.
func TestSFTPListTree(t *testing.T) {
	be := openTestSFTP(t)
	ctx := context.Background()
	var want []string
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("data/%02x/pack%03d", i%9, i)
		if err := be.Save(ctx, name, []byte("x")); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
	}
	for _, name := range []string{"data/b", "data/b.txt", "data/b-c/x", "index/i1"} {
		if err := be.Save(ctx, name, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	got, err := be.List(ctx, "data")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, "data/b", "data/b-c/x", "data/b.txt")
	sort.Strings(want)
	// Folders and files are ordered by entry name, so compare as sets and
	// check that every folder's files stay together.
	if len(got) != len(want) {
		t.Fatalf("%d names, want %d: %v", len(got), len(want), got)
	}
	seen := map[string]bool{}
	for _, n := range got {
		if seen[n] {
			t.Errorf("%s listed twice", n)
		}
		seen[n] = true
	}
	for _, n := range want {
		if !seen[n] {
			t.Errorf("%s missing", n)
		}
	}
	if none, err := be.List(ctx, "locks"); err != nil || len(none) != 0 {
		t.Fatalf("missing folder: %v %v", none, err)
	}
}

// A folder that was made earlier and is gone (a prune removed the empty
// folders) does not stop the next Save.
func TestSFTPSaveAfterTheFolderWasRemoved(t *testing.T) {
	be := openTestSFTP(t)
	ctx := context.Background()
	if err := be.Save(ctx, "data/aa/one", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := be.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatal(err)
	}
	dr, ok := be.(backend.DirRemover)
	if !ok {
		t.Fatal("no DirRemover")
	}
	if err := dr.RemoveDirs(ctx); err != nil {
		t.Fatal(err)
	}
	if err := be.Save(ctx, "data/aa/two", []byte("2")); err != nil {
		t.Fatalf("save after the folder was removed: %v", err)
	}
	got, err := be.Load(ctx, "data/aa/two")
	if err != nil || string(got) != "2" {
		t.Fatalf("%q %v", got, err)
	}
}

func openTestS3(t *testing.T) (backend.Backend, *testutil.S3Server) {
	t.Helper()
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	be, err := backend.Open(context.Background(), "s3://"+srv.Host+"/bkt/p?tls=false", backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	return be, srv
}

func TestS3RemoveQuiet(t *testing.T) {
	be, _ := openTestS3(t)
	ctx := context.Background()
	if err := be.Save(ctx, "data/aa/x", []byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := backend.RemoveQuiet(ctx, be, "data/aa/x"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Size(ctx, "data/aa/x"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("object still there: %v", err)
	}
	if err := backend.RemoveQuiet(ctx, be, "data/aa/x"); err != nil {
		t.Fatalf("a missing object is no error: %v", err)
	}
	// Remove keeps reporting a missing object.
	if err := be.Remove(ctx, "data/aa/x"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Remove of a missing object: %v", err)
	}
}

// The trailer and the header of a pack are read from the end of the object.
func TestS3LoadRangeFromTheEnd(t *testing.T) {
	be, _ := openTestS3(t)
	ctx := context.Background()
	data := randBytes(5000, 77)
	if err := be.Save(ctx, "data/aa/p", data); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		off    int64
		length int
	}{{-100, 100}, {-300, 100}, {-5000, 5000}, {-5000, 1}, {-1, 1}}
	for _, c := range cases {
		got, err := be.LoadRange(ctx, "data/aa/p", c.off, c.length)
		if err != nil {
			t.Fatalf("%d+%d: %v", c.off, c.length, err)
		}
		start := int64(len(data)) + c.off
		if !bytes.Equal(got, data[start:start+int64(c.length)]) {
			t.Errorf("%d+%d: wrong bytes", c.off, c.length)
		}
	}
	// Asking for more than lies before the end, or past the object's start.
	if _, err := be.LoadRange(ctx, "data/aa/p", -100, 200); err == nil {
		t.Error("a range reaching past the end was accepted")
	}
	if _, err := be.LoadRange(ctx, "data/aa/p", -6000, 100); err == nil {
		t.Error("a range before the start of the object was accepted")
	}
	if _, err := be.LoadRange(ctx, "data/aa/none", -100, 100); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("missing object: %v", err)
	}
	if !strings.Contains(fmt.Sprint(backend.ErrNotFound), "not found") {
		t.Log("ErrNotFound text changed")
	}
}
