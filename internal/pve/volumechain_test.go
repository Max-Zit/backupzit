package pve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// On a storage with "snapshots as volume chains" the snapshot is a file of its
// own beside the disk; qemu-nbd finds no snapshot inside the disk, and running
// VMs could not be backed up.
func TestVolumeChainSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("qemu-nbd paths of a Proxmox VE node")
	}
	const vol, snap = "100/vm-100-disk-0.qcow2", "backupzit_1"
	dir := t.TempDir()
	disk := filepath.Join(dir, "vm-100-disk-0.qcow2")
	old := command
	t.Cleanup(func() { command = old })
	open := func() string {
		nbd := ""
		command = func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch {
			case name == "pvesm":
				return []byte(disk + "\n"), nil
			case name == "qemu-nbd" && args[0] != "--help":
				nbd = strings.Join(args, " ")
				return nil, errors.New("stop here")
			}
			return nil, nil
		}
		_, _ = openSnapshot(context.Background(), storage{ID: "d", Type: "dir"}, vol, "d:"+vol, snap)
		return nbd
	}
	if _, err := os.Stat("/sys/block/nbd0"); err != nil {
		if got := chainSnapshot(disk, snap); got != "" {
			t.Errorf("without a file of its own: %q", got)
		}
	} else if got := open(); !strings.Contains(got, "--load-snapshot "+snap) || !strings.Contains(got, disk) {
		t.Errorf("internal snapshot: %q", got)
	}
	own := filepath.Join(dir, "snap-"+snap+"-vm-100-disk-0.qcow2")
	if err := os.WriteFile(own, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := chainSnapshot(disk, snap); got != own {
		t.Errorf("snapshot file %q, want %q", got, own)
	}
	if _, err := os.Stat("/sys/block/nbd0"); err == nil {
		if got := open(); strings.Contains(got, "--load-snapshot") || !strings.Contains(got, own) {
			t.Errorf("volume chain: %q", got)
		}
	}
}
