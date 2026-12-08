package backend_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/testutil"
)

var (
	pack     = "data/ab/" + strings.Repeat("ab", 32)
	oldTemp  = pack + ".tmp-0123456789abcdef"
	newTemp  = "index/" + strings.Repeat("cd", 32) + ".tmp-fedcba9876543210"
	topTemp  = "config.tmp-00112233445566aa"
	notOurs  = "data/ab/notes.tmp-0123456789ABCDEF" // upper case: not a name Save gives
	notTemp2 = "data/ab/keep.tmp-0123"
)

// plantTemps writes an object and files that look like temporary ones with
// write (relative name).
func plantTemps(t *testing.T, write func(name string) error) {
	t.Helper()
	for _, n := range []string{pack, oldTemp, newTemp, topTemp, notOurs, notTemp2} {
		if err := write(n); err != nil {
			t.Fatalf("plant %s: %v", n, err)
		}
	}
}

// Only files named exactly like a save's temporary file and older than the
// limit go; objects, other names and younger temporary files stay.
func TestSweepTempLocal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	l, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	old := time.Now().Add(-48 * time.Hour)
	plantTemps(t, func(n string) error {
		p := filepath.Join(dir, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			return err
		}
		if n == newTemp {
			return nil
		}
		return os.Chtimes(p, old, old)
	})
	n, ok, err := backend.SweepTemp(ctx, backend.Throttle(l), time.Now().Add(-24*time.Hour))
	if err != nil || !ok {
		t.Fatalf("sweep: %v %v", ok, err)
	}
	if n != 2 {
		t.Errorf("removed %d, want 2 (the old pack and config temporary files)", n)
	}
	for _, gone := range []string{oldTemp, topTemp} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", gone, err)
		}
	}
	for _, stays := range []string{pack, newTemp, notOurs, notTemp2} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(stays))); err != nil {
			t.Errorf("%s removed: %v", stays, err)
		}
	}
}

func TestSweepTempSFTPAndObjectStores(t *testing.T) {
	ctx := context.Background()
	srv, err := testutil.StartSFTPServer("backup", "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	be, err := backend.Open(ctx, srv.URL("repo"), backend.Options{SFTPPassword: "pw", SFTPHostKey: srv.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	// Save leaves no temporary file; write ones as a writer cut off would.
	if err := be.Save(ctx, pack, []byte("x")); err != nil {
		t.Fatal(err)
	}
	s, ok := be.(*backend.SFTP)
	if !ok {
		t.Fatalf("%T", be)
	}
	for _, n := range []string{oldTemp, topTemp, notOurs} {
		if err := s.SaveRaw(ctx, n, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	// Everything written before now counts as old here (the in-memory
	// server keeps no settable times).
	n, ok, err := backend.SweepTemp(ctx, be, time.Now().Add(time.Minute))
	if err != nil || !ok || n != 2 {
		t.Fatalf("sftp sweep: %d %v %v", n, ok, err)
	}
	names, err := be.List(ctx, "data")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	if len(names) != 1 || names[0] != pack {
		t.Errorf("objects after the sweep: %v", names)
	}

	s3srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer s3srv.Close()
	s3, err := backend.Open(ctx, "s3://"+s3srv.Host+"/bkt/p?tls=false", backend.Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := backend.SweepTemp(ctx, s3, time.Now()); ok {
		t.Error("an object store has no temporary files to sweep")
	}
}
