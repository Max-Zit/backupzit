package pve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/vmlock"
)

// An instant VM that was deleted or moved before is at its end, but only when
// Proxmox VE itself says so.
func TestInstantGoneOrMoved(t *testing.T) {
	oldDir, oldCmd, oldImages, oldRun, oldLocks := ConfigDir, command, instantDir, InstantRunDir, vmlock.Dir
	defer func() {
		ConfigDir, command, instantDir, InstantRunDir, vmlock.Dir = oldDir, oldCmd, oldImages, oldRun, oldLocks
	}()
	ConfigDir, vmlock.Dir, instantDir, InstantRunDir = t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	dir := filepath.Join(ConfigDir, "nodes", "n1", "qemu-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	guests, listErr := `[]`, error(nil)
	var deleted bool
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		c := name + " " + strings.Join(args, " ")
		deleted = deleted || strings.HasPrefix(c, "qm destroy") || strings.HasPrefix(c, "qm stop")
		if strings.HasPrefix(c, "pvesh get /cluster/resources") {
			return []byte(guests), listErr
		}
		return nil, nil
	}
	conf := func(vmid int, s string) {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(vmid)+".conf"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := InstantDiscard(ctx, 105, InstantOf{}); !errors.Is(err, ErrInstantGone) {
		t.Errorf("deleted by hand: %v", err)
	}
	// Proxmox VE does not answer, or still knows the guest.
	listErr = errors.New("ipcc_send_rec failed")
	if err := InstantDiscard(ctx, 105, InstantOf{}); err == nil || errors.Is(err, ErrInstantGone) {
		t.Errorf("no answer: %v", err)
	}
	guests, listErr = `[{"vmid":105,"type":"qemu","node":"n2"}]`, nil
	if err := InstantDiscard(ctx, 105, InstantOf{}); err == nil || errors.Is(err, ErrInstantGone) {
		t.Errorf("still there: %v", err)
	}
	conf(106, "scsi0: local:106/vm-106-disk-0.raw,size=1G\n")
	if err := InstantDiscard(ctx, 106, InstantOf{}); !errors.Is(err, ErrInstantMoved) {
		t.Errorf("discard of a moved VM: %v", err)
	}
	if _, err := InstantFinish(ctx, 106, InstantOf{}, "local", nil); !errors.Is(err, ErrInstantMoved) {
		t.Errorf("finish of a moved VM: %v", err)
	}
	// A disk that was copied but not deleted still needs the backup.
	conf(107, "scsi0: local:107/vm-107-disk-0.raw\nunused0: backupzit-instant:107/vm-107-disk-0.qcow2\n")
	if _, err := InstantFinish(ctx, 107, InstantOf{}, "local", nil); err == nil || errors.Is(err, ErrInstantMoved) {
		t.Errorf("finish with a disk left: %v", err)
	}
	if deleted {
		t.Error("a VM was stopped or deleted")
	}
}
