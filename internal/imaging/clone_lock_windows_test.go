//go:build windows

package imaging

import (
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// 0.72 review R1-4: a clone locks every source volume before it reads the
// allocated blocks and dismounts it after; a volume that cannot be locked
// (a log file open on it, say) refuses the clone, and the volumes locked
// so far are released.
func TestLockCloneSource(t *testing.T) {
	oldLock, oldDismount, oldUsed, oldClose := lockSourceVolume, dismountSourceVolume, usedOfLockedVolume, closeSourceVolume
	defer func() {
		lockSourceVolume, dismountSourceVolume, usedOfLockedVolume, closeSourceVolume = oldLock, oldDismount, oldUsed, oldClose
	}()
	var events []string
	handles := map[string]windows.Handle{`\\?\Volume{a}\`: 1, `\\?\Volume{b}\`: 2}
	busy := ""
	lockSourceVolume = func(p string) (windows.Handle, error) {
		if p == busy {
			return 0, errors.New("access denied")
		}
		events = append(events, "lock "+p)
		return handles[p], nil
	}
	usedOfLockedVolume = func(h windows.Handle, _ *os.File, _ *Disk, p *Partition) UsedBlocks {
		events = append(events, "used "+p.VolumeGUIDPath)
		return UsedBlocks{true}
	}
	dismountSourceVolume = func(h windows.Handle) error {
		events = append(events, "dismount")
		return nil
	}
	closed := 0
	closeSourceVolume = func(windows.Handle) { closed++ }
	d := &Disk{Number: 1, Partitions: []Partition{
		{Number: 1, VolumeGUIDPath: `\\?\Volume{a}\`, FileSystem: "NTFS"},
		{Number: 2}, // no volume (MSR)
		{Number: 3, VolumeGUIDPath: `\\?\Volume{b}\`, FileSystem: "NTFS", MountPoints: []string{`D:\`}},
	}}

	hs, used, err := lockCloneSource(nil, d)
	if err != nil || len(hs) != 2 || len(used[1]) != 1 || used[2] != nil || len(used[3]) != 1 {
		t.Fatalf("lock: %v %v %v", hs, used, err)
	}
	if got := strings.Join(events, ","); got != `lock \\?\Volume{a}\,used \\?\Volume{a}\,dismount,lock \\?\Volume{b}\,used \\?\Volume{b}\,dismount` {
		t.Errorf("order: %s", got)
	}

	events, busy = nil, `\\?\Volume{b}\`
	if _, _, err := lockCloneSource(nil, d); err == nil || !strings.Contains(err.Error(), `volume D:\ on the source disk is in use`) {
		t.Fatalf("busy volume: %v", err)
	}
	if closed != 1 {
		t.Errorf("handles released: %d, want 1", closed)
	}
}
