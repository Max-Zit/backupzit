package stagedir

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestClean(t *testing.T) {
	parent, now := t.TempDir(), time.Now()
	n := 0
	folder := func(prefix string, age time.Duration, files map[string]string) string {
		n++
		p := filepath.Join(parent, fmt.Sprintf("%s%d", prefix, now.Add(-age).UnixNano()+int64(n)))
		if err := os.MkdirAll(filepath.Join(p, "cluster"), 0o700); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-age)
		for f, c := range files {
			if err := os.WriteFile(filepath.Join(p, f), []byte(c), 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(filepath.Join(p, f), at, at)
		}
		_ = os.Chtimes(filepath.Join(p, "cluster"), at, at)
		_ = os.Chtimes(p, at, at)
		return p
	}
	day := 24 * time.Hour
	locked := map[string]string{LockName: "", "dump.sql": "x"}
	plain := map[string]string{"dump.sql": "x"}
	me := fmt.Sprintf("%d\n/data\n", os.Getpid())
	gone := []string{
		folder("stage-", 3*day, locked),
		folder("stage-", 8*day, plain),
		folder("stage-", 3*day, map[string]string{LockName: "", "cluster/postmaster.pid": "99999999\n/data\n"}),
	}
	stay := []string{
		folder("stage-", day, locked),
		folder("stage-", 3*day, plain),
		folder("stage-", 3*day, map[string]string{LockName: "", "cluster/postmaster.pid": me}),
		folder("stage-", 8*day, map[string]string{"cluster/postmaster.pid": me}),
		folder("stage-", 8*day, map[string]string{"cluster/postmaster.pid": "?"}),
		folder("restore-", 9*day, plain),
		folder("xstage-", 9*day, plain),
	}
	changed := folder("stage-", 8*day, plain)
	if err := os.WriteFile(filepath.Join(changed, "dump.sql"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	stay = append(stay, changed)
	// A run that works for days holds its lock.
	held := folder("stage-", 3*day, plain)
	done, err := Hold(held)
	if err != nil {
		t.Fatal(err)
	}
	stay = append(stay, held)
	if runtime.GOOS == "linux" {
		used := folder("stage-", 8*day, plain)
		f, err := os.Open(filepath.Join(used, "dump.sql"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		stay = append(stay, used)
	}
	// Links: one in place of a folder, and ones in folders that go.
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, fmt.Sprintf("stage-%d", now.Add(-9*day).UnixNano()))
	if os.Symlink(outside, link) == nil {
		_ = os.Symlink(outside, filepath.Join(gone[0], "out"))
		badLock := folder("stage-", 9*day, nil)
		_ = os.Symlink(keep, filepath.Join(badLock, LockName))
		stay = append(stay, link, badLock)
	}
	stay = append(stay, keep)

	name := Name("stage-")
	if got := clean(parent, name, now); len(got) != len(gone) {
		t.Errorf("removed %q, want %q", got, gone)
	}
	for _, p := range gone {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was left", p)
		}
	}
	for _, p := range stay {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed", p)
		}
	}
	done()
	if _, err := os.Lstat(held); err == nil {
		t.Error("the run's own folder was left")
	}
}
