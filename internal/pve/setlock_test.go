package pve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/leftover"
)

// The lock command is in the ledger before it runs and is not cut off by a
// cancelled run; a refused one leaves only the record of an earlier run.
func TestLockIsRecordedBeforeItIsSet(t *testing.T) {
	oldDir, oldCmd := ConfigDir, command
	defer func() { ConfigDir, command = oldDir, oldCmd; leftover.Close() }()
	ConfigDir = t.TempDir()
	dir := filepath.Join(ConfigDir, "qemu-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "100.conf")
	g := Guest{VMID: 100, Type: "qemu"}
	for _, c := range []struct {
		name        string
		err         error
		locked      bool
		known, left bool
	}{
		{"set", nil, true, false, true},
		{"of vzdump", errors.New("VM is locked (backup)"), true, false, false},
		{"of vzdump, old record", errors.New("VM is locked (backup)"), true, true, true},
		{"time limit, set", errors.New("signal: killed"), true, false, true},
		{"time limit, not set", errors.New("signal: killed"), false, false, false},
	} {
		for how, lock := range map[string]func(context.Context, Guest) error{"stopped": lockGuest, "running": lockRunning} {
			leftover.Open(filepath.Join(t.TempDir(), "leftovers.json"))
			if c.known {
				leftover.Add(context.Background(), lockItem(g))
			}
			text := "memory: 512\n"
			if c.locked {
				text += "lock: backup\n"
			}
			if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			command = func(c context.Context, _ string, _ ...string) ([]byte, error) {
				cancel()
				if c.Err() != nil {
					t.Error("the lock command ends with the run")
				}
				if _, ok := c.Deadline(); !ok || len(leftover.List()) != 1 {
					t.Errorf("no time limit, or not in the ledger: %v", leftover.List())
				}
				return nil, nil
			}
			inner := command
			command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				_, _ = inner(ctx, name, args...)
				return nil, c.err
			}
			if err := lock(ctx, g); (err == nil) != (c.err == nil) || (len(leftover.List()) == 1) != c.left {
				t.Errorf("%s, %s: %v, ledger %v", c.name, how, err, leftover.List())
			}
			cancel()
		}
	}
}
