package sysbackup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// dracut of the restored system runs without a terminal: in a session of its own
// and without /dev/tty.
func TestInitramfsHasNoTerminal(t *testing.T) {
	old := command
	defer func() { command = old }()
	mnt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mnt, "usr/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mnt, "usr/bin/dracut"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	var ran []string
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append([]string{name}, args...)
		return nil, nil
	}
	j := &restoreJob{ctx: context.Background(), mnt: mnt, res: &RestoreResult{}}
	j.rebuildInitramfs()
	if len(ran) < 3 || !slices.Equal(ran[:3], []string{"setsid", "--wait", "unshare"}) {
		t.Errorf("started as %q", ran)
	}
	if strings.Contains(initramfsScript, "tty") {
		t.Error("the script gives dracut a terminal")
	}
}
