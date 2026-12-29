package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/hardened"
)

// The log and "clock" report a clock that differs in either direction.
func TestClockReported(t *testing.T) {
	for name, c := range map[string]struct {
		last  time.Duration // the store's time, from now
		state string
		warn  string
	}{
		"ahead":      {-30 * 24 * time.Hour, "is ahead of the service", "is ahead of"},
		"behind":     {5 * 365 * 24 * time.Hour, "is behind the service", "is behind"},
		"few hours":  {3 * time.Hour, "is behind the service", ""},
		"in between": {10 * time.Minute, "agrees", ""},
	} {
		data := t.TempDir()
		meta := filepath.Join(data, ".backupzit")
		if err := os.Mkdir(meta, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(meta, "clock"), []byte(strconv.FormatInt(time.Now().Add(c.last).Unix(), 10)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := hardened.OpenStore(data, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := clockState(s); !strings.Contains(got, c.state) {
			t.Errorf("%s: %q", name, got)
		}
		if msg, _ := clockWarning(s); (msg == "") != (c.warn == "") || !strings.Contains(msg, c.warn) {
			t.Errorf("%s: warning %q", name, msg)
		}
		if err := cmdClock([]string{"--data", data, "--accept"}); err != nil {
			t.Fatal(err)
		}
		if s, err = hardened.OpenStore(data, 1); err != nil {
			t.Fatal(err)
		}
		if got := clockState(s); !strings.Contains(got, "agrees") {
			t.Errorf("%s: after accepting: %q", name, got)
		}
	}
}
