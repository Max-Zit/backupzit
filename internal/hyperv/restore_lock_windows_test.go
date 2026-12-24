package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// A restore in place waits with the cutover while a backup of the VM holds
// its lock, reads the VM again after the wait, holds the lock while it
// changes the VM and releases it; a cancelled wait changes nothing.
func TestRestoreInPlaceWaitsForBackup(t *testing.T) {
	for _, scenario := range []string{"cancelled", "moved", "done", "cutover fails"} {
		t.Run(scenario, func(t *testing.T) {
			folder := t.TempDir()
			orig := filepath.Join(folder, "original.vhdx")
			if err := os.WriteFile(orig, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			vm := vmInfo{ID: testVMGUID(t), Name: "fixture", Generation: 2, State: "Running", Disks: []vmDisk{{Type: "SCSI", Path: orig}}}
			cfg, _ := json.Marshal(vm)
			sn := &repo.Snapshot{Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
				Disks: []repo.GuestDisk{{Key: "scsi0:0", Image: 0, Size: 64 << 20}}}}, Images: []repo.DiskImage{{Size: 64 << 20}}}

			// busy tells from another thread whether the VM's lock is held.
			busy := func() bool {
				ch := make(chan bool)
				go func() {
					unlock, err := lockVM(context.Background(), vm.ID, false)
					if err == nil {
						unlock()
					}
					ch <- errors.Is(err, errVMBusy)
				}()
				return <-ch
			}
			var backupRuns, gone atomic.Bool
			written := make(chan struct{})
			var changes int
			originalPS, originalWrite := ps, writeDisk
			defer func() { ps, writeDisk = originalPS, originalWrite }()
			writeDisk = func(context.Context, *repo.Repository, *repo.DiskImage, string, func(uint64)) error {
				close(written)
				return nil
			}
			ps = func(_ context.Context, script string) ([]byte, error) {
				switch {
				case strings.Contains(script, psVMInfo):
					if gone.Load() {
						return nil, nil
					}
					return cfg, nil
				case strings.HasPrefix(script, "New-VHD -Path "):
					f := strings.ReplaceAll(newVHDPath.FindStringSubmatch(script)[1], "''", "'")
					return nil, os.WriteFile(f, nil, 0o600)
				}
				changes++
				if backupRuns.Load() {
					t.Errorf("the VM was changed while a backup used it: %.80s", script)
				}
				if !busy() {
					t.Errorf("the VM was changed without its lock: %.80s", script)
				}
				if scenario == "cutover fails" {
					return nil, errors.New("injected failure")
				}
				if strings.Contains(script, "'ID:'") {
					return []byte("ID:" + vm.ID), nil
				}
				return nil, nil
			}

			backupRuns.Store(true)
			release := holdTestVMLock(t, vm.ID)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := Restore(ctx, nil, sn, RestoreOptions{VMID: 42, Overwrite: true})
				done <- err
			}()
			select {
			case <-written:
			case err := <-done:
				t.Fatalf("the restore ended before its disks were written: %v", err)
			}
			select {
			case err := <-done:
				t.Fatalf("the restore did not wait for the backup: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			switch scenario {
			case "cancelled":
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled wait: %v", err)
				}
				release()
			default:
				gone.Store(scenario == "moved")
				backupRuns.Store(false)
				release()
				err := <-done
				if (err == nil) != (scenario == "done") {
					t.Fatalf("restore: %v", err)
				}
			}
			if busy() {
				t.Error("the VM's lock is still held after the restore")
			}
			if unchanged := scenario == "cancelled" || scenario == "moved"; unchanged {
				if changes != 0 {
					t.Errorf("%d changes to the VM", changes)
				}
				if e, _ := os.ReadDir(folder); len(e) != 1 {
					t.Errorf("the new disks were left behind: %v", e)
				}
			} else if changes == 0 {
				t.Error("the VM was not changed")
			}
		})
	}
}
