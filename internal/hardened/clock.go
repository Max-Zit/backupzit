package hardened

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The computer's clock decides when the protection of a file ends, but it is
// not under this service's control: a wrong or hostile time server can set it
// years ahead, and every deleted file would be gone for good at once. So the
// store keeps a time of its own that only moves with the time that really
// passes while the service runs, and files are removed only when BOTH say that
// their protection has ended. A short gap at the start of the service (a
// restart, an update) is taken from the clock; after a longer one the store's
// time stays behind by it, and deleted files are kept that much longer. The
// administrator can check the clock and accept it ("backupzit-repo clock
// --accept").

const (
	// maxStartGap is the longest pause of the service that is believed.
	maxStartGap = 24 * time.Hour
	// clockSaveEvery is how often the store's time is written down.
	clockSaveEvery = 10 * time.Minute
)

type storeClock struct {
	path  string
	mono  func() time.Duration // time that really passed, from any start
	at    time.Time            // the store's time at mono value seen
	seen  time.Duration
	saved time.Time
	file  os.FileInfo // the file as last read or written
}

func monotonic() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

func clockFile(p string) os.FileInfo {
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	return fi
}

// sameClockFile tells whether nobody wrote the file in between. Every write
// makes a new file, so this holds also for two within one tick of the file
// system's clock.
func sameClockFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func readClock(p string) (time.Time, bool) {
	f, err := openRegular(p)
	if err != nil {
		return time.Time{}, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

// startClockLocked begins with the time written down last.
func (s *Store) startClockLocked() {
	c := &s.clock
	wall := s.now()
	c.seen, c.at = c.mono(), wall
	if last, ok := readClock(c.path); ok {
		if gap := wall.Sub(last); gap < 0 || gap > maxStartGap {
			c.at = last
		}
	}
	c.file = clockFile(c.path)
	c.saved = time.Time{}
}

// ownTimeLocked is the store's time now.
func (s *Store) ownTimeLocked() time.Time {
	c := &s.clock
	if file := clockFile(c.path); !sameClockFile(file, c.file) { // "clock --accept" while the service runs
		if t, ok := readClock(c.path); ok {
			c.at, c.seen = t, c.mono()
		}
		c.file = file
	}
	m := c.mono()
	if d := m - c.seen; d > 0 {
		c.at = c.at.Add(d)
	}
	c.seen = m
	return c.at
}

// saveClockLocked writes the store's time down, at most every clockSaveEvery.
func (s *Store) saveClockLocked(force bool) error {
	c := &s.clock
	own := s.ownTimeLocked()
	if !force && !c.saved.IsZero() && own.Sub(c.saved) < clockSaveEvery {
		return nil
	}
	if err := writeFileIn(filepath.Dir(c.path), false, filepath.Base(c.path), []byte(strconv.FormatInt(own.Unix(), 10)+"\n"), 0o600); err != nil {
		return err
	}
	c.file, c.saved = clockFile(c.path), own
	return nil
}

// endedLocked tells whether a protection until t has ended.
func (s *Store) endedLocked(t time.Time) bool {
	return !s.now().Before(t) && !s.ownTimeLocked().Before(t)
}

// fromNowLocked is the start of a new protection: the later of the two times,
// so that a clock set back does not shorten it.
func (s *Store) fromNowLocked() time.Time {
	now := s.now()
	if own := s.ownTimeLocked(); own.After(now) {
		return own
	}
	return now
}

// ClockAhead is how far the computer's clock is ahead of the store's own time;
// deleted files are kept that much longer.
func (s *Store) ClockAhead() time.Duration { return max(s.clockOffset(), 0) }

// ClockBehind is how far the computer's clock is behind the store's own time: it
// was ahead before (at the first start, say) and has been corrected, or it was
// set back. New files are protected that much longer.
func (s *Store) ClockBehind() time.Duration { return max(-s.clockOffset(), 0) }

// clockOffset is the computer's clock less the store's own time.
func (s *Store) clockOffset() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Sub(s.ownTimeLocked())
}

// SaveClock writes the store's time down (when the service ends).
func (s *Store) SaveClock() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveClockLocked(true)
}

// AcceptClock makes the computer's clock the store's time again.
func (s *Store) AcceptClock() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock.at, s.clock.seen, s.clock.file = s.now(), s.clock.mono(), clockFile(s.clock.path)
	return s.saveClockLocked(true)
}

func clockPath(root string) string { return filepath.Join(root, metaDir, "clock") }
