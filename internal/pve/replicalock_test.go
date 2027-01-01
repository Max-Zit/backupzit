package pve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
)

// replicaNode is a node with replica 9100 of guest 100. The commands that
// Proxmox VE would refuse for a locked guest are refused here too.
type replicaNode struct {
	conf    string // file
	status  string // of qm status
	starts  int
	onPath  func() // before the first disk is written
	resized bool
}

func newReplicaNode(t *testing.T, state string) *replicaNode {
	t.Helper()
	oldDir, oldCmd, oldLocks := ConfigDir, command, vmlock.Dir
	t.Cleanup(func() { ConfigDir, command, vmlock.Dir = oldDir, oldCmd, oldLocks; leftover.Close() })
	ConfigDir, vmlock.Dir = t.TempDir(), t.TempDir()
	leftover.Open(filepath.Join(t.TempDir(), "leftovers.json"))
	if err := os.WriteFile(filepath.Join(ConfigDir, "storage.cfg"), []byte("lvmthin: local-lvm\n\tthinpool data\n\tvgname pve\n\tcontent rootdir,images\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// One folder, seen under the node's own name too.
	dir := filepath.Join(ConfigDir, "nodes", LocalNode(), "qemu-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	n := &replicaNode{conf: filepath.Join(dir, "9100.conf"), status: "stopped", onPath: func() {}}
	n.write(t, "description: "+replicaMarker(100)+" (web)."+state+"\nscsi0: local-lvm:vm-9100-disk-0,size=1G\n")
	edit := func(f func(string) string) error { return os.WriteFile(n.conf, []byte(f(n.read())), 0o600) }
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmd := name + " " + strings.Join(args, " ")
		locked := configLock(n.read()) != ""
		switch {
		case strings.Contains(cmd, "/cluster/resources"): // lags: still stopped
			return []byte(`[{"vmid":9100,"name":"web-replica","type":"qemu","node":"` + LocalNode() + `","status":"stopped"}]`), nil
		case strings.Contains(cmd, "/tasks"):
			return []byte("[]"), nil
		case name == "qm" && args[0] == "status":
			return []byte("status: " + n.status + "\n"), nil
		case name == "qm" && args[0] == "unlock":
			return nil, edit(func(c string) string { return strings.Replace(c, "lock: backup\n", "", 1) })
		case name == "qm" && locked:
			return nil, errors.New("VM is locked (backup)")
		case name == "qm" && args[0] == "set":
			return nil, edit(func(c string) string { return c + "lock: backup\n" })
		case name == "qm" && args[0] == "resize":
			n.resized = true
			return nil, nil
		case name == "qm" && args[0] == "start":
			n.starts++
			return nil, nil
		case name == "pvesm" && args[0] == "path":
			n.onPath()
			return nil, errors.New("storage offline")
		}
		return nil, nil
	}
	return n
}

func (n *replicaNode) read() string { b, _ := os.ReadFile(n.conf); return string(b) }

func (n *replicaNode) write(t *testing.T, c string) {
	t.Helper()
	if err := os.WriteFile(n.conf, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replicaBackup(size uint64) *repo.Snapshot {
	return &repo.Snapshot{ID: repo.Hash([]byte("tuesday")), Images: []repo.DiskImage{{Size: size}},
		Guests: []repo.Guest{{Platform: "proxmox", Type: "qemu", VMID: 100, Name: "web", Disks: []repo.GuestDisk{{Key: "scsi0", Size: size, Image: 0}}}}}
}

// While the disks of a replica are written it has Proxmox VE's backup lock, a
// start from the console says why it does not run, and a failure gives the lock
// back. Afterwards a start needs a word that the update was not finished.
func TestReplicaIsLockedWhileItIsWritten(t *testing.T) {
	n := newReplicaNode(t, " "+replicaState("abc123", time.Now().Add(-time.Hour)))
	wrote := false
	n.onPath = func() {
		wrote = true
		if c := n.read(); configLock(c) != "backup" || !strings.Contains(c, unfinishedMark) {
			t.Errorf("configuration while the disks are written:\n%s", c)
		}
		if _, err := StartReplica(context.Background(), 9100, 100, ReplicaStart{Confirmed: true}); err == nil || !strings.Contains(err.Error(), "being updated") {
			t.Errorf("start during the update: %v", err)
		}
		if l := leftover.List(); len(l) != 1 || l[0].Kind != leftover.KindLock {
			t.Errorf("the janitor would not know the lock: %v", l)
		}
	}
	if _, err := Replicate(context.Background(), nil, replicaBackup(2<<30), ReplicaOptions{VMID: 100, ReplicaVMID: 9100}); err == nil || !strings.Contains(err.Error(), "storage offline") {
		t.Fatalf("update: %v", err)
	}
	if !wrote || !n.resized || configLock(n.read()) != "" || n.starts != 0 || len(leftover.List()) != 0 {
		t.Fatalf("wrote %v, grown %v, starts %d, ledger %v:\n%s", wrote, n.resized, n.starts, leftover.List(), n.read())
	}
	if _, err := StartReplica(context.Background(), 9100, 100, ReplicaStart{Ask: true}); err == nil || !strings.Contains(err.Error(), "two backups") || n.starts != 0 {
		t.Errorf("start after an unfinished update: %v", err)
	}
	// Confirmed, or asked for by a console that cannot ask: with a warning.
	for _, o := range []ReplicaStart{{Ask: true, Confirmed: true}, {}} {
		if w, err := StartReplica(context.Background(), 9100, 100, o); err != nil || !strings.Contains(w, "two backups") {
			t.Errorf("%+v: %q %v", o, w, err)
		}
	}
	if n.starts != 2 {
		t.Errorf("starts: %d", n.starts)
	}
}

// A replica that runs although the cluster list still says stopped is not
// touched, and its state stays; so it is when nobody can tell.
func TestReplicaThatRunsIsNotWritten(t *testing.T) {
	for _, status := range []string{"running", "?"} {
		n := newReplicaNode(t, " "+replicaState("abc123", time.Now().Add(-time.Hour)))
		n.status = status
		n.onPath = func() { t.Errorf("%s: the disks were opened", status) }
		if status == "?" {
			cmd := command
			command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "qm" && args[0] == "status" {
					return nil, errors.New("got timeout")
				}
				return cmd(ctx, name, args...)
			}
		}
		before := n.read()
		if _, err := Replicate(context.Background(), nil, replicaBackup(1<<30), ReplicaOptions{VMID: 100, ReplicaVMID: 9100}); err == nil || !strings.Contains(err.Error(), "running") {
			t.Errorf("%s: %v", status, err)
		}
		if n.read() != before {
			t.Errorf("%s: changed to\n%s", status, n.read())
		}
	}
}

// A replica started before says so; one of an older agent without any mark too.
func TestReplicaStartedBefore(t *testing.T) {
	n := newReplicaNode(t, " "+replicaState("abc123", time.Now().Add(-time.Hour)))
	ctx := context.Background()
	if w, err := StartReplica(ctx, 9100, 100, ReplicaStart{Ask: true}); err != nil || w != "" {
		t.Fatal(w, err)
	}
	if _, err := StartReplica(ctx, 9100, 100, ReplicaStart{Ask: true}); err == nil || !strings.Contains(err.Error(), "was started before:") {
		t.Errorf("second start: %v", err)
	}
	// As Proxmox VE writes the notes.
	n.write(t, "#BackupZit replica of guest 100 (web). Updated from the backup of 2027-01-15 08%3A00.\nmemory: 512\n")
	if _, err := StartReplica(ctx, 9100, 100, ReplicaStart{Ask: true}); err == nil || !strings.Contains(err.Error(), "may not hold") {
		t.Errorf("no mark: %v", err)
	}
	c := markReplicaState(markReplicaState(n.read(), unfinishedMark), startedMark)
	if strings.Contains(c, unfinishedMark) || strings.Count(c, startedMark) != 1 || !strings.HasSuffix(strings.Split(c, "\n")[0], startedMark) {
		t.Errorf("marks:\n%s", c)
	}
}
