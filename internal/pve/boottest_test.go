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
)

// bootEnv is idEnv with a VM 105 that can be destroyed; destroyErr makes that
// fail.
func bootEnv(t *testing.T) (dir string, calls *[]string, destroyErr *error) {
	dir, calls = idEnv(t, "105")
	leftover.Open(filepath.Join(t.TempDir(), "leftovers.json"))
	t.Cleanup(leftover.Close)
	destroyErr = new(error)
	cmd := command
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		b, err := cmd(ctx, name, args...)
		switch {
		case name == "pvesh" && strings.Contains(strings.Join(args, " "), "/tasks"):
			return []byte("[]"), nil
		case name == "qm" && args[0] == "status":
			return []byte("status: stopped\n"), nil
		case name == "qm" && args[0] == "destroy" && *destroyErr != nil:
			return nil, *destroyErr
		case name == "qm" && args[0] == "destroy":
			return nil, os.Remove(filepath.Join(dir, args[1]+".conf"))
		}
		return b, err
	}
	return dir, calls, destroyErr
}

// A boot test is in the ledger before its VM exists, and the janitor leaves it
// alone while it runs. What cannot be removed afterwards is told and tried again.
func TestBootTestIsInTheLedger(t *testing.T) {
	dir, _, destroyErr := bootEnv(t)
	*destroyErr = errors.New("storage is busy")
	serve := func(ctx context.Context, id int, socket string) error {
		if l := leftover.List(); len(l) != 1 || l[0].Kind != leftover.KindBootTest || l[0].VM != "105" {
			t.Errorf("ledger when the disk server starts: %v", l)
		}
		for _, f := range []string{"105.env", "105.key"} {
			if err := os.WriteFile(filepath.Join(InstantRunDir, f), []byte("x"), 0o600); err != nil {
				return err
			}
		}
		return os.WriteFile(socket, nil, 0o600)
	}
	log := func(string, ...any) {}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := command
	command = func(c context.Context, name string, args ...string) ([]byte, error) {
		if name == "qm" && args[0] == "start" {
			if done, err := CleanLeftovers(context.Background(), log); len(done) != 0 || err != nil || confOf(t, dir, 105) == "" {
				t.Errorf("the janitor took the VM of a running test: %v %v", done, err)
			}
			cancel() // the run is cancelled
		}
		return cmd(c, name, args...)
	}
	res := BootTest(ctx, idSnapshot(), 100, time.Minute, nil, InstantOptions{ServeCommand: serve})
	if !strings.Contains(res.CleanupError, "storage is busy") || len(leftover.List()) != 1 {
		t.Fatalf("%+v, ledger %v", res, leftover.List())
	}
	if _, err := CleanLeftovers(context.Background(), log); err == nil {
		t.Error("the janitor does not say that it failed")
	}
	*destroyErr = nil
	if done, err := CleanLeftovers(context.Background(), log); len(done) != 1 || err != nil {
		t.Errorf("janitor: %v %v", done, err)
	}
	files, _ := os.ReadDir(InstantRunDir)
	if confOf(t, dir, 105) != "" || len(leftover.List()) != 0 || len(files) != 0 {
		t.Errorf("left: %q, ledger %v, files %v", confOf(t, dir, 105), leftover.List(), files)
	}
}

// The janitor takes only the VM of that very test: not a guest that got the ID
// since, not an instant recovery, not one moved to another storage to keep it.
func TestJanitorKeepsOtherGuests(t *testing.T) {
	for name, conf := range map[string]string{
		"new guest":        "name: shop\nscsi0: local:105/vm-105-disk-0.raw\n",
		"instant recovery": "#BackupZit instant recovery from backup ab\nscsi0: " + InstantStorage + ":105/vm-105-disk-0.qcow2\n",
		"another test":     "#BackupZit boot test 99 of backup ab\nscsi0: " + InstantStorage + ":105/vm-105-disk-0.qcow2\n",
		"kept":             "#BackupZit boot test 11 of backup ab\nscsi0: local:105/vm-105-disk-0.qcow2\n",
	} {
		dir, calls, _ := bootEnv(t)
		if err := os.WriteFile(filepath.Join(dir, "105.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		leftover.Add(context.Background(), leftover.Item{Platform: leftover.Proxmox, Kind: leftover.KindBootTest, VM: "105", Name: "boot test 11"})
		if _, err := CleanLeftovers(context.Background(), nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if c := strings.Join(*calls, "\n"); confOf(t, dir, 105) != conf || strings.Contains(c, "qm stop") || strings.Contains(c, "systemctl") || len(leftover.List()) != 0 {
			t.Errorf("%s was touched: %s", name, c)
		}
	}
}
