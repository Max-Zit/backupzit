package mssql

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A run removes the folders interrupted runs left, and nothing else.
func TestOldStagesAreRemoved(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	old := now.Add(-stageAge - time.Hour)
	name := func(prefix string, at time.Time) string { return fmt.Sprintf("%s%d", prefix, at.UnixNano()) }
	folder := func(name string, changed time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Join(p, "000"), 0o755); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(p, "000", "db.bak")
		if err := os.WriteFile(f, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, x := range []string{f, filepath.Dir(f), p} {
			if err := os.Chtimes(x, changed, changed); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	gone := []string{
		folder(name("backupzit-", old), old),
		folder(name("backupzit-restore-", old), old),
		folder(name("backupzit-", old.Add(-time.Hour))+removedSuffix, old),
	}
	stay := []string{
		folder(name("backupzit-", now), old),                        // new
		folder(name("backupzit-", old.Add(time.Second)), now),       // still written
		folder("backupzit-12345", old),                              // other names
		folder("backupzit-mine", old),                               //
		folder(name("mybackupzit-", old), old),                      //
		folder(name("backupzit-", old.Add(2*time.Second))+"x", old), //
	}
	used := folder(name("backupzit-", old.Add(3*time.Second)), old)
	stages[used] = true
	defer delete(stages, used)
	stay = append(stay, used)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, name("backupzit-", old.Add(4*time.Second)))
	if err := os.Symlink(outside, link); err == nil {
		stay = append(stay, link, filepath.Join(outside, "keep"))
	}
	if runtime.GOOS == "windows" {
		p := folder(name("backupzit-", old.Add(5*time.Second)), old)
		f, err := os.Open(filepath.Join(p, "000", "db.bak"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		stay = append(stay, p) // being read
	}

	stage, done, err := newStage(dir, "backupzit-", func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range gone {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was left", filepath.Base(p))
		}
	}
	for _, p := range append(stay, stage) {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed", filepath.Base(p))
		}
	}
	done()
	if _, err := os.Lstat(stage); err == nil || stages[stage] {
		t.Error("the run's own folder was left")
	}
	if !stageRe.MatchString(filepath.Base(stage)) {
		t.Errorf("a later run would not know %s", stage)
	}
}
