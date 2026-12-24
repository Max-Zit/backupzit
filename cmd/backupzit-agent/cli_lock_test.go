package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/mysqldb"
	"github.com/max-zit/backupzit/internal/repo"
)

// backup, restore and check read and write the repository like the console's
// runs do, which hold a shared lock: a prune (exclusive lock) must not run
// at the same time, or it deletes what they are about to use. Each command
// refuses while a prune holds the repository, and works when it does not.
func TestBackupRestoreCheckRespectPruneLock(t *testing.T) {
	ctx := context.Background()
	old := cliLockWait
	cliLockWait = 0
	t.Cleanup(func() { cliLockWait = old })
	repoDir, _ := cliRepo(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoArgs := []string{"--repo", repoDir, "--password", "pw"}
	commands := map[string]func() error{
		"backup": func() error {
			_, err := captureStdout(t, func() error { return cmdBackup(ctx, append(append([]string(nil), repoArgs...), src)) })
			return err
		},
		"restore": func() error {
			target := t.TempDir()
			_, err := captureStdout(t, func() error {
				return cmdRestore(ctx, append(append([]string(nil), repoArgs...), "--target", target, "latest"))
			})
			return err
		},
		"check": func() error {
			_, err := captureStdout(t, func() error { return cmdCheck(ctx, repoArgs) })
			return err
		},
	}

	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	lock, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, run := range commands {
		if err := run(); !errors.Is(err, repo.ErrLocked) {
			t.Errorf("%s while a prune holds the repository: %v, want ErrLocked", name, err)
		}
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"backup", "restore", "check"} {
		if err := commands[name](); err != nil {
			t.Errorf("%s with the repository free: %v", name, err)
		}
	}
}

// noLockWrites is storage this client may read but not write locks to (a
// read-only share, key or disk).
type noLockWrites struct{ *backend.Local }

func (n noLockWrites) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "locks/") {
		return errors.New("permission denied")
	}
	return n.Local.Save(ctx, name, data)
}

// Restore and check still work from storage they may only read, with a
// warning; a backup does not. A prune's lock still stops all of them.
func TestReadOnlyStorageRestoresWithoutLock(t *testing.T) {
	ctx := context.Background()
	old, oldWarn := cliLockWait, cliWarn
	cliLockWait = 0
	var warn bytes.Buffer
	cliWarn = &warn
	t.Cleanup(func() { cliLockWait, cliWarn = old, oldWarn })
	repoDir, _ := cliRepo(t)
	local, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, noLockWrites{local}, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rf := &repoFlags{}

	unlock, err := lockShared(ctx, rf, r, true)
	if err != nil {
		t.Fatalf("read-only work on read-only storage: %v", err)
	}
	unlock()
	if !strings.Contains(warn.String(), "no repository lock could be written") {
		t.Errorf("no warning: %q", warn.String())
	}
	if _, err := lockShared(ctx, rf, r, false); !errors.Is(err, repo.ErrLockNotWritten) {
		t.Errorf("a backup without a lock: %v, want ErrLockNotWritten", err)
	}

	// A prune (written by another client) holds the repository.
	w, err := repo.Open(ctx, local, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	l, err := w.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	if _, err := lockShared(ctx, rf, r, true); !errors.Is(err, repo.ErrLocked) {
		t.Errorf("read-only work while a prune runs: %v, want ErrLocked", err)
	}
}

// So do the commands for images, whole systems, guest files and databases:
// a prune while they work would delete what they reuse or still read.
func TestOtherCommandsRespectPruneLock(t *testing.T) {
	ctx := context.Background()
	old := cliLockWait
	cliLockWait = 0
	t.Cleanup(func() { cliLockWait = old })
	repoDir, _ := cliRepo(t)
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	lock, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	args := func(rest ...string) []string { return append([]string{"--repo", repoDir, "--password", "pw"}, rest...) }
	out := t.TempDir()
	for name, run := range map[string]func() error{
		"image-backup":  func() error { return cmdImageBackup(ctx, args("--disk", "9999")) },
		"image-extract": func() error { return cmdImageExtract(ctx, args("--partition", "1", "--target", out, "latest", `\x`)) },
		"system-backup": func() error { return cmdSystemBackup(ctx, args()) },
		"system-restore": func() error {
			return cmdSystemRestore(ctx, args("--target", filepath.Join(out, "no-disk"), "--yes-erase-target", "latest"))
		},
		"pve extract": func() error {
			return cmdPVEFiles(ctx, "extract", args("--vmid", "100", "--target", out, "latest", "/x"))
		},
		"sql restore":   func() error { return cmdSQL(ctx, append([]string{"restore"}, args("--db", "x", "latest")...)) },
		"mysql restore": func() error { return cmdMySQL(ctx, append([]string{"restore"}, args("--db", "x", "latest")...)) },
		"pg restore":    func() error { return cmdPG(ctx, append([]string{"restore"}, args("--db", "x", "latest")...)) },
	} {
		if err := run(); !errors.Is(err, repo.ErrLocked) {
			t.Errorf("%s while a prune holds the repository: %v, want ErrLocked", name, err)
		}
	}
}

// Of the notes of a MySQL backup only the ones about the binary log settings
// do not fail the command.
func TestMySQLHints(t *testing.T) {
	for p, hint := range map[string]bool{
		"point-in-time recovery is not possible: the binary log is off (add log_bin)": true,
		"the binary log format is MIXED: point-in-time restores replay statements":    true,
		"database shop: mysqldump: exit status 2":                                     false,
		"binary logs between a and b are missing":                                     false,
	} {
		if mysqldb.IsHint(p) != hint {
			t.Errorf("%q: hint = %v", p, !hint)
		}
	}
}

// A backup saved with warnings (a VM that failed is one) is no success.
func TestPrintWarnings(t *testing.T) {
	for _, c := range []struct {
		w    []string
		fail bool
	}{{nil, false}, {[]string{"vm1: could not be read"}, true}} {
		out, err := captureStdout(t, func() error { return printWarnings(c.w) })
		if (err != nil) != c.fail {
			t.Errorf("%q: %v", c.w, err)
		}
		if c.fail && !strings.Contains(out, c.w[0]) {
			t.Errorf("not printed: %q", out)
		}
	}
}
