package agent

import (
	"os"

	"github.com/max-zit/backupzit/internal/api"
	"golang.org/x/sys/unix"
)

func collectResources() *api.AgentResources {
	r := &api.AgentResources{}
	// The Proxmox VE storages are listed while the disks are read.
	storages := make(chan []api.StorageSpace, 1)
	go func() { storages <- collectPVEStorages() }()
	if b, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, m := range diskMounts(string(b)) {
			if len(r.Disks) >= api.MaxAgentDisks*2 {
				break
			}
			var st unix.Statfs_t
			if unix.Statfs(m, &st) != nil || st.Blocks == 0 {
				continue
			}
			bs := uint64(st.Bsize) // #nosec G115 -- block sizes are positive
			r.Disks = append(r.Disks, api.DiskSpace{Mount: m, Total: st.Blocks * bs, Free: st.Bavail * bs})
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		r.MemTotal, r.MemAvailable = memInfo(string(b))
	}
	r.Storages = <-storages
	return r
}
