package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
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
