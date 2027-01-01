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
	"github.com/max-zit/backupzit/internal/vmlock"
)

// What the ID belongs to now decides, not that it is an instant VM too.
func TestInstantEndsOnlyItsOwnVM(t *testing.T) {
	const backup = "aabbccdd00112233"
	of := InstantOf{Backup: backup, Run: 7}
	inst := func(about string) string {
		return "#" + about + "\nscsi0: " + InstantStorage + ":105/vm-105-disk-0.qcow2\n"
	}
	note := "BackupZit instant recovery from backup aabbccdd of 2027-01-01 08%3A00. Finish (move the disks to their storage) or discard it in the BackupZit console."
	for name, c := range map[string]struct {
		conf string
		ours bool
	}{
		"ours":              {inst(note + " (run 7)"), true},
		"before 0.88":       {inst(note), true},
		"notes changed":     {inst("my test"), true},
		"another run":       {inst(note + " (run 8)"), false},
		"another backup":    {inst(strings.Replace(note, "aabbccdd", "11bbccdd", 1)), false},
		"a boot test":       {inst("BackupZit boot test 12ab of backup aabbccdd. It is deleted when the test ends."), false},
		"a restore cut off": {reservedNote + " (0011223344556677)\nlock: create\n", false},
	} {
		dir, calls, _ := bootEnv(t)
		file := filepath.Join(dir, "105.conf")
		reset := func() {
			*calls = nil
			if err := os.WriteFile(file, []byte(c.conf), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		touched := func() bool { return len(*calls) > 0 }
		reset()
		if _, err := InstantFinish(context.Background(), 105, of, "local", nil); (err == nil) != c.ours || !c.ours && (!errors.Is(err, ErrInstantMoved) || touched()) {
			t.Errorf("%s: finish %v, %v", name, err, *calls)
		}
		reset()
		if err := InstantDiscard(context.Background(), 105, of); (err == nil) != c.ours || !c.ours && (!errors.Is(err, ErrInstantMoved) || touched()) {
			t.Errorf("%s: discard %v, %v", name, err, *calls)
		}
		// Somebody works on the guest.
		reset()
		unlock, err := vmlock.Lock(context.Background(), vmLockKey(105))
		if err != nil {
			t.Fatal(err)
		}
		_, err1 := InstantFinish(context.Background(), 105, of, "local", nil)
		err2 := InstantDiscard(context.Background(), 105, of)
		unlock()
		if err1 == nil || err2 == nil || !strings.Contains(err2.Error(), "in use") || touched() {
			t.Errorf("%s: in use: %v, %v, %v", name, err1, err2, *calls)
		}
	}
}

// The notes InstantStart writes are those the end reads.
func TestInstantNotesNameTheRun(t *testing.T) {
	dir, _ := idEnv(t, "105")
	ctx := leftover.WithRun(context.Background(), 7)
	serve := func(_ context.Context, _ int, socket string) error { return os.WriteFile(socket, nil, 0o600) }
	sn := idSnapshot()
	if _, err := InstantStart(ctx, sn, InstantOptions{VMID: 100, NewVMID: -1, ServeCommand: serve}); err != nil {
		t.Fatal(err)
	}
	conf := confOf(t, dir, 105)
	id := sn.ID.String()
	if (InstantOf{id, 7}).other(conf) || !(InstantOf{id, 8}).other(conf) || !(InstantOf{"ff" + id[2:], 7}).other(conf) && id[:2] != "ff" {
		t.Errorf("notes:\n%s", conf)
	}
}

// A VM without disks is not started for a test; one that an agent before this
// left is removed, as it holds nothing.
func TestBootTestWithoutDisks(t *testing.T) {
	dir, calls, _ := bootEnv(t)
	sn := idSnapshot()
	sn.Guests[0].Disks = nil
	if res := BootTest(context.Background(), sn, 100, time.Minute, nil, InstantOptions{}); res.Skipped == "" || res.Error != "" || len(*calls) != 0 {
		t.Errorf("%+v, %v", res, *calls)
	}
	leftover.Add(context.Background(), leftover.Item{Platform: leftover.Proxmox, Kind: leftover.KindBootTest, VM: "105", Name: "boot test 11"})
	if err := os.WriteFile(filepath.Join(dir, "105.conf"), []byte("#BackupZit boot test 11 of backup ab\nide2: none,media=cdrom\nide0: local:105/vm-105-cloudinit.qcow2,media=cdrom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if done, err := CleanLeftovers(context.Background(), nil); err != nil || len(done) != 1 || confOf(t, dir, 105) != "" {
		t.Errorf("%v %v: %s", done, err, confOf(t, dir, 105))
	}
}
