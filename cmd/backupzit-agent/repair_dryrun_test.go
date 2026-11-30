package main

import (
	"context"
	"crypto/sha256"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
)

// Test round 4 (#03): the dry run of repair names the backups that need the
// data of the damaged pack, as the real repair would, and leaves the index
// as it is.
func TestRepairDryRunNamesAffectedSnapshots(t *testing.T) {
	ctx := context.Background()
	oldChecker, oldRepo := checker.DefaultRetryPause, repo.DefaultRetryPause
	checker.DefaultRetryPause, repo.DefaultRetryPause = time.Millisecond, time.Millisecond
	t.Cleanup(func() { checker.DefaultRetryPause, repo.DefaultRetryPause = oldChecker, oldRepo })

	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte(strings.Repeat("data ", 5000)), 0o600); err != nil {
		t.Fatal(err)
	}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", NoParent: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	// One pack is damaged: the biggest, which holds the file's data.
	var packPath string
	var packSize int64
	filepath.WalkDir(filepath.Join(repoDir, "data"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil && fi.Size() > packSize {
				packPath, packSize = p, fi.Size()
			}
		}
		return nil
	})
	b, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0xff
	_ = os.Chmod(packPath, 0o600)
	if err := os.WriteFile(packPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	indexState := func() map[string][32]byte {
		m := map[string][32]byte{}
		filepath.WalkDir(filepath.Join(repoDir, "index"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				c, _ := os.ReadFile(p)
				m[p] = sha256.Sum256(c)
			}
			return nil
		})
		return m
	}
	before := indexState()

	text, runErr := captureStdout(t, func() error {
		return cmdRepair(ctx, []string{"--repo", repoDir, "--password", "pw", "--dry-run"})
	})
	if runErr != nil {
		t.Fatalf("repair --dry-run: %v\n%s", runErr, text)
	}
	line := "snapshot " + sn.ID.Short() + " of " + sn.Hostname + " from "
	for _, want := range []string{"damaged pack:", line, "needs lost data", "run without --dry-run"} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "took ") {
		t.Errorf("the dry run claims to have taken packs out:\n%s", text)
	}
	after := indexState()
	if len(after) != len(before) {
		t.Fatalf("index files %d before, %d after the dry run", len(before), len(after))
	}
	for p, h := range before {
		if after[p] != h {
			t.Errorf("index file %s changed in the dry run", p)
		}
	}

	// The real repair names the same backup (DropDamagedPacks finds them
	// with AffectedByPacks) and takes the pack out.
	text, runErr = captureStdout(t, func() error {
		return cmdRepair(ctx, []string{"--repo", repoDir, "--password", "pw"})
	})
	if runErr != nil {
		t.Fatalf("repair: %v\n%s", runErr, text)
	}
	for _, want := range []string{"took 1 packs", line} {
		if !strings.Contains(text, want) {
			t.Errorf("repair output lacks %q:\n%s", want, text)
		}
	}
}

// captureStdout runs f with os.Stdout going to a pipe that is read while f
// runs (a full pipe would block f), and returns what f printed.
func captureStdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(pr)
		done <- b
	}()
	os.Stdout = pw
	runErr := f()
	os.Stdout = old
	_ = pw.Close()
	out := <-done
	_ = pr.Close()
	return string(out), runErr
}
