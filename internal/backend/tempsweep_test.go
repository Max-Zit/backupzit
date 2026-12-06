package backend

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/testutil"
)

func TestSweepTempLocal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "data", "ab", "cd"), 0o755))
	long := time.Now().Add(-3 * time.Hour)
	old1 := filepath.Join(dir, "data", "ab", "p1.tmp-0123456789abcdef")
	old2 := filepath.Join(dir, "data", "ab", "cd", "p2.tmp-0123456789abcdef")
	fresh := filepath.Join(dir, "data", "ab", "p3.tmp-0123456789abcdef")
	plain := filepath.Join(dir, "data", "ab", "p4")
	for _, p := range []string{old1, old2, fresh, plain} {
		must(os.WriteFile(p, []byte("x"), 0o600))
	}
	for _, p := range []string{old1, old2, plain} {
		must(os.Chtimes(p, long, long))
	}
	// Through a wrapper, as the agent has it with a bandwidth limit.
	n, err := SweepTemp(ctx, &throttled{Backend: be}, time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("removed %d, %v; want 2", n, err)
	}
	for _, p := range []string{old1, old2} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there", filepath.Base(p))
		}
	}
	for _, p := range []string{fresh, plain} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed", filepath.Base(p))
		}
	}
}

func TestSweepTempSFTP(t *testing.T) {
	ctx := context.Background()
	srv, err := testutil.StartSFTPServer("backup", "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	be, err := Open(ctx, srv.URL("repo"), Options{SFTPPassword: "pw", SFTPHostKey: srv.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	s := be.(*SFTP)
	if err := s.Save(ctx, "data/ab/real", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	leave := func(name string) {
		t.Helper()
		f, err := s.client.Create(s.p("data/ab/" + name))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte("half"))
		_ = f.Close()
	}
	leave("one.tmp-0123456789abcdef")
	leave("two.tmp-0123456789abcdef")
	// The in-memory server keeps no modification times to set, so age is
	// tested on the local disk; here: nothing is old enough yet ...
	if n, err := s.SweepTemp(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("young files: removed %d, %v; want 0", n, err)
	}
	time.Sleep(20 * time.Millisecond)
	// ... and everything older than 10 ms goes, the real object stays.
	n, err := s.SweepTemp(ctx, 10*time.Millisecond)
	if err != nil || n != 2 {
		t.Fatalf("removed %d, %v; want 2", n, err)
	}
	for _, name := range []string{"one", "two"} {
		if _, err := s.client.Stat(s.p("data/ab/" + name + ".tmp-0123456789abcdef")); err == nil {
			t.Errorf("%s is still there", name)
		}
	}
	if b, err := be.Load(ctx, "data/ab/real"); err != nil || string(b) != "kept" {
		t.Errorf("a real object was damaged: %q %v", b, err)
	}
}
