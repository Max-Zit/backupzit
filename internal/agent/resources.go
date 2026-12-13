package agent

import (
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// resourcesInterval is how often the agent reports its disks and memory
// (#163): every few minutes, not with every poll.
const resourcesInterval = 5 * time.Minute

// resourcesTimeout bounds one collection: a file system that does not
// answer (a hung network mount) must not stop the polls.
var resourcesTimeout = 10 * time.Second

// collectingResources is set while a collection runs; one that hangs is
// not started again until it returns.
var collectingResources atomic.Bool

// resourcesFunc collects the disks and memory (a variable for tests).
var resourcesFunc = collectResources

// resourceReport returns the disks and memory to send with this poll, or
// nil when they were sent recently or could not be read in time.
func (a *Agent) resourceReport() *api.AgentResources {
	a.mu.Lock()
	due := time.Since(a.resourcesAt) >= resourcesInterval
	a.mu.Unlock()
	if !due || !collectingResources.CompareAndSwap(false, true) {
		return nil
	}
	done := make(chan *api.AgentResources, 1)
	go func() {
		defer collectingResources.Store(false)
		done <- boundResources(resourcesFunc())
	}()
	t := time.NewTimer(resourcesTimeout)
	defer t.Stop()
	select {
	case r := <-done:
		return r
	case <-t.C:
		return nil
	}
}

// boundResources keeps at most api.MaxAgentDisks disks, the root or system
// drive first, then by mount point.
func boundResources(r *api.AgentResources) *api.AgentResources {
	if r == nil {
		return nil
	}
	slices.SortStableFunc(r.Disks, func(a, b api.DiskSpace) int {
		if (a.Mount == "/") != (b.Mount == "/") {
			if a.Mount == "/" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Mount, b.Mount)
	})
	if len(r.Disks) > api.MaxAgentDisks {
		r.Disks = r.Disks[:api.MaxAgentDisks]
	}
	return r
}

// skipFS are Linux file systems that are not disks of the computer: kernel
// and memory file systems, container layers, snap images, network shares
// (a share that does not answer would hang the report).
var skipFS = map[string]bool{
	"proc": true, "sysfs": true, "devtmpfs": true, "devpts": true, "tmpfs": true, "ramfs": true,
	"cgroup": true, "cgroup2": true, "securityfs": true, "debugfs": true, "tracefs": true,
	"pstore": true, "bpf": true, "configfs": true, "fusectl": true, "mqueue": true,
	"hugetlbfs": true, "binfmt_misc": true, "efivarfs": true, "rpc_pipefs": true, "nsfs": true,
	"selinuxfs": true, "autofs": true, "overlay": true, "squashfs": true, "iso9660": true,
	"fuse.lxcfs": true, "fuse.gvfsd-fuse": true, "fuse.portal": true, "fuse.snapfuse": true,
	"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "smbfs": true, "fuse.sshfs": true,
	"9p": true, "ceph": true, "glusterfs": true, "fuse.glusterfs": true, "nfsd": true,
}

// mountEntry is a line of /proc/self/mountinfo.
type mountEntry struct {
	dev, mount, fstype, source string
}

// diskMounts lists the mount points of the computer's disks from Linux's
// mountinfo: the mount on top of each mount point, without pseudo,
// container, snap and network file systems, each device once (bind
// mounts: its shortest mount point).
func diskMounts(mountinfo string) []string {
	var entries []mountEntry
	idx := map[string]int{}
	for _, line := range strings.Split(mountinfo, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 2 {
			continue
		}
		e := mountEntry{dev: f[2], mount: unescapeOctal(f[4]), fstype: g[0], source: g[1]}
		if i, ok := idx[e.mount]; ok {
			entries[i] = e // mounted over
			continue
		}
		idx[e.mount] = len(entries)
		entries = append(entries, e)
	}
	byDev := map[string]string{}
	var order []string
	for _, e := range entries {
		if skipFS[e.fstype] || strings.HasPrefix(e.source, "/dev/loop") || pseudoPlace(e.mount) {
			continue
		}
		cur, ok := byDev[e.dev]
		if !ok {
			order = append(order, e.dev)
		}
		if !ok || len(e.mount) < len(cur) {
			byDev[e.dev] = e.mount
		}
	}
	out := make([]string, 0, len(order))
	for _, d := range order {
		out = append(out, byDev[d])
	}
	return out
}

// pseudoPlace: mounts below these folders are not disks of the computer.
func pseudoPlace(mount string) bool {
	for _, p := range []string{"/snap/", "/proc/", "/sys/", "/run/", "/dev/"} {
		if strings.HasPrefix(mount, p) {
			return true
		}
	}
	return false
}

// unescapeOctal decodes the octal escapes of mountinfo (\040 for a space).
func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// memInfo reads MemTotal and MemAvailable (kB) from Linux's /proc/meminfo.
func memInfo(meminfo string) (total, avail uint64) {
	for _, line := range strings.Split(meminfo, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil || n > 1<<50 {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = n << 10
		case "MemAvailable:":
			avail = n << 10
		}
	}
	return total, avail
}
