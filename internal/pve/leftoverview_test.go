package pve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/vmlock"
)

// viewLeft is a node on which a backup of guest 100 was cut short: the lock, a
// temporary image and its node in QEMU are left. status answers qm status.
func viewLeft(t *testing.T, status func() ([]byte, error), qmpAnswer func(qmpCmd) (any, string)) (image string) {
	t.Helper()
	oldDir, oldCmd, oldLocks, oldQ, oldTemp, oldSock := ConfigDir, command, vmlock.Dir, qmp, tempDir, nbdSocketDir
	t.Cleanup(func() {
		ConfigDir, command, vmlock.Dir, qmp, tempDir, nbdSocketDir = oldDir, oldCmd, oldLocks, oldQ, oldTemp, oldSock
		leftover.Close()
	})
	ConfigDir, vmlock.Dir, tempDir, nbdSocketDir = t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	leftover.Open(filepath.Join(t.TempDir(), "leftovers.json"))
	dir := filepath.Join(ConfigDir, "nodes", LocalNode(), "qemu-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "100.conf")
	image = filepath.Join(tempDir, tempPrefix(100)+"0.raw")
	for f, c := range map[string]string{conf: "lock: backup\nscsi0: san:vm-100-disk-0,size=1G\n", image: "x"} {
		if err := os.WriteFile(f, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g := Guest{VMID: 100, Type: "qemu"}
	leftover.Add(context.Background(), lockItem(g))
	leftover.Add(context.Background(), tempItem(g, image))
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "pvesh":
			return []byte("[]"), nil
		case name == "qm" && args[0] == "status":
			return status()
		case name == "qm" && args[0] == "unlock":
			return nil, os.WriteFile(conf, []byte("scsi0: san:vm-100-disk-0,size=1G\n"), 0o600)
		}
		return nil, errors.New("not in this test: " + name)
	}
	node := true
	qmp = func(_ context.Context, _ int, cmds ...qmpCmd) ([]qmpResult, error) {
		var out []qmpResult
		for _, c := range cmds {
			res, fail := qmpAnswer(c)
			switch c.Execute {
			case "query-named-block-nodes":
				res = []any{}
				if node {
					res = []any{map[string]any{"node-name": "drive-scsi0-fleecing", "file": image}}
				}
			case "blockdev-del":
				node = false
			}
			b, _ := json.Marshal(res)
			out = append(out, qmpResult{Return: b, Error: fail})
		}
		return out, nil
	}
	return image
}

// A node that cannot say whether the guest runs: the image, the lock and both
// records stay for the next time.
func TestImageStaysWhileNobodyKnows(t *testing.T) {
	known := false
	image := viewLeft(t, func() ([]byte, error) {
		if !known {
			return nil, errors.New("got timeout")
		}
		return []byte("status: running\n"), nil
	}, func(qmpCmd) (any, string) { return map[string]any{}, "" })
	if _, err := CleanLeftovers(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "got timeout") {
		t.Errorf("clean-up: %v", err)
	}
	if _, err := os.Stat(image); err != nil || len(leftover.List()) != 2 {
		t.Fatalf("image: %v, ledger %v", err, leftover.List())
	}
	known = true
	if done, err := CleanLeftovers(context.Background(), nil); err != nil || len(done) != 2 {
		t.Errorf("second clean-up: %v %v", done, err)
	}
	if _, err := os.Stat(image); err == nil || len(leftover.List()) != 0 {
		t.Errorf("image: %v, ledger %v", err, leftover.List())
	}
}

// A backup killed while the guest's file systems were frozen: the janitor makes
// them writable again before it takes the image away, and says it when it cannot.
func TestJanitorThaws(t *testing.T) {
	status, fail := "frozen", "VM 100 qga command 'guest-fsfreeze-thaw' failed - got timeout"
	thaws := 0
	image := viewLeft(t, func() ([]byte, error) { return []byte("status: running\n"), nil }, func(c qmpCmd) (any, string) {
		switch c.Execute {
		case "guest-fsfreeze-status":
			return status, ""
		case "guest-fsfreeze-thaw":
			if thaws++; fail == "" {
				status = "thawed"
			}
			return 1, fail
		}
		return map[string]any{}, ""
	})
	if _, err := CleanLeftovers(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "still frozen") {
		t.Errorf("clean-up: %v", err)
	}
	if _, err := os.Stat(image); err != nil || len(leftover.List()) != 2 {
		t.Errorf("given up although the guest is frozen: %v, ledger %v", err, leftover.List())
	}
	fail = ""
	if _, err := CleanLeftovers(context.Background(), nil); err != nil || status != "thawed" || thaws != 2 || len(leftover.List()) != 0 {
		t.Errorf("second clean-up: %v, %s after %d thaws, ledger %v", err, status, thaws, leftover.List())
	}
}

// The limits in accessScript fit into the time the service has to stop.
func TestServiceWaitsForTheThaw(t *testing.T) {
	unit, err := os.ReadFile("../../packaging/linux/backupzit-agent.service")
	if err != nil {
		t.Fatal(err)
	}
	const limits = 180 + 60 + 180 // freeze, setup, one thaw
	for _, l := range []string{"guest-fsfreeze-freeze', timeout => 180", "decode_json($in)}, timeout => 60", "guest-fsfreeze-thaw', timeout => 180"} {
		if !strings.Contains(accessScript, l) {
			t.Errorf("the limit %q changed: look at TimeoutStopSec", l)
		}
	}
	if !strings.Contains(string(unit), "\nTimeoutStopSec=7min\n") || limits > 7*60 {
		t.Error("the service is killed before the script has ended")
	}
}
