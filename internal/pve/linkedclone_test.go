package pve

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The disks of a linked clone are named after their template too
// (base-100-disk-0/vm-101-disk-0); only the last part is the dataset or
// image. With the whole name no such guest on ZFS or Ceph could be backed up.
func TestLinkedCloneVolumes(t *testing.T) {
	const vol, snap = "base-100-disk-0/vm-101-disk-0", "backupzit_1"
	zfs := storage{ID: "z", Type: "zfspool", Props: map[string]string{"pool": "rpool/data"}}
	rbd := storage{ID: "c", Type: "rbd", Props: map[string]string{"pool": "ceph", "namespace": "ns"}}
	old := command
	t.Cleanup(func() { command = old })
	run := func(f func(context.Context) error) []string {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var cmds []string
		command = func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if name == "udevadm" {
				cancel() // the device of the test never appears
			}
			return []byte("/dev/rbd0\n"), nil
		}
		_ = f(ctx)
		return cmds
	}
	for _, c := range []struct {
		name, want string
		f          func(context.Context) error
	}{
		{"zfs snapshot", "zfs set snapdev=visible rpool/data/vm-101-disk-0",
			func(ctx context.Context) error { _, err := openSnapshot(ctx, zfs, vol, "z:"+vol, snap); return err }},
		{"rbd snapshot", "rbd map --read-only ceph/ns/vm-101-disk-0@" + snap,
			func(ctx context.Context) error { _, err := openSnapshot(ctx, rbd, vol, "c:"+vol, snap); return err }},
		{"rbd stopped", "rbd map --read-only ceph/ns/vm-101-disk-0",
			func(ctx context.Context) error { _, err := openLive(ctx, rbd, vol, "c:"+vol); return err }},
		{"rbd write", "rbd map ceph/ns/vm-101-disk-0",
			func(ctx context.Context) error { _, _, err := volumeDevice(ctx, rbd, "c:"+vol); return err }},
	} {
		if cmds := run(c.f); !slices.Contains(cmds, c.want) {
			t.Errorf("%s: %q, want %q", c.name, cmds, c.want)
		}
	}
}
