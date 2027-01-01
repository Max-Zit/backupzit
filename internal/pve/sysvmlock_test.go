package pve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/vmlock"
)

// The VM of a system restore is locked until its disk is written; a VM that
// cannot be used is handed back free, or it could not be destroyed.
func TestSystemVMIsLockedWhileItIsWritten(t *testing.T) {
	dir, _ := idEnv(t, "105")
	leftover.Open(filepath.Join(t.TempDir(), "leftovers.json"))
	defer leftover.Close()
	conf := filepath.Join(dir, "105.conf")
	noPath := false
	var made, finished []string
	cmd := command
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		b, _ := os.ReadFile(conf)
		switch {
		case name == "qm" && args[0] == "create":
			made = args
			return nil, os.WriteFile(conf, []byte("scsi0: local:105/vm-105-disk-0.raw,size=1G\n"), 0o600)
		case name == "qm" && args[0] == "set" && args[2] == "--description":
			finished = args
			return nil, nil
		case name == "qm" && args[0] == "set":
			return nil, os.WriteFile(conf, append([]byte("lock: backup\n"), b...), 0o600)
		case name == "qm" && args[0] == "unlock":
			return nil, os.WriteFile(conf, []byte(strings.TrimPrefix(string(b), "lock: backup\n")), 0o600)
		case name == "qm" && args[0] == "config":
			return b, nil
		case name == "pvesm" && args[0] == "path" && noPath:
			return nil, errors.New("storage offline")
		}
		return cmd(ctx, name, args...)
	}
	free := func() bool {
		unlock, ok := vmlock.TryLock(vmLockKey(105))
		if ok {
			unlock()
		}
		return ok && configLock(confOf(t, dir, 105)) == "" && len(leftover.List()) == 0
	}
	id, _, release, err := CreateSystemVM(context.Background(), SystemVMOptions{Storage: "local", DiskSize: 1 << 20})
	if !strings.Contains(strings.Join(made, " "), "--description "+systemVMUnfinished) {
		t.Errorf("created as %q", made)
	}
	if err != nil || id != 105 || configLock(confOf(t, dir, 105)) != "backup" || len(leftover.List()) != 1 {
		t.Fatalf("%d %v, ledger %v:\n%s", id, err, leftover.List(), confOf(t, dir, 105))
	}
	if _, ok := vmlock.TryLock(vmLockKey(105)); ok {
		t.Error("a backup would not wait for the VM")
	}
	release()
	release()
	if !free() {
		t.Error("not free after the release")
	}
	if err := FinishSystemVM(context.Background(), 105); err != nil || len(finished) != 4 || strings.Contains(finished[3], "not finished") {
		t.Errorf("at the end: %q %v", finished, err)
	}
	noPath = true
	if id, _, _, err := CreateSystemVM(context.Background(), SystemVMOptions{Storage: "local"}); err == nil || id != 105 || !free() {
		t.Errorf("after an error: %d %v", id, err)
	}
}
