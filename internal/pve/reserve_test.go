package pve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmlock"
)

var otherNode = hostRule{why: "the guest was backed up on another node"}

// idEnv is a node without guests whose next free IDs are 105, 106, ...; the
// first one is taken by somebody while the restore runs or was just before.
func idEnv(t *testing.T, nextIDs ...string) (dir string, calls *[]string) {
	t.Helper()
	oldDir, oldCmd, oldLocks, oldWrite, oldInst, oldRun := ConfigDir, command, vmlock.Dir, writeDiskFn, instantDir, InstantRunDir
	t.Cleanup(func() {
		ConfigDir, command, vmlock.Dir, writeDiskFn, instantDir, InstantRunDir = oldDir, oldCmd, oldLocks, oldWrite, oldInst, oldRun
	})
	ConfigDir, vmlock.Dir, instantDir, InstantRunDir = t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(ConfigDir, "storage.cfg"), []byte("dir: local\n\tpath /var/lib/vz\n\tcontent images,rootdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(ConfigDir, "nodes", LocalNode(), "qemu-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	calls = &[]string{}
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		c := name + " " + strings.Join(args, " ")
		*calls = append(*calls, c)
		switch {
		case strings.HasPrefix(c, "pvesh get /cluster/resources"):
			return []byte("[]"), nil
		case strings.HasPrefix(c, "pvesh get /cluster/nextid"):
			id := nextIDs[0]
			if len(nextIDs) > 1 {
				nextIDs = nextIDs[1:]
			}
			return []byte(`"` + id + `"`), nil
		case strings.HasPrefix(c, "pvesm alloc"):
			return []byte(fmt.Sprintf("successfully created 'local:%s/vm-%s-disk-0.raw'", args[2], args[2])), nil
		case strings.HasPrefix(c, "pvesm add dir "+InstantStorage):
			return nil, os.WriteFile(filepath.Join(ConfigDir, "storage.cfg"), []byte("dir: "+InstantStorage+"\n\tcontent images\n\tnodes "+LocalNode()+"\n"), 0o600)
		}
		return nil, nil
	}
	return dir, calls
}

func idSnapshot() *repo.Snapshot {
	return &repo.Snapshot{ID: repo.Hash([]byte("x")), Time: time.Now(), Images: []repo.DiskImage{{Size: 1 << 20}},
		Guests: []repo.Guest{{Platform: "proxmox", VMID: 100, Type: "qemu", Name: "web", Node: LocalNode(),
			Config: "name: web\nmemory: 512\nscsi0: local:100/vm-100-disk-0.raw,size=1M\n",
			Disks:  []repo.GuestDisk{{Key: "scsi0", Volume: "local:100/vm-100-disk-0.raw", Storage: "local", Size: 1 << 20, Image: 0}}}}}
}

func confOf(t *testing.T, dir string, id int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d.conf", id)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// A restore holds its ID while it writes the disks: nobody can create a guest
// with it, and the restore does not fail at its end. A failure gives it back.
func TestRestoreHoldsItsID(t *testing.T) {
	for _, newID := range []int{-1, 0, 105} {
		id := map[int]int{-1: 105, 0: 100, 105: 105}[newID]
		dir, _ := idEnv(t, "105")
		var fail error
		writeDiskFn = func(context.Context, *repo.Repository, *repo.Snapshot, repo.GuestDisk, storage, string, func(uint64)) error {
			if conf := confOf(t, dir, id); !reserved(conf) || configLock(conf) != "create" {
				t.Errorf("ID %d while the disks are written: %q", id, conf)
			}
			if err := createConfig(filepath.Join(dir, fmt.Sprintf("%d.conf", id)), "name: other\n"); !errors.Is(err, os.ErrExist) {
				t.Errorf("ID %d could be taken: %v", id, err)
			}
			return fail
		}
		fail = errors.New("the repository does not answer")
		if _, err := Restore(context.Background(), nil, idSnapshot(), RestoreOptions{VMID: 100, NewVMID: newID}); !errors.Is(err, fail) {
			t.Fatalf("%d: %v", newID, err)
		}
		if conf := confOf(t, dir, id); conf != "" {
			t.Errorf("left after a failure: %q", conf)
		}
		fail = nil
		res, err := Restore(context.Background(), nil, idSnapshot(), RestoreOptions{VMID: 100, NewVMID: newID})
		if err != nil || res.VMID != id {
			t.Fatalf("%d: %+v %v", newID, res, err)
		}
		if conf := confOf(t, dir, id); conf != fmt.Sprintf("name: web\nmemory: 512\nscsi0: local:%d/vm-%d-disk-0.raw,size=1M\n", id, id) {
			t.Errorf("configuration:\n%s", conf)
		}
		if files, _ := os.ReadDir(dir); len(files) != 1 {
			t.Errorf("files: %v", files)
		}
	}
}

// The next free ID was taken after it was read (the cluster list does not show
// the guest yet): the guest stays as it is, and another ID is used. A chosen ID
// that is taken is said before anything is written.
func TestTakenIDIsNotOverwritten(t *testing.T) {
	const other = "name: other\nhostpci0: 0000:01:00.0\n"
	serve := func(_ context.Context, _ int, socket string) error { return os.WriteFile(socket, nil, 0o600) }
	for name, restore := range map[string]func(newID int) (*RestoreResult, error){
		"restore": func(newID int) (*RestoreResult, error) {
			writeDiskFn = func(context.Context, *repo.Repository, *repo.Snapshot, repo.GuestDisk, storage, string, func(uint64)) error {
				return nil
			}
			return Restore(context.Background(), nil, idSnapshot(), RestoreOptions{VMID: 100, NewVMID: newID})
		},
		"instant recovery": func(newID int) (*RestoreResult, error) {
			return InstantStart(context.Background(), idSnapshot(), InstantOptions{VMID: 100, NewVMID: newID, ServeCommand: serve})
		},
	} {
		dir, calls := idEnv(t, "105", "106")
		if err := os.WriteFile(filepath.Join(dir, "105.conf"), []byte(other), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := restore(-1)
		if err != nil || res.VMID != 106 {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		if conf := confOf(t, dir, 105); conf != other {
			t.Errorf("%s: the other guest now has:\n%s", name, conf)
		}
		if conf := confOf(t, dir, 106); !strings.Contains(conf, "name: web\n") || reserved(conf) || strings.Contains(conf, "lock:") {
			t.Errorf("%s: configuration:\n%s", name, conf)
		}
		*calls = nil
		if _, err := restore(105); err == nil || !strings.Contains(err.Error(), "guest 105") {
			t.Errorf("%s to a taken ID: %v", name, err)
		}
		if conf := confOf(t, dir, 105); conf != other || strings.Contains(strings.Join(*calls, "\n"), "pvesm alloc") {
			t.Errorf("%s to a taken ID: %q\n%s", name, conf, *calls)
		}
	}
}

// An agent that was killed in the middle of a restore leaves the ID held: the
// clean-up gives it back, but never while the restore still runs. No backup
// takes it for a guest.
func TestUnfinishedRestore(t *testing.T) {
	dir, _ := idEnv(t, "105")
	v, err := reserveID(LocalNode(), "qemu", 105)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reserveID(LocalNode(), "lxc", 105); !errors.Is(err, os.ErrExist) {
		t.Errorf("the ID of a VM taken for a container: %v", err)
	}
	if _, _, _, err := backupGuest(context.Background(), nil, nil, Guest{VMID: 105, Type: "qemu"}, &repo.Snapshot{}, guestRun{}); err == nil || !strings.Contains(err.Error(), "not finished") {
		t.Errorf("backup: %v", err)
	}
	unlock, err := vmlock.Lock(context.Background(), vmLockKey(105))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = CleanLeftovers(context.Background(), nil)
	if !v.own() {
		t.Fatal("the ID of a running restore was given away")
	}
	unlock()
	_, _ = CleanLeftovers(context.Background(), nil)
	if conf := confOf(t, dir, 105); conf != "" {
		t.Errorf("still there: %q", conf)
	}
}

// The name of the node in a backup is not enough to keep settings that act on
// the host: the guest has to have the same ones there now.
func TestHostSettingsOfTheOwnNode(t *testing.T) {
	dir, _ := idEnv(t, "105")
	g := &repo.Guest{Type: "qemu", VMID: 100, Node: LocalNode(),
		Config: "name: vm\nargs: -evil\nhostpci0: 0000:01:00.0\nhookscript: local:snippets/a.pl\nide0: /dev/sda,media=cdrom\nide1: /dev/sr0,media=cdrom\n"}
	conf := func(keepAll bool) (string, string) {
		c, _, notes := restoreConfig(g, nil, "", false, hostRuleFor(g, LocalNode(), keepAll))
		return c, strings.Join(notes, "\n")
	}
	if c, n := conf(false); c != "name: vm\n" || !strings.Contains(n, "does not have them on this node now: args, hostpci0, hookscript, ide0, ide1 (") {
		t.Errorf("deleted guest: %q\n%s", n, c)
	}
	// What the guest has now, also when only written differently; a snapshot of
	// it and its notes do not count.
	if err := os.WriteFile(filepath.Join(dir, "100.conf"), []byte("#hookscript: local:snippets/a.pl\nname: vm\nargs: -other\nhostpci0:  0000:01:00.0\nide1: /dev/sr0,media=cdrom\n\n[snap]\nargs: -evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, n := conf(false)
	if c != "name: vm\nhostpci0: 0000:01:00.0\nide1: /dev/sr0,media=cdrom\n" || !strings.Contains(n, "on this node now: args, hookscript, ide0 (") || !strings.Contains(n, "act on this host: hostpci0, ide1;") {
		t.Errorf("%q\n%s", n, c)
	}
	if c, n := conf(true); c != g.Config || strings.Contains(n, "left out") {
		t.Errorf("kept by the user: %q\n%s", n, c)
	}
	g.Node = ""
	if c, n := conf(false); c != "name: vm\n" || !strings.Contains(n, "does not say on which node") {
		t.Errorf("no node in the backup: %q\n%s", n, c)
	}
	g.Node = "other"
	if c, n := conf(false); c != "name: vm\n" || !strings.Contains(n, "on another node") {
		t.Errorf("another node: %q\n%s", n, c)
	}
}

// Two nodes of a cluster use instant recovery: the storage the first one added
// for itself is opened for the second one too, whoever writes last.
func TestInstantStorageOnEveryNode(t *testing.T) {
	idEnv(t, "105")
	cfg := filepath.Join(ConfigDir, "storage.cfg")
	entry := func(nodes, more string) string {
		return "dir: local\n\tpath /var/lib/vz\n\tcontent iso\n\ndir: backupzit-instant\n\tpath /var/lib/backupzit-instant\n\tcontent images\n\tnodes " + nodes + "\n" + more
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(cfg, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	lost := 0 // so often another node's change replaces ours
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		nodes := args[len(args)-1]
		if lost > 0 {
			lost--
			nodes = "pve1,pve3"
		}
		write(entry(nodes, ""))
		return nil, nil
	}
	for _, x := range []struct {
		name, cfg string
		lost      int
		want      string // the last call
		fails     bool
	}{
		{"first node", "dir: local\n\tpath /var/lib/vz\n", 0, "pvesm add dir backupzit-instant --path " + instantDir + " --content images --nodes pve2", false},
		{"second node", entry("pve1", ""), 0, "pvesm set backupzit-instant --nodes pve1,pve2", false},
		{"already there", entry("pve1,pve2", ""), 0, "", false},
		{"another node at the same time", entry("pve1", ""), 1, "pvesm set backupzit-instant --nodes pve1,pve3,pve2", false},
		{"never done", entry("pve1", ""), 9, "pvesm set backupzit-instant --nodes pve1,pve3,pve2", true},
		{"disabled", entry("pve1", "\tdisable\n"), 0, "", true},
	} {
		calls, lost = nil, x.lost
		write(x.cfg)
		err := ensureInstantStorage(context.Background(), "pve2")
		last := ""
		if len(calls) > 0 {
			last = calls[len(calls)-1]
		}
		if (err != nil) != x.fails || last != x.want {
			t.Errorf("%s: %v, last call %q", x.name, err, last)
		}
	}
}

// The VM was deleted and its ID is the next free one: the instant VM is the
// only one, so it keeps its MAC addresses (the reservation of the ID is not the
// original). While the original exists, the copy gets new ones.
func TestInstantKeepsMACsOfADeletedVM(t *testing.T) {
	serve := func(_ context.Context, _ int, socket string) error { return os.WriteFile(socket, nil, 0o600) }
	for _, c := range []struct {
		next  string
		other bool // the original exists
	}{{"100", false}, {"105", true}} {
		dir, _ := idEnv(t, c.next)
		fake := command
		command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if !strings.HasPrefix(name+" "+strings.Join(args, " "), "pvesh get /cluster/resources") {
				return fake(ctx, name, args...)
			}
			var list []string // Proxmox VE lists every configuration there is
			files, _ := filepath.Glob(filepath.Join(dir, "*.conf"))
			for _, f := range files {
				list = append(list, fmt.Sprintf(`{"vmid":%s,"type":"qemu","node":%q,"status":"stopped"}`, strings.TrimSuffix(filepath.Base(f), ".conf"), LocalNode()))
			}
			return []byte("[" + strings.Join(list, ",") + "]"), nil
		}
		if c.other {
			if err := os.WriteFile(filepath.Join(dir, "100.conf"), []byte("name: web\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		sn := idSnapshot()
		const mac = "BC:24:11:00:00:01"
		sn.Guests[0].Config += "net0: virtio=" + mac + ",bridge=vmbr0\n"
		res, err := InstantStart(context.Background(), sn, InstantOptions{VMID: 100, NewVMID: -1, ServeCommand: serve})
		if err != nil {
			t.Fatal(err)
		}
		if kept := strings.Contains(confOf(t, dir, res.VMID), mac); kept == c.other || res.NewMACs != c.other {
			t.Errorf("ID %s, original exists %v: MAC kept %v, new MACs %v", c.next, c.other, kept, res.NewMACs)
		}
	}
}
