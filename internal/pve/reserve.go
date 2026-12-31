package pve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/vmlock"
)

// reservedNote begins the configuration of an ID that a restore holds.
const reservedNote = "#BackupZit is restoring a guest to this ID"

// reservation holds a free guest ID for a restore: until the disks are written
// nothing else says that the ID is in use, and somebody could create a guest
// with it. As Proxmox VE's own restore does, it creates the configuration at
// once, locked ("lock: create"); /etc/pve refuses an ID that any node has.
type reservation struct{ file, note string }

// guestConfigFile is the configuration of a guest on node.
func guestConfigFile(node, typ string, vmid int) string {
	dir := "qemu-server"
	if typ == "lxc" {
		dir = "lxc"
	}
	return filepath.Join(ConfigDir, "nodes", node, dir, strconv.Itoa(vmid)+".conf")
}

// createConfig creates a guest's configuration; one that exists is an error
// (os.ErrExist) and stays as it is.
func createConfig(file, conf string) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640) // #nosec G302 G304 -- Proxmox guest configuration, 0640 as Proxmox writes it
	if err != nil {
		return fmt.Errorf("create configuration: %w", err)
	}
	_, err = f.WriteString(conf)
	if err := errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(file)
		return fmt.Errorf("write configuration: %w", err)
	}
	return nil
}

// reserveID takes vmid. os.ErrExist: a guest has it.
func reserveID(node, typ string, vmid int) (*reservation, error) {
	if p, err := configPath("qemu", vmid); err == nil {
		return nil, fmt.Errorf("%s: %w", p, os.ErrExist)
	}
	if p, err := configPath("lxc", vmid); err == nil {
		return nil, fmt.Errorf("%s: %w", p, os.ErrExist)
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	v := &reservation{file: guestConfigFile(node, typ, vmid), note: reservedNote + " (" + hex.EncodeToString(b[:]) + ")\n"}
	if err := createConfig(v.file, v.note+"lock: create\n"); err != nil {
		return nil, err
	}
	return v, nil
}

// own tells whether the ID is still held by this reservation (also when
// somebody unlocked it).
func (v *reservation) own() bool {
	b, err := os.ReadFile(v.file)
	return err == nil && strings.HasPrefix(string(b), v.note)
}

// commit puts the guest's configuration in place of the reservation.
func (v *reservation) commit(conf string) error {
	if !v.own() {
		return errors.New("the configuration this restore created was changed or removed meanwhile")
	}
	tmp := v.file + ".tmp." + strconv.Itoa(os.Getpid()) // as Proxmox VE replaces it
	_ = os.Remove(tmp)                                  // of an earlier process with this number
	if err := createConfig(tmp, conf); err != nil {
		return err
	}
	if err := os.Rename(tmp, v.file); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write configuration: %w", err)
	}
	return nil
}

// release gives the ID back after a restore that failed.
func (v *reservation) release() {
	if v != nil && v.own() {
		_ = os.Remove(v.file)
	}
}

// reserved tells whether a configuration only holds an ID for a restore: one
// that runs now, or that was cut short when nothing holds the guest's vmlock.
//
// Only a configuration that holds nothing else counts: Proxmox VE keeps the
// notes of a guest as such lines at the top of the file, so a note with this
// text must not take a real guest out of the backups or have its
// configuration removed.
func reserved(conf string) bool { return reservedConf.MatchString(conf) }

var reservedConf = regexp.MustCompile(`^` + regexp.QuoteMeta(reservedNote) + ` \([0-9a-f]{16}\)\s*(?:lock: create\s*)?$`)

// takeNextID locks and reserves the next free ID of the cluster. Another
// restore or a user can take the same one first: then the next one is asked for.
func takeNextID(ctx context.Context, typ string) (vmid int, unlock func(), v *reservation, err error) {
	for attempt := 1; ; attempt++ {
		if vmid, err = NextID(ctx); err != nil {
			return 0, nil, nil, fmt.Errorf("find a free ID: %w", err)
		}
		if vmid < 100 || vmid > 999999999 {
			return 0, nil, nil, fmt.Errorf("invalid guest ID %d", vmid)
		}
		if unlock, err = vmlock.Lock(ctx, vmLockKey(vmid)); err != nil {
			return 0, nil, nil, err
		}
		if v, err = reserveID(LocalNode(), typ, vmid); err == nil {
			return vmid, unlock, v, nil
		}
		unlock()
		if !errors.Is(err, os.ErrExist) || attempt >= specIDAttempts {
			return 0, nil, nil, err
		}
	}
}
