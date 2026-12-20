package agent

import (
	"github.com/max-zit/backupzit/internal/api"
	"golang.org/x/sys/unix"
)

// collectResources reports the local volumes a user sees (the startup disk
// "/" and those under /Volumes; not the hidden system volumes, which share
// the startup disk's space) and the memory size (macOS has no simple
// figure of available memory).
func collectResources() *api.AgentResources {
	r := &api.AgentResources{}
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err == nil && n > 0 {
		buf := make([]unix.Statfs_t, n)
		if n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT); err == nil {
			for _, st := range buf[:n] {
				mount := unix.ByteSliceToString(st.Mntonname[:])
				fstype := unix.ByteSliceToString(st.Fstypename[:])
				if st.Flags&unix.MNT_LOCAL == 0 || fstype == "devfs" || fstype == "autofs" || st.Blocks == 0 ||
					(mount != "/" && st.Flags&unix.MNT_DONTBROWSE != 0) {
					continue
				}
				bs := uint64(st.Bsize)
				r.Disks = append(r.Disks, api.DiskSpace{Mount: mount, Total: st.Blocks * bs, Free: st.Bavail * bs})
			}
		}
	}
	if mem, err := unix.SysctlUint64("hw.memsize"); err == nil {
		r.MemTotal = mem
	}
	return r
}
