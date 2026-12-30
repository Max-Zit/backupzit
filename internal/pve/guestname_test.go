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

// The name in a backup comes from another node: in the configuration of a
// replica it takes one line and nothing more, when the replica is made and
// when it is updated. Valid names stay as they are, others are made valid.
func TestReplicaName(t *testing.T) {
	long := strings.Repeat("a", 80) + ".example.org"
	for name, want := range map[string]string{
		"web":                              "web",
		"web-01.example.org":               "web-01.example.org",
		"a--b":                             "a--b",
		"0815":                             "0815",
		long:                               long,
		"web_01":                           "web-01",
		"":                                 "guest-100",
		"čćž":                              "guest-100",
		"web\nargs: -drive file=/dev/sda":  "web-args-drive-file-dev-sda",
		"web\r\nhookscript: local:s/x.pl":  "web-hookscript-local-s-x.pl",
		"web\n[snap]\nargs: -device x,y=z": "web-snap-args-device-x-y-z",
	} {
		t.Run(name, func(t *testing.T) { testReplicaName(t, name, want) })
	}
}

func testReplicaName(t *testing.T, name, want string) {
	oldDir, oldCmd, oldLocks, oldWrite := ConfigDir, command, vmlock.Dir, writeDiskFn
	defer func() { ConfigDir, command, vmlock.Dir, writeDiskFn = oldDir, oldCmd, oldLocks, oldWrite }()
	ConfigDir, vmlock.Dir = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(ConfigDir, "storage.cfg"), []byte("dir: local\n\tpath /var/lib/vz\n\tcontent images,rootdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(ConfigDir, "nodes", LocalNode(), "qemu-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch c := name + " " + strings.Join(args, " "); {
		case strings.HasPrefix(c, "pvesh get /cluster/resources"):
			return []byte(fmt.Sprintf(`[{"vmid":100,"name":"web","type":"qemu","node":%q,"status":"running"}]`, LocalNode())), nil
		case strings.HasPrefix(c, "pvesh get /cluster/nextid"):
			return []byte(`"9100"`), nil
		case strings.HasPrefix(c, "pvesm alloc"):
			return []byte("successfully created 'local:9100/vm-9100-disk-0.raw'"), nil
		}
		return nil, errors.New("not in this test")
	}
	writeDiskFn = func(context.Context, *repo.Repository, *repo.Snapshot, repo.GuestDisk, storage, string, func(uint64)) error {
		return nil
	}
	sn := &repo.Snapshot{ID: repo.Hash([]byte("x")), Time: time.Now(), Images: []repo.DiskImage{{Size: 1 << 20}},
		Guests: []repo.Guest{{Platform: "proxmox", VMID: 100, Type: "qemu", Name: name, Node: "another-node",
			Config: "name: web\nmemory: 512\nargs: -foo\nscsi0: local:100/vm-100-disk-0.raw,size=1M\n",
			Disks:  []repo.GuestDisk{{Key: "scsi0", Volume: "local:100/vm-100-disk-0.raw", Storage: "local", Size: 1 << 20, Image: 0}}}}}
	res, err := Replicate(context.Background(), nil, sn, ReplicaOptions{VMID: 100})
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != want+"-replica" {
		t.Errorf("name %q, want %q", res.Name, want+"-replica")
	}
	check := func(when string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "9100.conf"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 4 || !strings.HasPrefix(lines[0], "description: "+replicaMarker(100)+" ("+want+"), ") ||
			lines[1] != "name: "+want+"-replica" || lines[2] != "memory: 512" || !strings.HasPrefix(lines[3], "scsi0: ") {
			t.Errorf("%s:\n%s", when, b)
		}
	}
	check("created")
	if err := markReplica(&sn.Guests[0], 9100, sn); err != nil {
		t.Fatal(err)
	}
	check("updated")
}

// A chosen name with line breaks is refused before anything happens, and never
// gets into a configuration.
func TestRestoreRefusesNameWithControlCharacters(t *testing.T) {
	oldCmd := command
	defer func() { command = oldCmd }()
	command = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		t.Errorf("%s was run", name)
		return nil, errors.New("no")
	}
	g := repo.Guest{Platform: "proxmox", VMID: 100, Type: "qemu", Name: "web", Config: "name: web\nmemory: 512\n"}
	sn := &repo.Snapshot{Guests: []repo.Guest{g}}
	const bad = "x\nargs: -foo"
	if _, err := Restore(context.Background(), nil, sn, RestoreOptions{VMID: 100, NewVMID: 101, Name: bad}); err == nil || !strings.Contains(err.Error(), "invalid guest name") {
		t.Errorf("restore: %v", err)
	}
	if _, err := InstantStart(context.Background(), sn, InstantOptions{VMID: 100, NewVMID: 101, Name: bad}); err == nil || !strings.Contains(err.Error(), "invalid guest name") {
		t.Errorf("instant recovery: %v", err)
	}
	if conf, _, _ := restoreConfig(&g, nil, bad, true, otherNode); strings.Contains(conf, "args") || !strings.Contains(conf, "name: web\n") {
		t.Errorf("configuration:\n%s", conf)
	}
	// A name in use elsewhere that Proxmox VE would only warn about still works.
	if conf, _, _ := restoreConfig(&g, nil, "my_web", true, otherNode); !strings.Contains(conf, "name: my_web\n") {
		t.Errorf("configuration:\n%s", conf)
	}
}
