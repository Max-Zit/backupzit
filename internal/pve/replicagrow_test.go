package pve

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Proxmox VE changes the file system of a stopped container when it grows its
// volume: the replica says before that it holds no whole backup any more, and
// every block is compared. A VM's disk only gets longer.
func TestGrownContainerIsComparedWhole(t *testing.T) {
	for _, typ := range []string{"lxc", "qemu"} {
		sn := replicaBackup(2 << 30)
		prev := replicaBackup(1 << 30)
		prev.ID = repo.Hash([]byte("monday"))
		n := newReplicaNode(t, " "+replicaState(prev.ID.String(), time.Now().Add(-time.Hour)))
		tool := guestTool(typ)
		key := "scsi0"
		if typ == "lxc" {
			key = "rootfs"
			dir := filepath.Join(ConfigDir, "nodes", LocalNode(), "lxc")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			c := strings.Replace(n.read(), "scsi0", "rootfs", 1)
			if err := os.Remove(n.conf); err != nil {
				t.Fatal(err)
			}
			n.conf = filepath.Join(dir, "9100.conf")
			n.write(t, c)
		}
		for _, s := range []*repo.Snapshot{sn, prev} {
			s.Guests[0].Type, s.Guests[0].Disks[0].Key = typ, key
		}
		marked := false
		var logged []string
		cmd := command
		command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "/cluster/resources") {
				return []byte(fmt.Sprintf(`[{"vmid":9100,"type":%q,"node":%q,"status":"stopped"}]`, typ, LocalNode())), nil
			}
			if name == tool && args[0] == "resize" {
				marked = strings.Contains(n.read(), unfinishedMark)
				return nil, nil
			}
			if name == tool {
				name = "qm"
			}
			return cmd(ctx, name, args...)
		}
		res, err := Replicate(context.Background(), nil, sn, ReplicaOptions{VMID: 100, ReplicaVMID: 9100, Prev: prev, Log: func(m string, _ ...any) { logged = append(logged, m) }})
		if err == nil || !strings.Contains(err.Error(), "storage offline") {
			t.Fatalf("%s: %v", typ, err)
		}
		whole := strings.Contains(strings.Join(res.Notes, "\n"), "all blocks were compared")
		if want := typ == "lxc"; marked != want || whole != want {
			t.Errorf("%s: marked before the resize %v, compared whole %v (%v, %v)", typ, marked, whole, res.Notes, logged)
		}
	}
}
