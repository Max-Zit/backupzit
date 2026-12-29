package hardened

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setClock gives the store a clock whose time really passes.
func (s *Store) setClock(now func() time.Time) {
	base := now()
	s.now = now
	s.clock.mono = func() time.Duration { return now().Sub(base) }
	s.startClockLocked()
}

// A clock set years ahead does not end the protection: files are only hidden
// until the time has really passed or the administrator accepts the clock.
func TestClockSetAhead(t *testing.T) {
	old := setImmutableAttr
	setImmutableAttr = func(string, bool) error { return nil }
	defer func() { setImmutableAttr = old }()
	root := t.TempDir()
	wall, real := time.Now(), time.Duration(0)
	open := func() *Store {
		s, err := OpenStore(root, 10)
		if err != nil {
			t.Fatal(err)
		}
		s.now, s.clock.mono = func() time.Time { return wall }, func() time.Duration { return real }
		s.startClockLocked()
		return s
	}
	pass := func(d time.Duration) { wall, real = wall.Add(d), real+d }
	s := open()
	save := func(n string) {
		t.Helper()
		if err := s.Save(n, strings.NewReader(n)); err != nil {
			t.Fatal(err)
		}
	}
	there := func(n string) bool { _, err := os.Stat(s.path(n)); return err == nil }
	sweep := func() {
		t.Helper()
		if _, err := s.Sweep(); err != nil {
			t.Fatal(err)
		}
	}
	save("r/data/a")
	save("r/data/b")
	pass(24 * time.Hour)
	sweep()
	if err := s.Remove("r/data/a"); err != nil {
		t.Fatal(err)
	}

	wall = wall.AddDate(5, 0, 0) // a hostile time server
	sweep()
	if err := s.Remove("r/data/b"); err != nil {
		t.Fatal(err)
	}
	if !there("r/data/a") || !there("r/data/b") {
		t.Fatal("deleted for good although one day has passed")
	}
	if d := s.ClockAhead(); d < 4*365*24*time.Hour {
		t.Errorf("ahead by %s", d)
	}
	s = open() // a restart does not help either
	sweep()
	if !there("r/data/a") {
		t.Fatal("deleted for good after a restart")
	}
	pass(9 * 24 * time.Hour) // the day of the backup and one extra belong to the period
	sweep()
	if !there("r/data/a") {
		t.Fatal("deleted a day early")
	}
	pass(25 * time.Hour)
	sweep()
	if there("r/data/a") || there("r/data/b") {
		t.Error("still there although the period really passed")
	}

	// A clock set back does not shorten a new protection.
	wall = wall.AddDate(-20, 0, 0)
	save("r/data/c")
	fi, err := os.Stat(s.path("r/data/c"))
	if err != nil {
		t.Fatal(err)
	}
	wall = fi.ModTime().Add(-9 * 24 * time.Hour)
	if s.endedLocked(fi.ModTime()) {
		t.Error("the protection of a file written with the clock set back has ended")
	}

	// Switched off for a month: kept longer, until the clock is accepted (here
	// by another process, as the command does).
	s = open()
	if err := s.AcceptClock(); err != nil {
		t.Fatal(err)
	}
	save("r/data/d")
	if err := s.Remove("r/data/d"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveClock(); err != nil {
		t.Fatal(err)
	}
	wall = wall.AddDate(0, 1, 0)
	s = open()
	sweep()
	if !there("r/data/d") {
		t.Fatal("a month's gap was believed")
	}
	other := open()
	if err := other.AcceptClock(); err != nil {
		t.Fatal(err)
	}
	sweep()
	if there("r/data/d") {
		t.Error("still there after the clock was accepted")
	}
}

// On a full disk the time cannot be written down; what may go must go all the
// same, or the disk stays full.
func TestSweepWithoutClockFile(t *testing.T) {
	old := setImmutableAttr
	setImmutableAttr = func(string, bool) error { return nil }
	defer func() { setImmutableAttr = old }()
	s, err := OpenStore(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.setClock(func() time.Time { return now })
	if err := s.Save("r/data/a", strings.NewReader("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("r/data/a"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(72 * time.Hour)
	if err := os.MkdirAll(filepath.Join(s.clock.path, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := s.Sweep()
	if n != 1 || err == nil {
		t.Errorf("%d files removed, error %v; want 1 and the error", n, err)
	}
}
